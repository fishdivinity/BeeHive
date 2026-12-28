package routers

import (
	"net/http"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read"
)

func (r *Read) workspaceAttachments(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	if !readQueryHas(c, "ledger_id") {
		return readQueryValidationError("ledger_id", "Field required")
	}
	ledgerID := readQueryString(c, "ledger_id")
	if ledgerID == "" {
		return readQueryValidationError("ledger_id", "String should have at least 1 character")
	}
	filter := read.GalleryAttachmentFilter{
		LedgerID:        ledgerID,
		Q:               readQueryString(c, "q"),
		CategorySyncID:  readQueryString(c, "category_sync_id"),
		IncludeChildren: true,
	}
	if runeLen(filter.Q) > 200 {
		return readQueryValidationError("q", "String should have at most 200 characters")
	}
	var apiErr *httpx.APIError
	if readQueryHas(c, "include_children") {
		if filter.IncludeChildren, apiErr = readQueryBool(c, "include_children"); apiErr != nil {
			return apiErr
		}
	}
	if readQueryHas(c, "direct_only") {
		if filter.DirectOnly, apiErr = readQueryBool(c, "direct_only"); apiErr != nil {
			return apiErr
		}
	}
	if filter.DateFrom, apiErr = readQueryDateTime(c, "date_from"); apiErr != nil {
		return apiErr
	}
	if filter.DateTo, apiErr = readQueryDateTime(c, "date_to"); apiErr != nil {
		return apiErr
	}
	if filter.Limit, apiErr = readQueryLimit(c); apiErr != nil {
		return apiErr
	}
	if filter.Offset, apiErr = readQueryOffset(c); apiErr != nil {
		return apiErr
	}
	out, err := r.svc.GalleryAttachments(c.Context(), userID, filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}
