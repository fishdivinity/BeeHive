package routers

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fishdivinity/beehive/internal/store"
)

func galleryNullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func insertGalleryTx(
	t *testing.T, env *writeTestEnv, ledgerID, userID, syncID, txType string,
	amount float64, happenedAt time.Time, note, categoryID, categoryName, accountName, currency string,
	nativeAmount *float64, attachmentsJSON string,
) {
	t.Helper()
	var nativeArg any
	if nativeAmount != nil {
		nativeArg = *nativeAmount
	}
	var attachmentsArg any
	if attachmentsJSON != "" {
		attachmentsArg = attachmentsJSON
	}
	_, err := env.store.DB().ExecContext(context.Background(), `
		INSERT INTO read_tx_projection
			(ledger_id, sync_id, user_id, tx_type, amount, happened_at, note,
			 category_sync_id, category_name, account_name, currency_code, native_amount,
			 attachments_json, tx_index, exclude_from_stats, exclude_from_budget, source_change_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0)`,
		ledgerID, syncID, userID, txType, amount, store.FormatTime(happenedAt),
		galleryNullableString(note), galleryNullableString(categoryID),
		galleryNullableString(categoryName), galleryNullableString(accountName),
		galleryNullableString(currency), nativeArg, attachmentsArg)
	if err != nil {
		t.Fatalf("insert gallery tx %s: %v", syncID, err)
	}
}

func insertGalleryCategory(
	t *testing.T, env *writeTestEnv, userID, syncID, name, kind string, level int,
	parentSyncID, parentName string,
) {
	t.Helper()
	var parentArg, parentNameArg any
	if parentSyncID != "" {
		parentArg = parentSyncID
	}
	if parentName != "" {
		parentNameArg = parentName
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `
		INSERT INTO user_category_projection
			(user_id, sync_id, name, kind, level, parent_sync_id, parent_name, source_change_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
		userID, syncID, name, kind, level, parentArg, parentNameArg); err != nil {
		t.Fatalf("insert gallery category %s: %v", syncID, err)
	}
}

func uploadGalleryFile(t *testing.T, env *writeTestEnv, token, ledgerExternal, fileName, contentType string, data []byte) string {
	t.Helper()
	status, body, raw := attMultipart(t, env.app, token, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": ledgerExternal}, "file", fileName, contentType, data)
	requireOK(t, status, body, raw, "upload gallery attachment "+fileName)
	id, _ := body["file_id"].(string)
	if id == "" {
		t.Fatalf("upload %s missing file_id: %s", fileName, raw)
	}
	return id
}

func galleryGet(t *testing.T, env *writeTestEnv, token, query string) (int, map[string]any, []byte) {
	t.Helper()
	return env.send(token, http.MethodGet, "/api/v1/read/workspace/attachments?"+query, nil, nil)
}

func galleryItems(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("gallery items missing/not array: %#v", body)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("gallery item not object: %#v", item)
		}
		out = append(out, m)
	}
	return out
}

func TestAttachmentsGalleryHTTPDedupPaginationAndFields(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gallery-fields@example.com", "web")
	seedLedger(t, env, "lg-gallery-fields", "GAL1", ownerID, nil)
	fileA := uploadGalleryFile(t, env, ownerTok, "GAL1", "a.jpg", "image/jpeg", []byte("gallery-file-a"))
	fileB := uploadGalleryFile(t, env, ownerTok, "GAL1", "b.jpg", "image/jpeg", []byte("gallery-file-b"))

	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 1, 3, 10, 0, 0, 0, time.UTC)
	native7 := 7.0
	insertGalleryTx(t, env, "lg-gallery-fields", ownerID, "tx-both", "expense", 12.5, t1,
		"shared receipt", "cat-food", "餐饮", "钱包", "USD", &native7,
		`[{"fileName":"a.jpg","originalName":"A receipt","cloudFileId":"`+fileA+`"},`+
			`{"fileName":"b.jpg","originalName":"B receipt","cloudFileId":"`+fileB+`"}]`)
	insertGalleryTx(t, env, "lg-gallery-fields", ownerID, "tx-a", "expense", 20, t2,
		"second a", "cat-food", "餐饮", "钱包", "CNY", nil,
		`[{"fileName":"a.jpg","originalName":"A receipt","cloudFileId":"`+fileA+`"}]`)
	insertGalleryTx(t, env, "lg-gallery-fields", ownerID, "tx-b", "income", 30, t3,
		"latest b", "cat-other", "其他", "卡", "CNY", nil,
		`[{"fileName":"b.jpg","originalName":"B receipt","cloudFileId":"`+fileB+`"}]`)

	status, body, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL1&limit=2")
	if status != http.StatusOK {
		t.Fatalf("gallery = %d %s", status, raw)
	}
	if body["total"].(float64) != 2 || body["transaction_total"].(float64) != 3 ||
		body["limit"].(float64) != 2 || body["offset"].(float64) != 0 {
		t.Fatalf("gallery counts = %s", raw)
	}
	items := galleryItems(t, body)
	if len(items) != 2 || items[0]["key"] != fileB || items[1]["key"] != fileA {
		t.Fatalf("gallery order/items = %s", raw)
	}
	if items[0]["happened_at"] != "2026-01-03T10:00:00+00:00" ||
		items[1]["happened_at"] != "2026-01-02T10:00:00+00:00" {
		t.Fatalf("gallery group times = %s", raw)
	}
	if items[0]["status"] != "ready" || items[0]["mime_type"] != "image/jpeg" {
		t.Fatalf("b status/mime = %v %v", items[0]["status"], items[0]["mime_type"])
	}
	transactionsA := items[1]["transactions"].([]any)
	if len(transactionsA) != 2 {
		t.Fatalf("file A transactions = %#v", transactionsA)
	}
	firstA := transactionsA[0].(map[string]any)
	secondA := transactionsA[1].(map[string]any)
	if firstA["id"] != "tx-a" || secondA["id"] != "tx-both" || secondA["note"] != "shared receipt" ||
		secondA["ledger_id"] != "GAL1" || secondA["category_name"] != "餐饮" ||
		secondA["category_id"] != "cat-food" || secondA["amount"].(float64) != 12.5 ||
		secondA["tx_type"] != "expense" || secondA["currency_code"] != "USD" ||
		secondA["native_amount"].(float64) != 7 ||
		secondA["happened_at"] != "2026-01-01T10:00:00+00:00" {
		t.Fatalf("shared tx fields = %#v", secondA)
	}
	attachmentA := items[1]["attachment"].(map[string]any)
	if attachmentA["fileName"] != "a.jpg" || attachmentA["originalName"] != "A receipt" ||
		attachmentA["cloudFileId"] != fileA {
		t.Fatalf("attachment payload = %#v", attachmentA)
	}
	// 第二笔交易的附件引用仍保留在原文中，但卡片取该文件最新交易的首条引用。
	transactionsB := items[0]["transactions"].([]any)
	if len(transactionsB) != 2 || transactionsB[0].(map[string]any)["id"] != "tx-b" {
		t.Fatalf("file B transactions = %#v", transactionsB)
	}

	status, page1, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL1&limit=1&offset=0")
	if status != http.StatusOK || page1["total"].(float64) != 2 || len(galleryItems(t, page1)) != 1 {
		t.Fatalf("page1 = %d %s", status, raw)
	}
	status, page2, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL1&limit=1&offset=1")
	if status != http.StatusOK || page2["total"].(float64) != 2 || len(galleryItems(t, page2)) != 1 {
		t.Fatalf("page2 = %d %s", status, raw)
	}
	if galleryItems(t, page1)[0]["key"] == galleryItems(t, page2)[0]["key"] {
		t.Fatalf("pagination repeated key")
	}
	status, emptyPage, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL1&limit=1&offset=5")
	if status != http.StatusOK || len(galleryItems(t, emptyPage)) != 0 || emptyPage["total"].(float64) != 2 {
		t.Fatalf("out of range page = %d %s", status, raw)
	}
}

func TestAttachmentsGalleryHTTPFiltersSameTransactionAndLiteralSearch(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gallery-filters@example.com", "web")
	seedLedger(t, env, "lg-gallery-filters", "GAL2", ownerID, nil)
	fileID := uploadGalleryFile(t, env, ownerTok, "GAL2", "receipt.jpg", "image/jpeg", []byte("gallery-filter-file"))

	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	insertGalleryTx(t, env, "lg-gallery-filters", ownerID, "tx-food", "expense", 12.5, t1,
		"coffee", "cat-food", "餐饮", "Wallet", "CNY", nil,
		`[{"fileName":"Food.jpg","originalName":"Food Receipt 100%_raw.jpg","cloudFileId":"`+fileID+`"}]`)
	insertGalleryTx(t, env, "lg-gallery-filters", ownerID, "tx-travel", "expense", 40, t2,
		"train", "cat-travel", "旅行", "Card", "CNY", nil,
		`[{"fileName":"Train.jpg","originalName":"Train Ticket.jpg","cloudFileId":"`+fileID+`"}]`)

	// 默认：同一附件由两笔交易引用，只出现一张卡片，包含全部两笔关联交易。
	status, body, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL2")
	if status != http.StatusOK || body["total"].(float64) != 1 || body["transaction_total"].(float64) != 2 {
		t.Fatalf("default gallery = %d %s", status, raw)
	}
	item := galleryItems(t, body)[0]
	if item["happened_at"] != "2026-02-01T00:00:00+00:00" || len(item["transactions"].([]any)) != 2 {
		t.Fatalf("default item = %#v", item)
	}
	// 日期与分类必须由同一笔交易满足。
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL2&date_from=2026-02-01T00:00:00Z&category_sync_id=cat-food")
	if status != http.StatusOK || body["total"].(float64) != 0 || body["transaction_total"].(float64) != 0 ||
		len(galleryItems(t, body)) != 0 {
		t.Fatalf("mismatched filters = %d %s", status, raw)
	}
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL2&date_from=2026-02-01T00:00:00Z&category_sync_id=cat-travel")
	if status != http.StatusOK || body["total"].(float64) != 1 || body["transaction_total"].(float64) != 1 {
		t.Fatalf("matching filters counts = %d %s", status, raw)
	}
	item = galleryItems(t, body)[0]
	if item["happened_at"] != "2026-02-01T00:00:00+00:00" || len(item["transactions"].([]any)) != 2 {
		t.Fatalf("matching filter still returns all transactions = %#v", item)
	}
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL2&date_to=2026-01-01T00:00:00Z")
	if status != http.StatusOK || body["total"].(float64) != 0 {
		t.Fatalf("exclusive date_to = %d %s", status, raw)
	}
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL2&date_to=2026-01-01T00:00:01Z")
	if status != http.StatusOK || body["total"].(float64) != 1 || body["transaction_total"].(float64) != 1 {
		t.Fatalf("date_to includes tx1 = %d %s", status, raw)
	}
	if got := galleryItems(t, body)[0]["happened_at"]; got != "2026-01-01T00:00:00+00:00" {
		t.Fatalf("filtered happened_at = %v", got)
	}
	for _, tc := range []struct {
		query    string
		happened string
		txTotal  float64
	}{
		{"q=FOOD+receipt", "2026-01-01T00:00:00+00:00", 1},
		{"q=wallet", "2026-01-01T00:00:00+00:00", 1},
		{"q=12.5", "2026-01-01T00:00:00+00:00", 1},
		{"q=Train.jpg", "2026-02-01T00:00:00+00:00", 1},
		{"q=TRAIN+ticket", "2026-02-01T00:00:00+00:00", 1},
		{"q=%20%20%20", "2026-02-01T00:00:00+00:00", 2},
	} {
		status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL2&"+tc.query)
		if status != http.StatusOK || body["total"].(float64) != 1 ||
			body["transaction_total"].(float64) != tc.txTotal {
			t.Fatalf("filter %s = %d %s", tc.query, status, raw)
		}
		if got := galleryItems(t, body)[0]["happened_at"]; got != tc.happened {
			t.Fatalf("filter %s happened=%v want %s", tc.query, got, tc.happened)
		}
	}
}

func TestAttachmentsGalleryHTTPPendingMissingCorruptAndLiteralPercent(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gallery-pending@example.com", "web")
	seedLedger(t, env, "lg-gallery-pending", "GAL3", ownerID, nil)
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	insertGalleryTx(t, env, "lg-gallery-pending", ownerID, "tx-mixed", "expense", 10, day,
		"", "", "", "", "", nil,
		`[{"fileName":"100%_receipt.jpg"},{"fileName":"lost.jpg","cloudFileId":"not-found"},"invalid",42]`)
	insertGalleryTx(t, env, "lg-gallery-pending", ownerID, "tx-broken", "expense", 11, day.Add(time.Hour),
		"", "", "", "", "", nil, `broken JSON`)
	insertGalleryTx(t, env, "lg-gallery-pending", ownerID, "tx-indexed", "expense", 12, day.Add(2*time.Hour),
		"", "", "", "", "", nil, `["invalid",42,{"fileName":"indexed.jpg"}]`)

	status, body, raw := galleryGet(t, env, ownerTok, "ledger_id=GAL3")
	if status != http.StatusOK || body["total"].(float64) != 3 || body["transaction_total"].(float64) != 2 {
		t.Fatalf("mixed gallery = %d %s", status, raw)
	}
	statuses := map[string]string{}
	keys := map[string]bool{}
	for _, item := range galleryItems(t, body) {
		key := item["key"].(string)
		keys[key] = true
		statuses[item["status"].(string)] = key
	}
	if !keys["local:tx-mixed:0"] || !keys["not-found"] || !keys["local:tx-indexed:2"] ||
		statuses["pending"] != "local:tx-mixed:0" || statuses["missing"] != "not-found" {
		t.Fatalf("mixed keys/status = %#v keys=%v statuses=%v", body, keys, statuses)
	}
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL3&q=%25_")
	if status != http.StatusOK || body["total"].(float64) != 1 {
		t.Fatalf("literal percent underscore = %d %s", status, raw)
	}
	if got := galleryItems(t, body)[0]["key"]; got != "local:tx-mixed:0" {
		t.Fatalf("literal q key = %v", got)
	}
	// 损坏 JSON 不影响其它交易，也不会进入总交易数。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE read_tx_projection SET attachments_json = NULL WHERE ledger_id = 'lg-gallery-pending' AND sync_id = 'tx-broken'`); err != nil {
		t.Fatal(err)
	}
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL3")
	if status != http.StatusOK || body["total"].(float64) != 3 {
		t.Fatalf("after null broken = %d %s", status, raw)
	}
}

func TestAttachmentsGalleryHTTPCategoryHierarchyScopeAndValidation(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gallery-hierarchy@example.com", "web")
	viewerTok, _, viewerID := env.register("gallery-viewer@example.com", "web")
	otherTok, _, otherID := env.register("gallery-other@example.com", "web")
	seedLedger(t, env, "lg-gallery-hier", "GAL4", ownerID, map[string]string{viewerID: "viewer"})
	seedLedger(t, env, "lg-gallery-empty", "EMPTY", ownerID, nil)

	insertGalleryCategory(t, env, ownerID, "cat-food", "餐饮", "expense", 1, "", "")
	insertGalleryCategory(t, env, ownerID, "cat-delivery", "外卖", "expense", 2, "cat-food", "")
	insertGalleryCategory(t, env, ownerID, "cat-errand", "跑腿", "expense", 2, "", "餐饮")
	insertGalleryCategory(t, env, ownerID, "cat-transit", "交通", "expense", 1, "", "")
	day := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		syncID, categoryID, categoryName, txType, file string
	}{
		{"tx-parent", "cat-food", "餐饮", "expense", "parent.jpg"},
		{"tx-child", "cat-delivery", "外卖", "expense", "child.jpg"},
		{"tx-errand", "cat-errand", "跑腿", "expense", "errand.jpg"},
		{"tx-other", "cat-transit", "交通", "expense", "transit.jpg"},
		{"tx-legacy", "", "餐饮", "expense", "legacy.jpg"},
		{"tx-legacy-income", "", "餐饮", "income", "legacy-income.jpg"},
	}
	for i, tc := range cases {
		insertGalleryTx(t, env, "lg-gallery-hier", ownerID, tc.syncID, tc.txType, float64(10+i),
			day.Add(time.Duration(i)*time.Hour), "", tc.categoryID, tc.categoryName, "", "", nil,
			`[{"fileName":"`+tc.file+`"}]`)
	}
	namesFor := func(query string) map[string]bool {
		t.Helper()
		status, body, raw := galleryGet(t, env, ownerTok, query)
		if status != http.StatusOK {
			t.Fatalf("gallery %s = %d %s", query, status, raw)
		}
		out := map[string]bool{}
		for _, item := range galleryItems(t, body) {
			out[item["attachment"].(map[string]any)["fileName"].(string)] = true
		}
		return out
	}
	wantNames := func(actual map[string]bool, want ...string) {
		t.Helper()
		if len(actual) != len(want) {
			t.Fatalf("names = %v want %v", actual, want)
		}
		for _, name := range want {
			if !actual[name] {
				t.Fatalf("names = %v missing %s", actual, name)
			}
		}
	}
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=cat-food"),
		"parent.jpg", "child.jpg", "errand.jpg", "legacy.jpg")
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=cat-food&direct_only=true"),
		"parent.jpg", "legacy.jpg")
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=cat-food&include_children=false"),
		"parent.jpg", "legacy.jpg")
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=cat-delivery"), "child.jpg")
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=cat-errand"), "errand.jpg")
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=missing-category"))
	wantNames(namesFor("ledger_id=GAL4&category_sync_id=%20%20"))

	// 空账本返回 []，不是 null。
	status, _, raw := galleryGet(t, env, ownerTok, "ledger_id=EMPTY")
	if status != http.StatusOK || !strings.Contains(string(raw), `"items":[]`) {
		t.Fatalf("empty gallery = %d %s", status, raw)
	}
	// 权限：未认证 401；非成员/其他账本/管理员无旁路 404；共享 viewer 可读。
	status, _, _ = galleryGet(t, env, "", "ledger_id=GAL4")
	if status != http.StatusUnauthorized {
		t.Fatalf("unauth gallery = %d", status)
	}
	status, body, raw := galleryGet(t, env, otherTok, "ledger_id=GAL4")
	if status != http.StatusNotFound || body["detail"] != "Ledger not found" ||
		body["error"].(map[string]any)["code"] != "LEDGER_NOT_FOUND" {
		t.Fatalf("other gallery = %d %s", status, raw)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin = 1 WHERE id = ?`, otherID); err != nil {
		t.Fatal(err)
	}
	status, _, raw = galleryGet(t, env, otherTok, "ledger_id=GAL4")
	if status != http.StatusNotFound {
		t.Fatalf("admin other gallery = %d %s", status, raw)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin = 0 WHERE id = ?`, otherID); err != nil {
		t.Fatal(err)
	}
	status, _, raw = galleryGet(t, env, viewerTok, "ledger_id=GAL4")
	if status != http.StatusOK {
		t.Fatalf("viewer gallery = %d %s", status, raw)
	}
	status, _, raw = galleryGet(t, env, ownerTok, "ledger_id=MISSING")
	if status != http.StatusNotFound || !strings.Contains(string(raw), "Ledger not found") {
		t.Fatalf("missing ledger gallery = %d %s", status, raw)
	}

	// 查询参数校验。
	for _, tc := range []struct {
		name  string
		query string
	}{
		{"missing ledger", "limit=1"},
		{"empty ledger", "ledger_id="},
		{"limit zero", "ledger_id=GAL4&limit=0"},
		{"limit high", "ledger_id=GAL4&limit=101"},
		{"limit text", "ledger_id=GAL4&limit=abc"},
		{"offset negative", "ledger_id=GAL4&offset=-1"},
		{"q too long", "ledger_id=GAL4&q=" + strings.Repeat("x", 201)},
		{"bad bool", "ledger_id=GAL4&include_children=maybe"},
		{"bad direct bool", "ledger_id=GAL4&direct_only=2"},
		{"bad date", "ledger_id=GAL4&date_from=not-a-date"},
	} {
		status, body, raw := galleryGet(t, env, ownerTok, tc.query)
		if status != http.StatusUnprocessableEntity ||
			body["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
			t.Fatalf("validation %s = %d %s", tc.name, status, raw)
		}
	}
	// 200 个 Unicode 字符（按码点非字节）可接受。
	status, body, raw = galleryGet(t, env, ownerTok, "ledger_id=GAL4&q="+strings.Repeat("税", 200))
	if status != http.StatusOK || body["total"].(float64) != 0 {
		t.Fatalf("200-char q = %d %s", status, raw)
	}
}

func makeThumbnailTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 0xF3, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func jpegWithExifOrientation(t *testing.T, width, height int, orientation uint16) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: 0x30, G: 0x80, B: 0xE0, A: 255})
		}
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	// 最小 TIFF：II、42、IFD0 偏移 8，1 个 entry（Orientation，SHORT，1，value）。
	tiff := make([]byte, 8+2+12+4)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:4], 42)
	binary.LittleEndian.PutUint32(tiff[4:8], 8)
	binary.LittleEndian.PutUint16(tiff[8:10], 1)
	binary.LittleEndian.PutUint16(tiff[10:12], 0x0112)
	binary.LittleEndian.PutUint16(tiff[12:14], 3)
	binary.LittleEndian.PutUint32(tiff[14:18], 1)
	binary.LittleEndian.PutUint16(tiff[18:20], orientation)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := make([]byte, 4+len(payload))
	segment[0], segment[1] = 0xFF, 0xE1
	binary.BigEndian.PutUint16(segment[2:4], uint16(2+len(payload)))
	copy(segment[4:], payload)
	encoded := jpg.Bytes()
	out := make([]byte, 0, len(encoded)+len(segment))
	out = append(out, 0xFF, 0xD8)
	out = append(out, segment...)
	out = append(out, encoded[2:]...)
	return out
}

func TestAttachmentsThumbnailHTTPAndCache(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("gallery-thumb@example.com", "web")
	strangerTok, _, _ := env.register("gallery-thumb-stranger@example.com", "web")
	seedLedger(t, env, "lg-gallery-thumb", "GALT", ownerID, nil)
	original := makeThumbnailTestPNG(t, 1200, 800)
	fileID := uploadGalleryFile(t, env, ownerTok, "GALT", "receipt.png", "image/png", original)
	path := "/api/v1/attachments/" + fileID + "/thumbnail"

	status, header, first := attDoRaw(t, env.app, http.MethodGet, path, ownerTok)
	if status != http.StatusOK || header.Get("Content-Type") != "image/jpeg" ||
		header.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("thumbnail = %d headers=%v", status, header)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(first))
	if err != nil || format != "jpeg" || cfg.Width != 640 || cfg.Height != 427 {
		t.Fatalf("thumbnail config = %dx%d %s err=%v", cfg.Width, cfg.Height, format, err)
	}
	status, _, second := attDoRaw(t, env.app, http.MethodGet, path, ownerTok)
	if status != http.StatusOK || !bytes.Equal(first, second) {
		t.Fatalf("second thumbnail differs: status=%d equal=%v", status, bytes.Equal(first, second))
	}
	entries, err := os.ReadDir(filepath.Join(env.cfg.AttachmentStorageDir, ".thumbnails"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("thumbnail cache entries = %d err=%v", len(entries), err)
	}
	status, _, rawOriginal := attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+fileID, ownerTok)
	if status != http.StatusOK || !bytes.Equal(rawOriginal, original) {
		t.Fatalf("original changed: status=%d", status)
	}

	status, _, _ = attDoRaw(t, env.app, http.MethodGet, path, "")
	if status != http.StatusUnauthorized {
		t.Fatalf("thumbnail unauth = %d", status)
	}
	status, body, raw := env.send(strangerTok, http.MethodGet, path, nil, nil)
	if status != http.StatusForbidden || body["detail"] != "Attachment access forbidden" {
		t.Fatalf("thumbnail stranger = %d %s", status, raw)
	}
	status, body, raw = env.send(ownerTok, http.MethodGet, "/api/v1/attachments/no-such-file/thumbnail", nil, nil)
	if status != http.StatusNotFound || body["detail"] != "Attachment not found" {
		t.Fatalf("thumbnail missing row = %d %s", status, raw)
	}
	// 即使缓存已生成，原件缺失时仍返回 404，不允许用缓存伪装原件可用。
	var storagePath string
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id = ?`, fileID).Scan(&storagePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(storagePath); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(ownerTok, http.MethodGet, path, nil, nil)
	if status != http.StatusNotFound || body["detail"] != "Attachment file missing" {
		t.Fatalf("thumbnail missing original = %d %s", status, raw)
	}

	// 无法解码的附件 415；原件缺失前仍是 415。
	badID := uploadGalleryFile(t, env, ownerTok, "GALT", "bad.bin", "application/octet-stream", []byte("not a decodable image"))
	status, body, raw = env.send(ownerTok, http.MethodGet, "/api/v1/attachments/"+badID+"/thumbnail", nil, nil)
	if status != http.StatusUnsupportedMediaType || body["detail"] != "Attachment format cannot be previewed" {
		t.Fatalf("unsupported thumbnail = %d %s", status, raw)
	}

	// EXIF orientation=6：原图 1200x800 应旋转成 800x1200 后再缩成 427x640。
	rotatedID := uploadGalleryFile(t, env, ownerTok, "GALT", "rotated.jpg", "image/jpeg", jpegWithExifOrientation(t, 1200, 800, 6))
	status, _, rotated := attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+rotatedID+"/thumbnail", ownerTok)
	if status != http.StatusOK {
		t.Fatalf("rotated thumbnail status = %d", status)
	}
	rotatedCfg, _, err := image.DecodeConfig(bytes.NewReader(rotated))
	if err != nil || rotatedCfg.Width != 427 || rotatedCfg.Height != 640 {
		t.Fatalf("rotated thumbnail config = %dx%d err=%v", rotatedCfg.Width, rotatedCfg.Height, err)
	}
	// 原件删除后缩略图端点也返回 404（rotated 已生成缓存）。
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path FROM attachment_files WHERE id = ?`, rotatedID).Scan(&storagePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(storagePath); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(ownerTok, http.MethodGet, "/api/v1/attachments/"+rotatedID+"/thumbnail", nil, nil)
	if status != http.StatusNotFound || body["detail"] != "Attachment file missing" {
		t.Fatalf("rotated missing original = %d %s", status, raw)
	}
	// 缩略图缓存不应被管理端孤儿文件扫描误报为磁盘孤儿。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin = 1 WHERE id = ?`, ownerID); err != nil {
		t.Fatal(err)
	}
	status, scan, raw := env.send(ownerTok, http.MethodGet, "/api/v1/admin/data-cleanup/scan", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("cleanup scan = %d %s", status, raw)
	}
	for _, item := range scan["file_orphans"].([]any) {
		record := item.(map[string]any)
		if path, _ := record["file_path"].(string); strings.Contains(path, string(filepath.Separator)+".thumbnails"+string(filepath.Separator)) {
			t.Fatalf("thumbnail cache leaked into cleanup scan: %v", record)
		}
	}
}
