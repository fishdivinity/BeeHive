package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"

	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/store"
)

// mergedPayloadForStoredChange 按上游 _winner 语义把存储行 payload 用当前投影补齐。
func (e *Engine) mergedPayloadForStoredChange(ctx context.Context, tx *sql.Tx, ch *store.Change) (map[string]any, error) {
	payload, err := e.decodePayload(ch.Payload)
	if err != nil {
		return nil, err
	}
	if ch.Action == ActionDelete {
		return payload, nil
	}
	switch ch.Scope {
	case ScopeUser:
		spec, ok := contract.MergeSpecFor(ScopeUser, ch.EntityType)
		if !ok {
			return payload, nil
		}
		proj, found, err := readProjectionPayload(ctx, tx, spec, ch.ScopeKey, ch.EntitySyncID)
		if err != nil {
			return nil, err
		}
		if found {
			maps.Copy(payload, proj)
		}
	case ScopeLedger:
		if ch.EntityType == "ledger" {
			ledgerID := ch.ScopeKey
			if ch.LedgerID != nil {
				ledgerID = *ch.LedgerID
			}
			var (
				name     sql.NullString
				currency sql.NullString
				month    sql.NullInt64
			)
			err := tx.QueryRowContext(ctx, `SELECT name, currency, month_start_day FROM ledgers WHERE id = ?`, ledgerID).Scan(&name, &currency, &month)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("读账本 meta：%w", err)
			}
			if err == nil {
				if name.Valid {
					payload["ledgerName"] = name.String
				}
				if currency.Valid {
					payload["currency"] = currency.String
				}
				if month.Valid {
					payload["monthStartDay"] = month.Int64
				}
			}
			return payload, nil
		}
		spec, ok := contract.MergeSpecFor(ScopeLedger, ch.EntityType)
		if !ok {
			return payload, nil
		}
		scopeKey := ch.ScopeKey
		if ch.LedgerID != nil {
			scopeKey = *ch.LedgerID
		}
		proj, found, err := readProjectionPayload(ctx, tx, spec, scopeKey, ch.EntitySyncID)
		if err != nil {
			return nil, err
		}
		if found {
			maps.Copy(payload, proj)
		}
	}
	return payload, nil
}

func (e *Engine) winnerForStoredChange(ctx context.Context, tx *sql.Tx, ch *store.Change, ledgerExternalID string) (*ChangeDTO, error) {
	payload, err := e.mergedPayloadForStoredChange(ctx, tx, ch)
	if err != nil {
		return nil, err
	}
	ledgerID := ledgerExternalID
	if ch.Scope == ScopeUser {
		ledgerID = UserGlobalSentinel
	}
	return &ChangeDTO{
		ChangeID:          ch.Seq,
		LedgerID:          ledgerID,
		EntityType:        ch.EntityType,
		EntitySyncID:      ch.EntitySyncID,
		Action:            ch.Action,
		Payload:           payload,
		UpdatedAt:         formatTimestamp(ch.UpdatedAt),
		UpdatedByDeviceID: ch.UpdatedByDeviceID,
		Scope:             ch.Scope,
	}, nil
}
