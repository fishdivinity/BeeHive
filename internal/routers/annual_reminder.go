package routers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
)

const annualReminderActionMessage = "Input should be 'status', 'claim', 'hide', 'view', 'mute', 'enable' or 'undo'"

type annualReminderOut struct {
	Granted    bool  `json:"granted"`
	Muted      bool  `json:"muted"`
	ShownYear  int64 `json:"shownYear"`
	ShownAt    int64 `json:"shownAt"`
	ViewedYear int64 `json:"viewedYear"`
	HiddenYear int64 `json:"hiddenYear"`
}

func isAnnualReminderAction(action string) bool {
	switch action {
	case "status", "claim", "hide", "view", "mute", "enable", "undo":
		return true
	default:
		return false
	}
}

func parseAnnualReminderYear(value any) (int64, bool) {
	switch typed := value.(type) {
	case json.Number:
		if parsed, err := strconv.ParseInt(typed.String(), 10, 64); err == nil {
			return parsed, true
		}
		parsedFloat, err := strconv.ParseFloat(typed.String(), 64)
		if err != nil || math.IsNaN(parsedFloat) || math.IsInf(parsedFloat, 0) || math.Trunc(parsedFloat) != parsedFloat {
			return 0, false
		}
		if parsedFloat < math.MinInt64 || parsedFloat >= math.MaxInt64 {
			return 0, false
		}
		return int64(parsedFloat), true
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		if err != nil {
			return 0, false
		}
		return parsed, true
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || math.Trunc(typed) != typed {
			return 0, false
		}
		return int64(typed), true
	default:
		return 0, false
	}
}

func decodeAnnualReminderCommand(c fiber.Ctx) (action string, year int64, apiErr *httpx.APIError) {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		return "", 0, validationError("body", "Field required")
	}
	if raw[0] != '{' {
		return "", 0, validationError("body", "Input should be a valid JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return "", 0, validationError("body", "Invalid JSON body")
	}
	if err := decoder.Decode(new(any)); err == nil {
		return "", 0, validationError("body", "Invalid JSON body")
	} else if !errors.Is(err, io.EOF) {
		return "", 0, validationError("body", "Invalid JSON body")
	}
	actionValue, exists := object["action"]
	if !exists {
		return "", 0, validationError("action", "Field required")
	}
	action, ok := actionValue.(string)
	if !ok || !isAnnualReminderAction(action) {
		return "", 0, validationError("action", annualReminderActionMessage)
	}
	yearValue, exists := object["year"]
	if !exists {
		return "", 0, validationError("year", "Field required")
	}
	year, ok = parseAnnualReminderYear(yearValue)
	if !ok {
		return "", 0, validationError("year", "Input should be a valid integer")
	}
	if year < 1901 {
		return "", 0, validationError("year", "Input should be greater than or equal to 1901")
	}
	if year > 9997 {
		return "", 0, validationError("year", "Input should be less than or equal to 9997")
	}
	return action, year, nil
}

func (p *Profile) annualReminder(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	action, year, apiErr := decodeAnnualReminderCommand(c)
	if apiErr != nil {
		return apiErr
	}
	c.Set(fiber.HeaderCacheControl, "private, no-store")
	state, err := p.applyAnnualReminder(c.Context(), authCtx.User.ID, action, year)
	if err != nil {
		return p.internalError(err)
	}
	return httpx.JSON(c, http.StatusOK, state)
}

func (p *Profile) applyAnnualReminder(
	ctx context.Context, userID, action string, year int64,
) (annualReminderOut, error) {
	var out annualReminderOut
	shownAt := p.auth.now().UnixMilli()
	err := p.auth.st.WithTx(ctx, func(tx *sql.Tx) error {
		if action != "status" {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO annual_reminders (user_id) VALUES (?)`, userID,
			); err != nil {
				return fmt.Errorf("初始化年度提醒：%w", err)
			}
			switch action {
			case "claim":
				result, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET shown_year = ?, shown_at = ?
					WHERE user_id = ? AND muted = 0
					  AND shown_year < ? AND hidden_year < ? AND viewed_year < ?`,
					year, shownAt, userID, year, year, year)
				if err != nil {
					return fmt.Errorf("认领年度提醒：%w", err)
				}
				affected, err := result.RowsAffected()
				if err != nil {
					return fmt.Errorf("统计年度提醒更新：%w", err)
				}
				out.Granted = affected == 1
			case "hide":
				if _, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET hidden_year = ?
					WHERE user_id = ? AND hidden_year < ?`, year, userID, year,
				); err != nil {
					return fmt.Errorf("隐藏年度提醒：%w", err)
				}
			case "view":
				if _, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET viewed_year = ?
					WHERE user_id = ? AND viewed_year < ?`, year, userID, year,
				); err != nil {
					return fmt.Errorf("标记年度已查看：%w", err)
				}
			case "enable":
				// 只有撤销后的重新启用会把撤回的年份抬到当前邀请年份。
				if _, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET hidden_year = shown_year
					WHERE user_id = ? AND hidden_year < shown_year`, userID,
				); err != nil {
					return fmt.Errorf("恢复年度提醒：%w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET muted = 0 WHERE user_id = ?`, userID,
				); err != nil {
					return fmt.Errorf("取消年度提醒静音：%w", err)
				}
			case "mute", "undo":
				muted := 0
				if action == "mute" {
					muted = 1
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE annual_reminders SET muted = ? WHERE user_id = ?`, muted, userID,
				); err != nil {
					return fmt.Errorf("更新年度提醒静音：%w", err)
				}
			}
		}
		var muted, shownYear, storedShownAt, viewedYear, hiddenYear int64
		err := tx.QueryRowContext(ctx, `
			SELECT muted, shown_year, shown_at, viewed_year, hidden_year
			FROM annual_reminders WHERE user_id = ?`, userID,
		).Scan(&muted, &shownYear, &storedShownAt, &viewedYear, &hiddenYear)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("读取年度提醒：%w", err)
		}
		out.Muted = muted != 0
		out.ShownYear = shownYear
		out.ShownAt = storedShownAt
		out.ViewedYear = viewedYear
		out.HiddenYear = hiddenYear
		return nil
	})
	if err != nil {
		return annualReminderOut{}, err
	}
	return out, nil
}
