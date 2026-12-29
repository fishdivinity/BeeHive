package routers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

type ownershipCacheFixture struct {
	env            *adminTestEnv
	tokenA, tokenB string
	idA, idB       string
}

func newOwnershipCacheFixture(t *testing.T) *ownershipCacheFixture {
	t.Helper()
	env := newAdminTestEnv(t, nil)
	tokenA, _, idA := env.register("own-cache-a@example.com", "web")
	tokenB, _, idB := env.register("own-cache-b@example.com", "app")
	now := store.FormatTime(env.now)
	env.exec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l1', ?, 'EXT-L1', 'Shared', 'CNY', 1, ?)`, idA, now)
	env.exec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l2', ?, 'EXT-L2', 'Other', 'CNY', 1, ?)`, idA, now)
	env.exec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l1', ?, 'owner', ?)`, idA, now)
	env.exec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l1', ?, 'editor', ?)`, idB, now)
	env.exec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l2', ?, 'owner', ?)`, idA, now)

	// A 与 B 各有一套 user-global 资源；共享账本快照里的账户/分类/标签来自 owner。
	env.exec(`INSERT INTO user_account_projection(user_id,sync_id,name,account_type,currency,initial_balance,hidden)
		VALUES (?, 'acc-a', 'A-Account', 'cash', 'CNY', 999, 0)`, idA)
	env.exec(`INSERT INTO user_account_projection(user_id,sync_id,name,account_type,currency,initial_balance,hidden)
		VALUES (?, 'acc-b', 'B-Account', 'cash', 'CNY', 50, 0)`, idB)
	env.exec(`INSERT INTO user_category_projection(user_id,sync_id,name,kind,level,sort_order)
		VALUES (?, 'cat-a', 'A-Category', 'expense', 1, 1)`, idA)
	env.exec(`INSERT INTO user_category_projection(user_id,sync_id,name,kind,level,sort_order)
		VALUES (?, 'cat-b', 'B-Category', 'expense', 1, 1)`, idB)
	env.exec(`INSERT INTO user_tag_projection(user_id,sync_id,name,color)
		VALUES (?, 'tag-a', 'A-Tag', '#111111')`, idA)
	env.exec(`INSERT INTO user_tag_projection(user_id,sync_id,name,color)
		VALUES (?, 'tag-b', 'B-Tag', '#222222')`, idB)

	ctx := context.Background()
	if err := env.store.WithTx(ctx, func(tx *sql.Tx) error {
		for _, row := range []struct{ lid, ext string }{{"l1", "EXT-L1"}, {"l2", "EXT-L2"}} {
			lid := row.lid
			if err := store.Append(ctx, tx, &store.Change{
				Scope: "ledger", ScopeKey: lid, LedgerID: &lid, UserID: idA,
				EntityType: "ledger", EntitySyncID: row.ext, Action: "upsert",
				Payload: []byte(`{"ledgerName":"Book"}`), UpdatedAt: env.now.Add(-time.Minute),
				UpdatedByUserID: &idA,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed ledger changes: %v", err)
	}
	return &ownershipCacheFixture{env: env, tokenA: tokenA, tokenB: tokenB, idA: idA, idB: idB}
}

func (f *ownershipCacheFixture) full(t *testing.T, token, externalID string) (content string, changeID int64) {
	t.Helper()
	status, body, raw := f.env.send(token, http.MethodGet, "/api/v1/sync/full?ledger_id="+externalID, nil)
	if status != http.StatusOK {
		t.Fatalf("sync/full %s = %d %s", externalID, status, raw)
	}
	snap, ok := body["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("sync/full %s missing snapshot: %s", externalID, raw)
	}
	payload, _ := snap["payload"].(map[string]any)
	content, _ = payload["content"].(string)
	change, _ := snap["change_id"].(float64)
	return content, int64(change)
}

func (f *ownershipCacheFixture) transfer(t *testing.T, token, externalID, target string) (int, []byte) {
	t.Helper()
	status, _, raw := f.env.send(token, http.MethodPost, "/api/v1/ledgers/"+externalID+"/transfer",
		map[string]any{"new_owner_user_id": target})
	return status, raw
}

func decodeFullContent(t *testing.T, content string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatalf("decode snapshot content: %v (%s)", err, content)
	}
	return doc
}

func snapshotSectionNames(doc map[string]any, section string) []string {
	items, _ := doc[section].([]any)
	out := make([]string, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		if name, ok := item["name"].(string); ok {
			out = append(out, name)
		}
	}
	return out
}

func snapshotAccountBalance(doc map[string]any, name string) (float64, bool) {
	accounts, _ := doc["accounts"].([]any)
	for _, raw := range accounts {
		item, _ := raw.(map[string]any)
		if item["name"] == name {
			v, ok := item["initialBalance"].(float64)
			return v, ok
		}
	}
	return 0, false
}

func requireSnapshotNames(t *testing.T, label, content string, wantPresent, wantAbsent []string) map[string]any {
	t.Helper()
	doc := decodeFullContent(t, content)
	all := append([]string{}, snapshotSectionNames(doc, "accounts")...)
	all = append(all, snapshotSectionNames(doc, "categories")...)
	all = append(all, snapshotSectionNames(doc, "tags")...)
	has := map[string]bool{}
	for _, name := range all {
		has[name] = true
	}
	for _, name := range wantPresent {
		if !has[name] {
			t.Fatalf("%s: missing %q in snapshot (accounts=%v categories=%v tags=%v)",
				label, name, snapshotSectionNames(doc, "accounts"), snapshotSectionNames(doc, "categories"), snapshotSectionNames(doc, "tags"))
		}
	}
	for _, name := range wantAbsent {
		if has[name] {
			t.Fatalf("%s: unexpected %q in snapshot (accounts=%v categories=%v tags=%v)",
				label, name, snapshotSectionNames(doc, "accounts"), snapshotSectionNames(doc, "categories"), snapshotSectionNames(doc, "tags"))
		}
	}
	return doc
}

func TestFullCacheOwnershipTransferIsolatesOwnerAndMaskedViewsHTTP(t *testing.T) {
	f := newOwnershipCacheFixture(t)

	// A 为 owner、B 为 editor：预热 A 的 owner 视图与 A 的脱敏副本（B 请求生成）。
	aContent, aChange := f.full(t, f.tokenA, "EXT-L1")
	aDoc := requireSnapshotNames(t, "A owner before", aContent,
		[]string{"A-Account", "A-Category", "A-Tag"}, []string{"B-Account", "B-Category", "B-Tag"})
	if bal, ok := snapshotAccountBalance(aDoc, "A-Account"); !ok || bal != 999 {
		t.Fatalf("A owner balance = %v ok=%v, want 999", bal, ok)
	}
	bMaskedBefore, bMaskedChange := f.full(t, f.tokenB, "EXT-L1")
	maskedDoc := requireSnapshotNames(t, "B editor before", bMaskedBefore,
		[]string{"A-Account", "A-Category", "A-Tag"}, []string{"B-Account", "B-Category", "B-Tag"})
	if bal, ok := snapshotAccountBalance(maskedDoc, "A-Account"); !ok || bal != 0 {
		t.Fatalf("B editor before balance = %v ok=%v, want masked 0", bal, ok)
	}
	if bMaskedChange != aChange {
		t.Fatalf("editor and owner version differ before transfer: %d vs %d", bMaskedChange, aChange)
	}

	// 非 owner 发起转移必须失败，且不使已有缓存失效。
	if status, raw := f.transfer(t, f.tokenB, "EXT-L1", f.idB); status != http.StatusNotFound {
		t.Fatalf("editor transfer = %d %s, want 404", status, raw)
	}
	if content, change := f.full(t, f.tokenA, "EXT-L1"); content != aContent || change != aChange {
		t.Fatal("failed transfer changed A owner cache")
	}

	logCountBefore := f.env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE ledger_id='l1'`)
	logMaxBefore := f.env.scalarInt(`SELECT COALESCE(MAX(seq),0) FROM change_log WHERE ledger_id='l1'`)

	if status, raw := f.transfer(t, f.tokenA, "EXT-L1", f.idB); status != http.StatusOK {
		t.Fatalf("A -> B transfer = %d %s", status, raw)
	}
	// 所有权转移不写 change_log：version 必须保持完全相同。
	if got := f.env.scalarInt(`SELECT COUNT(*) FROM change_log WHERE ledger_id='l1'`); got != logCountBefore {
		t.Fatalf("transfer wrote change_log: count %d -> %d", logCountBefore, got)
	}
	if got := f.env.scalarInt(`SELECT COALESCE(MAX(seq),0) FROM change_log WHERE ledger_id='l1'`); got != logMaxBefore {
		t.Fatalf("transfer advanced change_log max seq: %d -> %d", logMaxBefore, got)
	}

	// B 成为 owner：必须看到 B 自己的 owner 视图，不能命中 A 的旧 owner/脱敏缓存。
	bOwner, bOwnerChange := f.full(t, f.tokenB, "EXT-L1")
	if bOwnerChange != aChange {
		t.Fatalf("B owner change_id = %d, want unchanged %d", bOwnerChange, aChange)
	}
	bDoc := requireSnapshotNames(t, "B owner after transfer", bOwner,
		[]string{"B-Account", "B-Category", "B-Tag"}, []string{"A-Account", "A-Category", "A-Tag"})
	if bal, ok := snapshotAccountBalance(bDoc, "B-Account"); !ok || bal != 50 {
		t.Fatalf("B owner balance = %v ok=%v, want 50", bal, ok)
	}

	// A 降为 editor：必须得到基于 B owner 投影的脱敏视图，而不是旧的 A 内容。
	aEditor, aEditorChange := f.full(t, f.tokenA, "EXT-L1")
	if aEditorChange != aChange {
		t.Fatalf("A editor change_id = %d, want unchanged %d", aEditorChange, aChange)
	}
	aEditorDoc := requireSnapshotNames(t, "A editor after transfer", aEditor,
		[]string{"B-Account", "B-Category", "B-Tag"}, []string{"A-Account", "A-Category", "A-Tag"})
	if bal, ok := snapshotAccountBalance(aEditorDoc, "B-Account"); !ok || bal != 0 {
		t.Fatalf("A editor balance = %v ok=%v, want masked 0", bal, ok)
	}
}

func TestFullCacheOwnershipTransferInvalidatesOnlyTargetLedgerHTTP(t *testing.T) {
	f := newOwnershipCacheFixture(t)

	// 预热 l1 的 owner + 脱敏缓存，以及另一个账本 l2 的 owner 缓存。
	l1Old, l1Change := f.full(t, f.tokenA, "EXT-L1")
	l1MaskedOld, _ := f.full(t, f.tokenB, "EXT-L1")
	l2Old, l2Change := f.full(t, f.tokenA, "EXT-L2")
	requireSnapshotNames(t, "l1 old", l1Old,
		[]string{"A-Account", "A-Category", "A-Tag"}, []string{"B-Account", "B-Category", "B-Tag"})
	requireSnapshotNames(t, "l2 old", l2Old,
		[]string{"A-Account", "A-Category", "A-Tag"}, nil)

	// 模拟同 version（无 change_log 推进）下 A 的 user-global 内容变化。
	f.env.exec(`UPDATE user_account_projection SET name='A-Account-Mutated' WHERE user_id=? AND sync_id='acc-a'`, f.idA)
	f.env.exec(`UPDATE user_category_projection SET name='A-Category-Mutated' WHERE user_id=? AND sync_id='cat-a'`, f.idA)
	f.env.exec(`UPDATE user_tag_projection SET name='A-Tag-Mutated' WHERE user_id=? AND sync_id='tag-a'`, f.idA)

	// 失败的转移不得使 l1 或 l2 的缓存失效。
	if status, raw := f.transfer(t, f.tokenB, "EXT-L1", f.idB); status != http.StatusNotFound {
		t.Fatalf("editor transfer = %d %s, want 404", status, raw)
	}
	if content, change := f.full(t, f.tokenA, "EXT-L1"); content != l1Old || change != l1Change {
		t.Fatal("failed transfer invalidated l1 owner cache")
	}
	if content, _ := f.full(t, f.tokenB, "EXT-L1"); content != l1MaskedOld {
		t.Fatal("failed transfer invalidated l1 masked cache")
	}
	if content, change := f.full(t, f.tokenA, "EXT-L2"); content != l2Old || change != l2Change {
		t.Fatal("failed transfer invalidated unrelated ledger l2 cache")
	}

	// A -> B 成功后立即 B -> A，期间不请求 l1 的 /sync/full：若转移没有主动失效，
	// 旧 A 条目（同 owner、同 version）会在转回 A 后被命中并返回旧内容。
	if status, raw := f.transfer(t, f.tokenA, "EXT-L1", f.idB); status != http.StatusOK {
		t.Fatalf("A -> B transfer = %d %s", status, raw)
	}
	if status, raw := f.transfer(t, f.tokenB, "EXT-L1", f.idA); status != http.StatusOK {
		t.Fatalf("B -> A transfer = %d %s", status, raw)
	}

	// A 重新成为 owner：必须用量化后的新投影重建，而不是同 version 的旧缓存。
	aNew, aNewChange := f.full(t, f.tokenA, "EXT-L1")
	if aNewChange != l1Change {
		t.Fatalf("transfer-back change_id = %d, want unchanged %d", aNewChange, l1Change)
	}
	aDoc := requireSnapshotNames(t, "A owner after transfer-back", aNew,
		[]string{"A-Account-Mutated", "A-Category-Mutated", "A-Tag-Mutated"},
		[]string{"A-Account", "A-Category", "A-Tag", "B-Account", "B-Category", "B-Tag"})
	if bal, ok := snapshotAccountBalance(aDoc, "A-Account-Mutated"); !ok || bal != 999 {
		t.Fatalf("A owner after transfer-back balance = %v ok=%v, want 999", bal, ok)
	}

	// 降为 editor 的 B 必须得到新 A owner 视图的脱敏副本，不能复用旧脱敏缓存或 B 的内容。
	bEditorNew, _ := f.full(t, f.tokenB, "EXT-L1")
	bDoc := requireSnapshotNames(t, "B editor after transfer-back", bEditorNew,
		[]string{"A-Account-Mutated", "A-Category-Mutated", "A-Tag-Mutated"},
		[]string{"A-Account", "A-Category", "A-Tag", "B-Account", "B-Category", "B-Tag"})
	if bal, ok := snapshotAccountBalance(bDoc, "A-Account-Mutated"); !ok || bal != 0 {
		t.Fatalf("B editor after transfer-back balance = %v ok=%v, want masked 0", bal, ok)
	}

	// 另一账本 l2 的缓存不应被 l1 的所有权转移波及。
	if content, change := f.full(t, f.tokenA, "EXT-L2"); content != l2Old || change != l2Change {
		t.Fatal("l1 ownership transfers invalidated unrelated ledger l2 cache")
	}
}
