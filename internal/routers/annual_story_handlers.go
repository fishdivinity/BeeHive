package routers

import (
	"database/sql"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read"
)

func parseAnnualStoryQuery(c fiber.Ctx) (year int, zone string, preview bool, apiErr *httpx.APIError) {
	if !readQueryHas(c, "year") {
		return 0, "", false, readQueryValidationError("year", "Field required")
	}
	year, _, apiErr = readQueryInt(c, "year")
	if apiErr != nil {
		return 0, "", false, apiErr
	}
	if year < 1901 {
		return 0, "", false, readQueryValidationError("year", "Input should be greater than or equal to 1901")
	}
	if year > 9997 {
		return 0, "", false, readQueryValidationError("year", "Input should be less than or equal to 9997")
	}
	if !readQueryHas(c, "zone") {
		return 0, "", false, readQueryValidationError("zone", "Field required")
	}
	zone = readQueryString(c, "zone")
	switch chars := utf8.RuneCountInString(zone); {
	case chars < 1:
		return 0, "", false, readQueryValidationError("zone", "String should have at least 1 character")
	case chars > 80:
		return 0, "", false, readQueryValidationError("zone", "String should have at most 80 characters")
	}
	preview, apiErr = readQueryBool(c, "preview")
	if apiErr != nil {
		return 0, "", false, apiErr
	}
	return year, zone, preview, nil
}

func (r *Read) annualStory(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	year, zone, preview, apiErr := parseAnnualStoryQuery(c)
	if apiErr != nil {
		return apiErr
	}
	c.Set(fiber.HeaderCacheControl, "private, no-store")

	ctx := c.Context()
	externalID := c.Params("ledger_external_id")
	var previewOut *annualPreviewOut
	var storyOut *annualStoryPayload
	err = r.auth.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledger, err := loadAnnualStoryLedgerTx(ctx, tx, userID, externalID)
		if err != nil {
			return err
		}
		// Python 的 ZoneInfo("Local") 不成立；Go 的 LoadLocation 却把它当成本机时区。
		if zone == "Local" {
			return errAnnualInvalidZone
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return errAnnualInvalidZone
		}
		now := r.auth.now()
		bounds, err := annualStoryBoundsAt(year, ledger.MonthStartDay, loc, now)
		if err != nil {
			return err
		}
		if preview {
			if bounds.cutoff.Before(bounds.stop) {
				return nil
			}
			previewOut, err = loadAnnualStoryPreviewTx(ctx, tx, ledger.ID, loc, bounds)
			return err
		}
		hierarchy, err := loadAnnualCategoryHierarchyTx(ctx, tx, ledger.OwnerID)
		if err != nil {
			return err
		}
		state, err := newAnnualRollupState(ledger.Currency, ledger.MonthStartDay, &hierarchy, year, zone, loc, bounds)
		if err != nil {
			return err
		}
		if err := streamAnnualStoryRowsTx(ctx, tx, ledger.ID, bounds, state.add); err != nil {
			return err
		}
		story, err := state.finish()
		if err != nil {
			return err
		}
		storyOut = &story
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, read.ErrLedgerNotFound):
			return r.readError(err)
		case errors.Is(err, errAnnualInvalidZone):
			return httpx.NewError(http.StatusUnprocessableEntity, "Invalid time zone")
		case errors.Is(err, errAnnualEmptyYear):
			return httpx.JSON(c, http.StatusOK, nil)
		case errors.Is(err, errAnnualProblem):
			return httpx.NewError(http.StatusUnprocessableEntity, "Invalid annual report data")
		default:
			r.logger.Error("年度故事读取失败", "error", err)
			return httpx.NewError(http.StatusInternalServerError, "Internal server error")
		}
	}
	if previewOut != nil {
		return httpx.JSON(c, http.StatusOK, previewOut)
	}
	if storyOut != nil {
		return httpx.JSON(c, http.StatusOK, storyOut)
	}
	return httpx.JSON(c, http.StatusOK, nil)
}
