package write

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ExchangeRateOverrideOut is the response shape of PUT/DELETE
// /write/exchange-rate-overrides (upstream ExchangeRateOverrideWriteOut).
type ExchangeRateOverrideOut struct {
	SyncID        string  `json:"sync_id"`
	BaseCurrency  string  `json:"base_currency"`
	QuoteCurrency string  `json:"quote_currency"`
	Rate          *string `json:"rate"`
	Cursor        int64   `json:"-"`
}

func findExchangeRateOverrideTx(ctx context.Context, tx *sql.Tx, userID, base, quote string) (string, error) {
	var syncID string
	err := tx.QueryRowContext(ctx, `
		SELECT sync_id FROM user_exchange_rate_projection
		WHERE user_id = ? AND base_currency = ? AND quote_currency = ? LIMIT 1`,
		userID, base, quote).Scan(&syncID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", &UnexpectedError{Err: fmt.Errorf("查汇率覆盖：%w", err)}
	}
	return syncID, nil
}

// PutExchangeRateOverride handles PUT /write/exchange-rate-overrides.
func (e *Engine) PutExchangeRateOverride(ctx context.Context, sc Scope, base, quote, rate string) (*ExchangeRateOverrideOut, error) {
	base = strings.ToUpper(strings.TrimSpace(base))
	quote = strings.ToUpper(strings.TrimSpace(quote))
	if base == quote {
		return nil, validationf("base and quote must differ")
	}
	rateVal, err := parseRateFloat(rate)
	if err != nil {
		return nil, validationf("rate must be a number")
	}
	if !(rateVal > 0.000001 && rateVal < 1e9) {
		return nil, validationf("rate out of range")
	}
	sc.IdempotencyKey = ""
	sc.LedgerExternalID = ""
	sc.FingerprintPayload = nil
	res, err := e.execute(ctx, execRequest{
		scope:      sc,
		payload:    map[string]any{},
		strictBase: false,
		skipLedger: true,
		newResult:  func() replayable { return &commitMetaWrapper{} },
		run: func(ctx context.Context, tx *sql.Tx, _ *ledgerRef, now time.Time) (replayable, error) {
			syncID, err := findExchangeRateOverrideTx(ctx, tx, sc.UserID, base, quote)
			if err != nil {
				return nil, err
			}
			if syncID == "" {
				syncID = "rate-" + uuid.NewString()
			}
			wire := map[string]any{
				"syncId":        syncID,
				"baseCurrency":  base,
				"quoteCurrency": quote,
				"rate":          rate,
				"updatedAt":     formatISO(now),
			}
			seq, err := emitUserEntityUpsert(ctx, tx, sc.UserID, "exchange_rate_override", syncID, wire, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			rateCopy := rate
			return &commitMetaWrapper{value: &ExchangeRateOverrideOut{
				SyncID: syncID, BaseCurrency: base, QuoteCurrency: quote, Rate: &rateCopy, Cursor: seq,
			}}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*commitMetaWrapper).value.(*ExchangeRateOverrideOut), nil
}

func parseRateFloat(raw string) (float64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("empty rate")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return f, nil
}

// commitMetaWrapper lets execute's replayable interface carry a custom response.
type commitMetaWrapper struct {
	value any
}

func (w *commitMetaWrapper) setReplayed(bool) {}

// DeleteExchangeRateOverride handles DELETE /write/exchange-rate-overrides.
func (e *Engine) DeleteExchangeRateOverride(ctx context.Context, sc Scope, base, quote string) (*ExchangeRateOverrideOut, error) {
	base = strings.ToUpper(strings.TrimSpace(base))
	quote = strings.ToUpper(strings.TrimSpace(quote))
	sc.IdempotencyKey = ""
	sc.LedgerExternalID = ""
	sc.FingerprintPayload = nil
	res, err := e.execute(ctx, execRequest{
		scope:      sc,
		payload:    map[string]any{},
		strictBase: false,
		skipLedger: true,
		newResult:  func() replayable { return &commitMetaWrapper{} },
		run: func(ctx context.Context, tx *sql.Tx, _ *ledgerRef, now time.Time) (replayable, error) {
			syncID, err := findExchangeRateOverrideTx(ctx, tx, sc.UserID, base, quote)
			if err != nil {
				return nil, err
			}
			if syncID == "" {
				return nil, &NotFoundError{Message: "override not found"}
			}
			seq, err := emitUserEntityDelete(ctx, tx, sc.UserID, "exchange_rate_override", syncID, sc.DeviceID, now)
			if err != nil {
				return nil, err
			}
			return &commitMetaWrapper{value: &ExchangeRateOverrideOut{
				SyncID: syncID, BaseCurrency: base, QuoteCurrency: quote, Rate: nil, Cursor: seq,
			}}, nil
		},
	})
	if err != nil {
		return nil, err
	}
	return res.(*commitMetaWrapper).value.(*ExchangeRateOverrideOut), nil
}
