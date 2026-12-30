package routers

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/store"
)

func countFilesUnder(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !info.IsDir() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return n
}

func TestBatchAttachImageIDHTTPChain(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	tok, _, userID := env.register("batch-img@example.com", "web")
	seedLedger(t, env, "l-img", "IMG1", userID, nil)
	root := env.cfg.AttachmentStorageDir

	imgData := []byte("screenshot-image-bytes")
	imageID := env.write.imageCache.StoreImage(userID, "image/png", imgData)
	if imageID == "" {
		t.Fatal("store image returned empty id")
	}
	status, body, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{
			map[string]any{"tx_type": "expense", "amount": 12.5, "happened_at": "2026-05-01T00:00:00Z", "note": "a"},
			map[string]any{"tx_type": "expense", "amount": 7.5, "happened_at": "2026-05-01T01:00:00Z", "note": "b"},
		},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": imageID, "locale": "zh",
	}, nil)
	requireOK(t, status, body, raw, "batch attach image")
	exactKeys(t, body, "ledger_id", "base_change_id", "new_change_id", "server_timestamp", "created_sync_ids", "attachment_id")
	if strings.Contains(string(raw), "idempotency_replayed") {
		t.Fatalf("batch response leaked idempotency_replayed: %s", raw)
	}
	attachmentID, _ := body["attachment_id"].(string)
	if attachmentID == "" {
		t.Fatalf("attachment_id missing: %s", raw)
	}
	created := body["created_sync_ids"].([]any)
	if len(created) != 2 {
		t.Fatalf("created_sync_ids = %s", raw)
	}
	sha := shaHex(imgData)
	var (
		dbLedger string
		dbUser   string
		dbName   string
		dbMime   string
		dbSha    string
		dbSize   int64
		dbPath   string
		kind     string
	)
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT ledger_id, user_id, file_name, mime_type, sha256, size_bytes, storage_path, attachment_kind
		FROM attachment_files WHERE id=?`, attachmentID).Scan(&dbLedger, &dbUser, &dbName, &dbMime, &dbSha, &dbSize, &dbPath, &kind); err != nil {
		t.Fatalf("query image attachment: %v", err)
	}
	if dbLedger != "l-img" || dbUser != userID || dbName != "screenshot.png" || dbMime != "image/png" ||
		dbSha != sha || dbSize != int64(len(imgData)) || kind != "transaction" {
		t.Fatalf("image attachment row = %s/%s/%s/%s/%s/%d/%s", dbLedger, dbUser, dbName, dbMime, dbSha, dbSize, kind)
	}
	wantDir := filepath.Join(root, userID, "IMG1", sha[:2])
	if filepath.Dir(dbPath) != wantDir || !strings.HasSuffix(filepath.Base(dbPath), "_screenshot.png") {
		t.Fatalf("image storage path = %s want dir %s", dbPath, wantDir)
	}
	if got, err := os.ReadFile(dbPath); err != nil || string(got) != string(imgData) {
		t.Fatalf("image file content = %q err=%v", got, err)
	}
	// 每笔交易投影和 wire 事件都注入共享 attachment。
	for _, id := range created {
		var atts sql.NullString
		if err := env.store.DB().QueryRowContext(context.Background(), `SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l-img' AND sync_id=?`, id.(string)).Scan(&atts); err != nil {
			t.Fatalf("query tx projection: %v", err)
		}
		if !atts.Valid || !strings.Contains(atts.String, `"cloudFileId": "`+attachmentID+`"`) ||
			!strings.Contains(atts.String, `"fileName": "screenshot.png"`) ||
			!strings.Contains(atts.String, `"sha256": "`+sha+`"`) ||
			!strings.Contains(atts.String, `"sizeBytes": `+intToString(len(imgData))) {
			t.Fatalf("tx projection attachments = %q", atts.String)
		}
	}
	// change_log 事件 payload 也带附件。
	rows, err := env.store.DB().QueryContext(context.Background(), `SELECT payload FROM change_log WHERE ledger_id='l-img' AND entity_type='transaction'`)
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			t.Fatal(err)
		}
		events++
		if !strings.Contains(payload, `"cloudFileId": "`+attachmentID+`"`) {
			t.Fatalf("event payload missing attachment: %s", payload)
		}
	}
	_ = rows.Close()
	if events != 2 {
		t.Fatalf("transaction events = %d", events)
	}

	// 缓存一次性：再次使用同一 image_id 未命中 → attachment_id null，不产生文件。
	status, miss, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions":   []any{map[string]any{"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-02T00:00:00Z"}},
		"auto_ai_tag":    false, "extra_tag_name": nil, "attach_image_id": imageID, "locale": "zh",
	}, nil)
	requireOK(t, status, miss, raw, "batch attach image miss")
	if miss["attachment_id"] != nil {
		t.Fatalf("miss attachment_id = %s", raw)
	}
	missTxID := miss["created_sync_ids"].([]any)[0].(string)
	var missAtts sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l-img' AND sync_id=?`, missTxID).Scan(&missAtts); err != nil || missAtts.Valid {
		t.Fatalf("miss tx attachments = %+v err=%v", missAtts, err)
	}
	if n := countFilesUnder(t, root); n != 1 {
		t.Fatalf("file count after miss = %d want 1", n)
	}

	// sha 去重：新缓存条目同图 → 复用旧 attachment 行，不新增文件。
	imageID2 := env.write.imageCache.StoreImage(userID, "image/png", imgData)
	status, dedup, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions":   []any{map[string]any{"tx_type": "expense", "amount": 3.0, "happened_at": "2026-05-03T00:00:00Z"}},
		"auto_ai_tag":    false, "extra_tag_name": nil, "attach_image_id": imageID2, "locale": "zh",
	}, nil)
	requireOK(t, status, dedup, raw, "batch attach image dedup")
	if dedup["attachment_id"] != attachmentID {
		t.Fatalf("dedup attachment_id = %v want %s", dedup["attachment_id"], attachmentID)
	}
	var attCount int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id='l-img'`).Scan(&attCount); err != nil || attCount != 1 {
		t.Fatalf("attachment count after dedup = %d err=%v", attCount, err)
	}
	if n := countFilesUnder(t, root); n != 1 {
		t.Fatalf("file count after dedup = %d want 1", n)
	}

	// 批量失败回滚：已落盘的新截图文件与附件行、交易一起回滚。
	failData := []byte("will-rollback-image")
	failImageID := env.write.imageCache.StoreImage(userID, "image/png", failData)
	status, failBody, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{
			map[string]any{"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-04T00:00:00Z"},
			map[string]any{"tx_type": "bogus", "amount": 2.0, "happened_at": "2026-05-04T01:00:00Z"},
		},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": failImageID, "locale": "zh",
	}, nil)
	requireError(t, status, failBody, raw, http.StatusBadRequest, "BAD_REQUEST", "", "batch rollback")
	if failBody["error_code"] != "BATCH_TX_INVALID" || int(failBody["failed_index"].(float64)) != 1 {
		t.Fatalf("batch rollback envelope = %s", raw)
	}
	var failCount int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE ledger_id='l-img' AND sha256=?`, shaHex(failData)).Scan(&failCount); err != nil || failCount != 0 {
		t.Fatalf("rollback attachment rows = %d err=%v", failCount, err)
	}
	if n := countFilesUnder(t, root); n != 1 {
		t.Fatalf("rollback left file, count = %d want 1", n)
	}

	// 条目级 attachments：解析为权威元数据格式。
	status, up, raw := attMultipart(t, env.app, tok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "IMG1"}, "file", "receipt.png", "image/png", []byte("receipt-bytes"))
	requireOK(t, status, up, raw, "upload item attachment")
	itemFileID := up["file_id"].(string)
	status, resolved, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{map[string]any{
			"tx_type": "expense", "amount": 5.0, "happened_at": "2026-05-05T00:00:00Z",
			"attachments": []any{map[string]any{"cloudFileId": itemFileID}},
		}},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}, nil)
	requireOK(t, status, resolved, raw, "batch item attachments")
	resolvedTxID := resolved["created_sync_ids"].([]any)[0].(string)
	var itemAtts sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT attachments_json FROM read_tx_projection WHERE ledger_id='l-img' AND sync_id=?`, resolvedTxID).Scan(&itemAtts); err != nil {
		t.Fatal(err)
	}
	if !itemAtts.Valid || !strings.Contains(itemAtts.String, `"cloudFileId": "`+itemFileID+`"`) ||
		!strings.Contains(itemAtts.String, `"originalName": "receipt.png"`) ||
		!strings.Contains(itemAtts.String, `"fileName": "`+itemFileID+`_receipt.png"`) ||
		!strings.Contains(itemAtts.String, `"sortOrder": 0`) {
		t.Fatalf("item resolved attachments = %q", itemAtts.String)
	}
	// 条目 attachments 边界：外层非数组/元素非对象 → 422；对象缺 cloudFileId → 400 BATCH_TX_INVALID + failed_index。
	for _, badAttachments := range []any{"not-a-list", []any{"not-an-object"}} {
		status, badBody, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
			"base_change_id": 0,
			"transactions": []any{map[string]any{
				"tx_type": "expense", "amount": 6.0, "happened_at": "2026-05-06T00:00:00Z",
				"attachments": badAttachments,
			}},
			"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
		}, nil)
		requireError(t, status, badBody, raw, http.StatusUnprocessableEntity, "VALIDATION_ERROR", "Request validation failed", "batch attachments dto")
	}
	status, badBody, raw := env.send(tok, http.MethodPost, "/api/v1/write/ledgers/IMG1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{map[string]any{
			"tx_type": "expense", "amount": 6.0, "happened_at": "2026-05-06T00:00:00Z",
			"attachments": []any{map[string]any{"fileName": "no-cloud-file-id.png"}},
		}},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}, nil)
	requireError(t, status, badBody, raw, http.StatusBadRequest, "BAD_REQUEST", "", "batch attachments missing cloudFileId")
	if badBody["error_code"] != "BATCH_TX_INVALID" || int(badBody["failed_index"].(float64)) != 0 {
		t.Fatalf("batch attachments bad envelope = %s", raw)
	}
}

func intToString(n int) string {
	const digits = "0123456789"
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	return string(buf[i:])
}

func TestWriteAttachmentGCHTTPFlows(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gc-owner@example.com", "web")
	editorTok, _, editorID := env.register("gc-editor@example.com", "web")
	seedLedger(t, env, "l-gc", "GC1", ownerID, map[string]string{editorID: "editor"})

	// 1) 删除交易：共享账本下 editor 上传的附件由 owner 删除交易时也清理（按 ledger scope）。
	status, up, raw := attMultipart(t, env.app, editorTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "GC1"}, "file", "editor.png", "image/png", []byte("editor-upload"))
	requireOK(t, status, up, raw, "editor upload")
	editorFileID := up["file_id"].(string)
	var editorPath string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, editorFileID).Scan(&editorPath); err != nil {
		t.Fatal(err)
	}
	status, batch, raw := env.send(ownerTok, http.MethodPost, "/api/v1/write/ledgers/GC1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{map[string]any{
			"tx_type": "expense", "amount": 1.0, "happened_at": "2026-05-01T00:00:00Z",
			"attachments": []any{map[string]any{"cloudFileId": editorFileID}},
		}},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}, nil)
	requireOK(t, status, batch, raw, "owner batch using editor attachment")
	txID := batch["created_sync_ids"].([]any)[0].(string)
	status, body, raw := env.send(ownerTok, http.MethodDelete, "/api/v1/write/ledgers/GC1/transactions/"+txID, map[string]any{"base_change_id": 0}, nil)
	requireOK(t, status, body, raw, "delete tx with attachment")
	var cnt int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, editorFileID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("deleted tx attachment row count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(editorPath); !os.IsNotExist(err) {
		t.Fatalf("deleted tx attachment file still exists: %v", err)
	}

	// 2) 更新交易：保留缺 cloudFileId 的未完成条目 → 移除的附件进入 pending 保留 1 天；
	//    随后新值完整（空数组）→ 立即 GC。
	status, up2, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "GC1"}, "file", "pending.png", "image/png", []byte("pending-upload"))
	requireOK(t, status, up2, raw, "owner upload pending")
	pendingFileID := up2["file_id"].(string)
	var pendingPath string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, pendingFileID).Scan(&pendingPath); err != nil {
		t.Fatal(err)
	}
	status, batch2, raw := env.send(ownerTok, http.MethodPost, "/api/v1/write/ledgers/GC1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{map[string]any{
			"tx_type": "expense", "amount": 2.0, "happened_at": "2026-05-02T00:00:00Z",
			"attachments": []any{map[string]any{"cloudFileId": pendingFileID}},
		}},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}, nil)
	requireOK(t, status, batch2, raw, "batch pending tx")
	tx2 := batch2["created_sync_ids"].([]any)[0].(string)
	status, body, raw = env.send(ownerTok, http.MethodPatch, "/api/v1/write/ledgers/GC1/transactions/"+tx2,
		map[string]any{"base_change_id": 0, "attachments": []any{map[string]any{"fileName": "incomplete.png"}}}, nil)
	requireOK(t, status, body, raw, "patch tx incomplete attachments")
	var pendingJSON, gcAfter sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE ledger_id='l-gc' AND sync_id=?`, tx2).Scan(&pendingJSON, &gcAfter); err != nil {
		t.Fatal(err)
	}
	wantDeadline := store.FormatTime(env.now.Add(24 * time.Hour))
	if !pendingJSON.Valid || !strings.Contains(pendingJSON.String, `"`+pendingFileID+`"`) || !gcAfter.Valid || gcAfter.String != wantDeadline {
		t.Fatalf("pending hold columns = %q / %q want deadline %s", pendingJSON.String, gcAfter.String, wantDeadline)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, pendingFileID).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("held attachment removed early: count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(pendingPath); err != nil {
		t.Fatalf("held attachment file removed early: %v", err)
	}
	// 空数组（全部完整）→ 清 pending 并立即 GC。
	status, body, raw = env.send(ownerTok, http.MethodPatch, "/api/v1/write/ledgers/GC1/transactions/"+tx2,
		map[string]any{"base_change_id": 0, "attachments": []any{}}, nil)
	requireOK(t, status, body, raw, "patch tx clear attachments")
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, pendingFileID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("cleared attachment row count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(pendingPath); !os.IsNotExist(err) {
		t.Fatalf("cleared attachment file still exists: %v", err)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after FROM read_tx_projection WHERE ledger_id='l-gc' AND sync_id=?`, tx2).Scan(&pendingJSON, &gcAfter); err != nil {
		t.Fatal(err)
	}
	if pendingJSON.Valid || gcAfter.Valid {
		t.Fatalf("pending columns not cleared: %+v %+v", pendingJSON, gcAfter)
	}

	// 3) 分类图标：创建分类引用图标，删除分类后 GC 图标行与文件。
	status, iconUp, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/category-icons/upload", nil, "file", "food.png", "image/png", []byte("food-icon"))
	requireOK(t, status, iconUp, raw, "upload icon")
	iconID := iconUp["file_id"].(string)
	var iconPath string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, iconID).Scan(&iconPath); err != nil {
		t.Fatal(err)
	}
	status, cat, raw := env.send(ownerTok, http.MethodPost, "/api/v1/write/ledgers/GC1/categories",
		map[string]any{"base_change_id": 0, "name": "Food", "kind": "expense", "icon_cloud_file_id": iconID}, nil)
	requireOK(t, status, cat, raw, "create category with icon")
	catID, _ := cat["entity_id"].(string)
	if catID == "" {
		t.Fatalf("category entity_id missing: %s", raw)
	}
	// 更新分类换图标：旧图标被 GC。
	status, icon2, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/category-icons/upload", nil, "file", "food2.png", "image/png", []byte("food-icon-2"))
	requireOK(t, status, icon2, raw, "upload second icon")
	icon2ID := icon2["file_id"].(string)
	status, body, raw = env.send(ownerTok, http.MethodPatch, "/api/v1/write/ledgers/GC1/categories/"+catID,
		map[string]any{"base_change_id": 0, "icon_cloud_file_id": icon2ID}, nil)
	requireOK(t, status, body, raw, "update category icon")
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, iconID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("old category icon row count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(iconPath); !os.IsNotExist(err) {
		t.Fatalf("old category icon file still exists: %v", err)
	}
	var icon2Path string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, icon2ID).Scan(&icon2Path); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(ownerTok, http.MethodDelete, "/api/v1/write/ledgers/GC1/categories/"+catID,
		map[string]any{"base_change_id": 0}, nil)
	requireOK(t, status, body, raw, "delete category with icon")
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, icon2ID).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("deleted category icon row count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(icon2Path); !os.IsNotExist(err) {
		t.Fatalf("deleted category icon file still exists: %v", err)
	}

	// 4) 到期 pending GC 走真实 Expire：同一用户两条到期行同批释放，行与文件都清理。
	status, upA, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "GC1"}, "file", "gc-a.png", "image/png", []byte("gc-a-bytes"))
	requireOK(t, status, upA, raw, "upload pending A")
	status, upB, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "GC1"}, "file", "gc-b.png", "image/png", []byte("gc-b-bytes"))
	requireOK(t, status, upB, raw, "upload pending B")
	idA, idB := upA["file_id"].(string), upB["file_id"].(string)
	var pathA, pathB string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, idA).Scan(&pathA); err != nil {
		t.Fatal(err)
	}
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id=?`, idB).Scan(&pathB); err != nil {
		t.Fatal(err)
	}
	status, batch4, raw := env.send(ownerTok, http.MethodPost, "/api/v1/write/ledgers/GC1/transactions/batch", map[string]any{
		"base_change_id": 0,
		"transactions": []any{
			map[string]any{
				"tx_type": "expense", "amount": 11.0, "happened_at": "2026-05-06T00:00:00Z",
				"attachments": []any{map[string]any{"cloudFileId": idA}},
			},
			map[string]any{
				"tx_type": "expense", "amount": 12.0, "happened_at": "2026-05-06T01:00:00Z",
				"attachments": []any{map[string]any{"cloudFileId": idB}},
			},
		},
		"auto_ai_tag": false, "extra_tag_name": nil, "attach_image_id": nil, "locale": "zh",
	}, nil)
	requireOK(t, status, batch4, raw, "batch two pending tx")
	created := batch4["created_sync_ids"].([]any)
	if len(created) != 2 {
		t.Fatalf("created_sync_ids = %v", created)
	}
	txA, txB := created[0].(string), created[1].(string)
	for _, txID := range []string{txA, txB} {
		status, body, raw = env.send(ownerTok, http.MethodPatch, "/api/v1/write/ledgers/GC1/transactions/"+txID,
			map[string]any{"base_change_id": 0, "attachments": []any{map[string]any{"fileName": "incomplete.png"}}}, nil)
		requireOK(t, status, body, raw, "patch tx incomplete "+txID)
	}
	n, err := attach.ExpirePendingAttachmentGC(context.Background(), env.store, env.now.Add(25*time.Hour), 128, nil)
	if err != nil || n != 2 {
		t.Fatalf("expire pending gc = %d err=%v, want 2", n, err)
	}
	for _, item := range []struct{ id, path string }{{idA, pathA}, {idB, pathB}} {
		if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files WHERE id=?`, item.id).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("expired attachment %s row count=%d err=%v", item.id, cnt, err)
		}
		if _, err := os.Stat(item.path); !os.IsNotExist(err) {
			t.Fatalf("expired attachment %s file still exists: %v", item.id, err)
		}
	}
	for _, txID := range []string{txA, txB} {
		var pendingCol, afterCol sql.NullString
		if err := env.store.DB().QueryRowContext(context.Background(), `SELECT pending_attachment_gc_json, attachment_gc_after
			FROM read_tx_projection WHERE ledger_id='l-gc' AND sync_id=?`, txID).Scan(&pendingCol, &afterCol); err != nil {
			t.Fatal(err)
		}
		if pendingCol.Valid || afterCol.Valid {
			t.Fatalf("expired tx %s pending/deadline not cleared: %+v %+v", txID, pendingCol, afterCol)
		}
	}
}
