package write_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
	"github.com/fishdivinity/beehive/internal/sync"
	"github.com/fishdivinity/beehive/internal/write"
)

func openCompatStore(t *testing.T) (context.Context, *store.Store, time.Time) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "compat.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO users(id,email,password_hash,is_admin,is_enabled,created_at)
			VALUES ('u1','u1@example.com','x',0,1,?)`, store.FormatTime(now)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO devices(id,user_id,name,platform,last_seen_at,created_at)
			VALUES ('d1','u1','app-device','app',?,?)`, store.FormatTime(now), store.FormatTime(now)); err != nil {
			return err
		}
		for _, lid := range []struct{ id, ext string }{{"lid1", "L1"}, {"lid2", "L2"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
				VALUES (?, 'u1', ?, ?, 'CNY', 1, ?)`, lid.id, lid.ext, lid.ext, store.FormatTime(now)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
				VALUES (?, 'u1', 'owner', ?)`, lid.id, store.FormatTime(now)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return ctx, st, now
}

func TestSyncPushEmptyTagsNullAndSnapshotOmitsKey(t *testing.T) {
	ctx, st, now := openCompatStore(t)
	clock := func() time.Time { return now }
	syncEng, err := sync.New(st, sync.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := syncEng.Push(ctx, "u1", sync.PushRequest{
		DeviceID: "d1",
		Changes: []sync.PushChange{{
			LedgerID:     new("L1"),
			EntityType:   "transaction",
			EntitySyncID: "tx_sync_empty",
			Action:       "upsert",
			UpdatedAt:    now.Add(-time.Second),
			Payload: map[string]any{
				"syncId":            "tx_sync_empty",
				"type":              "expense",
				"amount":            5.0,
				"happenedAt":        "2026-05-01T00:00:00+00:00",
				"tags":              []any{},
				"excludeFromStats":  false,
				"excludeFromBudget": false,
			},
		}},
	})
	if err != nil || resp.Accepted != 1 {
		t.Fatalf("sync push empty tags: resp=%+v err=%v", resp, err)
	}
	var tagsCSV, tagIDs sql.NullString
	if err := st.WithTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT tags_csv, tag_sync_ids_json FROM read_tx_projection
			WHERE ledger_id='lid1' AND sync_id='tx_sync_empty'`).Scan(&tagsCSV, &tagIDs)
	}); err != nil {
		t.Fatal(err)
	}
	if tagsCSV.Valid || tagIDs.Valid {
		t.Fatalf("sync push empty tags must land NULL: tags_csv=%v tag_ids=%v", tagsCSV, tagIDs)
	}
	// 读回快照：空 tags 不产生键。
	full, err := syncEng.Full(ctx, "u1", "L1")
	if err != nil || full.Snapshot == nil {
		t.Fatalf("full snapshot: %+v err=%v", full, err)
	}
	content, ok := full.Snapshot.Payload["content"].(string)
	if !ok {
		t.Fatalf("snapshot content must be JSON string: %#v", full.Snapshot.Payload["content"])
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(content), &snap); err != nil {
		t.Fatal(err)
	}
	items, _ := snap["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("snapshot items = %#v", snap["items"])
	}
	item := items[0].(map[string]any)
	if _, has := item["tags"]; has {
		t.Fatalf("snapshot item must omit empty tags: %#v", item)
	}
	if _, has := item["tagIds"]; has {
		t.Fatalf("snapshot item must omit empty tagIds: %#v", item)
	}
}

func TestWriterAndSyncProjectionColumnsMatch(t *testing.T) {
	ctx, st, now := openCompatStore(t)
	clock := func() time.Time { return now }
	syncEng, err := sync.New(st, sync.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	writeEng, err := write.New(st, write.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	basePayload := map[string]any{
		"syncId":            "tx_sync_eq",
		"type":              "expense",
		"amount":            7.5,
		"happenedAt":        "2026-05-01T00:00:00+00:00",
		"note":              "same",
		"categoryId":        "cat1",
		"categoryName":      "Food",
		"categoryKind":      "expense",
		"accountId":         "acc1",
		"accountName":       "Cash",
		"tags":              "x,y",
		"tagIds":            []any{"tag1"},
		"attachments":       []any{},
		"excludeFromStats":  true,
		"excludeFromBudget": false,
		"currencyCode":      "USD",
		"nativeAmount":      8.0,
	}
	resp, err := syncEng.Push(ctx, "u1", sync.PushRequest{
		DeviceID: "d1",
		Changes: []sync.PushChange{{
			LedgerID:     new("L2"),
			EntityType:   "transaction",
			EntitySyncID: "tx_sync_eq",
			Action:       "upsert",
			UpdatedAt:    now.Add(-time.Second),
			Payload:      basePayload,
		}},
	})
	if err != nil || resp.Accepted != 1 {
		t.Fatalf("sync push: resp=%+v err=%v", resp, err)
	}
	meta, err := writeEng.CreateTransaction(ctx, write.Scope{
		UserID:           "u1",
		DeviceID:         "d-web",
		LedgerExternalID: "L2",
		Method:           "POST",
		Path:             "/api/v1/write/ledgers/L2/transactions",
	}, map[string]any{
		"tx_type":             "expense",
		"amount":              7.5,
		"happened_at":         "2026-05-01T00:00:00+00:00",
		"note":                "same",
		"category_id":         "cat1",
		"category_name":       "Food",
		"category_kind":       "expense",
		"account_id":          "acc1",
		"account_name":        "Cash",
		"tags":                "x,y",
		"tag_ids":             []any{"tag1"},
		"attachments":         []any{},
		"exclude_from_stats":  true,
		"exclude_from_budget": false,
		"currency_code":       "USD",
		"native_amount":       8.0,
	})
	if err != nil {
		t.Fatalf("write create: %v", err)
	}
	writeID := *meta.EntityID

	cols := `tx_type,amount,happened_at,note,category_sync_id,category_name,category_kind,
		account_sync_id,account_name,from_account_sync_id,from_account_name,
		to_account_sync_id,to_account_name,tags_csv,tag_sync_ids_json,attachments_json,
		tx_index,created_by_user_id,last_edited_by_user_id,exclude_from_stats,
		exclude_from_budget,currency_code,native_amount`
	readRow := func(ledgerID, syncID string) []any {
		t.Helper()
		vals := make([]any, 23)
		ptrs := make([]any, 23)
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := st.WithTx(ctx, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT `+cols+` FROM read_tx_projection
				WHERE ledger_id=? AND sync_id=?`, ledgerID, syncID).Scan(ptrs...)
		}); err != nil {
			t.Fatalf("read projection %s/%s: %v", ledgerID, syncID, err)
		}
		return vals
	}
	syncRow := readRow("lid2", "tx_sync_eq")
	writeRow := readRow("lid2", writeID)
	if !reflect.DeepEqual(syncRow, writeRow) {
		t.Fatalf("writer/sync projection columns differ:\n sync: %#v\nwrite: %#v", syncRow, writeRow)
	}
	// 共享 helper 空值 NULL 断言。
	if got := write.TagsCSVValue([]any{}); got != nil {
		t.Fatalf("TagsCSVValue empty array = %#v", got)
	}
	if got := write.TagsCSVValue([]string{"  "}); got != nil {
		t.Fatalf("TagsCSVValue blank strings = %#v", got)
	}
	if got := write.TagSyncIDsJSON([]string{}); got != nil {
		t.Fatalf("TagSyncIDsJSON empty = %#v", got)
	}
	if got := write.AttachmentsJSON([]any{}); got != "[]" {
		t.Fatalf("AttachmentsJSON empty = %#v", got)
	}
}

//go:fix inline
func strPtr(s string) *string { return new(s) }
