package routers

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read"
)

func readQueryValidationError(field, message string) *httpx.APIError {
	return httpx.ValidationError([]any{map[string]any{
		"loc":  []any{"query", field},
		"msg":  message,
		"type": "value_error",
	}})
}

func readQueryHas(c fiber.Ctx, key string) bool {
	return c.Request().URI().QueryArgs().Has(key)
}

func readQueryString(c fiber.Ctx, key string) string {
	if !readQueryHas(c, key) {
		return ""
	}
	return string(c.Request().URI().QueryArgs().Peek(key))
}

func readQueryStringList(c fiber.Ctx, key string) []string {
	if !readQueryHas(c, key) {
		return nil
	}
	out := make([]string, 0, 2)
	c.Request().URI().QueryArgs().VisitAll(func(k, v []byte) {
		if string(k) == key {
			out = append(out, string(v))
		}
	})
	if len(out) == 0 {
		out = append(out, "")
	}
	return out
}

func readQueryInt(c fiber.Ctx, key string) (int, bool, *httpx.APIError) {
	if !readQueryHas(c, key) {
		return 0, false, nil
	}
	raw := strings.TrimSpace(readQueryString(c, key))
	if raw == "" {
		return 0, true, readQueryValidationError(key, "Input should be a valid integer")
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, true, readQueryValidationError(key, "Input should be a valid integer")
	}
	return value, true, nil
}

func readQueryLimit(c fiber.Ctx) (*int, *httpx.APIError) {
	value, present, apiErr := readQueryInt(c, "limit")
	if apiErr != nil || !present {
		return nil, apiErr
	}
	return &value, nil
}

func readQueryOffset(c fiber.Ctx) (int, *httpx.APIError) {
	value, _, apiErr := readQueryInt(c, "offset")
	return value, apiErr
}

func readQueryFloat(c fiber.Ctx, key string) (*float64, *httpx.APIError) {
	if !readQueryHas(c, key) {
		return nil, nil
	}
	raw := strings.TrimSpace(readQueryString(c, key))
	if raw == "" {
		return nil, readQueryValidationError(key, "Input should be a valid number")
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, readQueryValidationError(key, "Input should be a valid number")
	}
	return &value, nil
}

func readQueryBool(c fiber.Ctx, key string) (bool, *httpx.APIError) {
	if !readQueryHas(c, key) {
		return false, nil
	}
	raw := strings.ToLower(strings.TrimSpace(readQueryString(c, key)))
	switch raw {
	case "1", "true", "t", "yes", "y", "on":
		return true, nil
	case "0", "false", "f", "no", "n", "off":
		return false, nil
	default:
		return false, readQueryValidationError(key, "Input should be a valid boolean")
	}
}

func readQueryDateTime(c fiber.Ctx, key string) (*time.Time, *httpx.APIError) {
	if !readQueryHas(c, key) {
		return nil, nil
	}
	raw := strings.TrimSpace(readQueryString(c, key))
	if raw == "" {
		return nil, readQueryValidationError(key, "Input should be a valid datetime")
	}
	normalized := raw
	if len(normalized) > 10 && normalized[10] == ' ' {
		normalized = normalized[:10] + "T" + normalized[11:]
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	} {
		if parsed, err := time.Parse(layout, normalized); err == nil {
			utc := parsed.UTC()
			return &utc, nil
		}
	}
	return nil, readQueryValidationError(key, "Input should be a valid datetime")
}

func readQueryTZOffset(c fiber.Ctx) (int, *httpx.APIError) {
	value, _, apiErr := readQueryInt(c, "tz_offset_minutes")
	if apiErr != nil {
		return 0, apiErr
	}
	return value, nil
}

func readQueryWorkspaceTransactionFilter(c fiber.Ctx) (read.WorkspaceTransactionFilter, *httpx.APIError) {
	var out read.WorkspaceTransactionFilter
	out.LedgerID = readQueryString(c, "ledger_id")
	out.UserID = readQueryString(c, "user_id")
	out.TxType = readQueryString(c, "tx_type")
	out.AccountName = readQueryString(c, "account_name")
	out.Q = readQueryString(c, "q")
	out.TXSyncID = readQueryString(c, "tx_sync_id")
	out.TagSyncID = readQueryString(c, "tag_sync_id")
	out.CategorySyncID = readQueryString(c, "category_sync_id")
	out.AccountSyncID = readQueryString(c, "account_sync_id")
	var apiErr *httpx.APIError
	if out.AmountMin, apiErr = readQueryFloat(c, "amount_min"); apiErr != nil {
		return out, apiErr
	}
	if out.AmountMax, apiErr = readQueryFloat(c, "amount_max"); apiErr != nil {
		return out, apiErr
	}
	if out.DateFrom, apiErr = readQueryDateTime(c, "date_from"); apiErr != nil {
		return out, apiErr
	}
	if out.DateTo, apiErr = readQueryDateTime(c, "date_to"); apiErr != nil {
		return out, apiErr
	}
	if out.Limit, apiErr = readQueryLimit(c); apiErr != nil {
		return out, apiErr
	}
	if out.Offset, apiErr = readQueryOffset(c); apiErr != nil {
		return out, apiErr
	}
	return out, nil
}
