package routers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/store"
)

func seedLedger(t *testing.T, env *writeTestEnv, internalID, externalID, ownerID string, members map[string]string) {
	t.Helper()
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES (?,?,?,?, 'CNY', 1, ?)`, internalID, ownerID, externalID, externalID, store.FormatTime(env.now)); err != nil {
		t.Fatalf("seed ledger: %v", err)
	}
	// 保证 owner 行存在。
	if _, err := env.store.DB().ExecContext(context.Background(), `INSERT OR IGNORE INTO ledger_members(ledger_id,user_id,role,joined_at)
		VALUES (?,?, 'owner', ?)`, internalID, ownerID, store.FormatTime(env.now)); err != nil {
		t.Fatalf("seed owner member: %v", err)
	}
	for uid, role := range members {
		if _, err := env.store.DB().ExecContext(context.Background(), `INSERT INTO ledger_members(ledger_id,user_id,role,joined_at)
			VALUES (?,?,?,?)`, internalID, uid, role, store.FormatTime(env.now)); err != nil {
			t.Fatalf("seed member: %v", err)
		}
	}
}

func attMultipart(t *testing.T, app *fiber.App, token, path string, fields map[string]string, fileField, fileName, contentType string, data []byte) (int, map[string]any, []byte) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatalf("write field: %v", err)
		}
	}
	if fileField != "" {
		h := make(map[string][]string)
		disp := mime.FormatMediaType("form-data", map[string]string{"name": fileField, "filename": fileName})
		h["Content-Disposition"] = []string{disp}
		if contentType != "" {
			h["Content-Type"] = []string{contentType}
		}
		part, err := w.CreatePart(h)
		if err != nil {
			t.Fatalf("create part: %v", err)
		}
		if _, err := part.Write(data); err != nil {
			t.Fatalf("write file part: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	_ = json.Unmarshal(raw, &parsed)
	return resp.StatusCode, parsed, raw
}

func attDoRaw(t *testing.T, app *fiber.App, method, path, token string) (int, http.Header, []byte) {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func shaHex(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func TestAttachmentsHTTPFlow(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	ownerTok, _, ownerID := env.register("att-owner@example.com", "web")
	editorTok, _, editorID := env.register("att-editor@example.com", "web")
	viewerTok, _, viewerID := env.register("att-viewer@example.com", "web")
	otherTok, _, otherID := env.register("att-other@example.com", "web")
	seedLedger(t, env, "l-att", "ATT1", ownerID, map[string]string{editorID: "editor", viewerID: "viewer"})
	root := env.cfg.AttachmentStorageDir

	// 缺字段 / 格式校验。
	status, body, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{}, "file", "a.png", "image/png", []byte("x"))
	if status != http.StatusUnprocessableEntity || body["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
		t.Fatalf("missing ledger_id = %d %s", status, raw)
	}
	status, _, raw = attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "", "", "", nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("missing file = %d %s", status, raw)
	}

	// 账本解析先于空文件校验。
	status, body, raw = attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "nope"}, "file", "a.png", "image/png", nil)
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "missing ledger before empty")
	status, body, raw = attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "file", "a.png", "image/png", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "ATTACHMENT_FILE_EMPTY", "Attachment file is empty", "empty upload")
	// 非成员上传 404。
	status, body, raw = attMultipart(t, env.app, otherTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "file", "a.png", "image/png", []byte("zz"))
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "non-member upload")
	// 共享账本 viewer 只读：附件上传拒绝（与不存在返回同样的 404）且无行/文件副作用。
	status, body, raw = attMultipart(t, env.app, viewerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "file", "viewer.png", "image/png", []byte("viewer-denied"))
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "viewer upload")
	var viewerRows, viewerFiles int
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT COUNT(*) FROM attachment_files`).Scan(&viewerRows); err != nil || viewerRows != 0 {
		t.Fatalf("attachment rows after viewer upload = %d err=%v want 0", viewerRows, err)
	}
	if err := filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			viewerFiles++
		}
		return err
	}); err != nil {
		t.Fatalf("walk attachment root: %v", err)
	}
	if viewerFiles != 0 {
		t.Fatalf("attachment files after viewer upload = %d want 0", viewerFiles)
	}

	// 正常上传（editor 上传，路径用 ownerID）。
	data := []byte("hello-attachment")
	status, body, raw = attMultipart(t, env.app, editorTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "file", `..\..\evil name.png`, "image/png", data)
	requireOK(t, status, body, raw, "upload attachment")
	exactKeys(t, body, "file_id", "ledger_id", "sha256", "size", "mime_type", "file_name", "created_at")
	fileID := body["file_id"].(string)
	sha := shaHex(data)
	if body["ledger_id"] != "ATT1" || body["sha256"] != sha || int(body["size"].(float64)) != len(data) ||
		body["mime_type"] != "image/png" || body["file_name"] != "evil name.png" ||
		!strings.HasSuffix(body["created_at"].(string), "+00:00") {
		t.Fatalf("upload body = %s", raw)
	}
	var storagePath, rowUser string
	var ledgerInternal sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path, user_id, ledger_id FROM attachment_files WHERE id=?`, fileID).Scan(&storagePath, &rowUser, &ledgerInternal); err != nil {
		t.Fatalf("query attachment: %v", err)
	}
	wantDir := filepath.Join(root, ownerID, "ATT1", sha[:2])
	if rowUser != editorID || filepath.Dir(storagePath) != wantDir || !strings.HasPrefix(storagePath, root) {
		t.Fatalf("stored row user=%s path=%s want dir=%s", rowUser, storagePath, wantDir)
	}
	if got, err := os.ReadFile(storagePath); err != nil || string(got) != string(data) {
		t.Fatalf("stored content = %q err=%v", got, err)
	}

	// 去重：同 (ledger_id, sha) 返回旧行。
	status, dup, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "ATT1"}, "file", "copy.png", "image/png", data)
	requireOK(t, status, dup, raw, "dedup upload")
	if dup["file_id"] != fileID || dup["file_name"] != "evil name.png" {
		t.Fatalf("dedup body = %s", raw)
	}

	// 超限 413。
	envBig := newWriteTestEnv(t, func(cfg *config.Config) { cfg.AttachmentMaxUploadBytes = 16 })
	bigTok, _, bigOwner := envBig.register("att-big@example.com", "web")
	seedLedger(t, envBig, "l-big", "BIG", bigOwner, nil)
	status, body, raw = attMultipart(t, envBig.app, bigTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "BIG"}, "file", "big.bin", "application/octet-stream", make([]byte, 17))
	requireError(t, status, body, raw, http.StatusRequestEntityTooLarge, "ATTACHMENT_UPLOAD_TOO_LARGE", "Attachment upload too large", "too large upload")
	// 空文件仍先于超限（空不超限）。
	status, body, raw = attMultipart(t, envBig.app, bigTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "BIG"}, "file", "empty.bin", "application/octet-stream", nil)
	requireError(t, status, body, raw, http.StatusBadRequest, "ATTACHMENT_FILE_EMPTY", "Attachment file is empty", "empty before size")

	// batch-exists 端点。
	status, body, raw = env.send(editorTok, http.MethodPost, "/api/v1/attachments/batch-exists",
		map[string]any{"ledger_id": "ATT1", "sha256_list": []any{"  " + strings.ToUpper(sha) + " ", "", "missing", sha}}, nil)
	requireOK(t, status, body, raw, "batch-exists")
	items := body["items"].([]any)
	if len(items) != 3 {
		t.Fatalf("batch items = %s", raw)
	}
	first := items[0].(map[string]any)
	if first["exists"] != true || first["sha256"] != sha || first["file_id"] != fileID || int(first["size"].(float64)) != len(data) || first["mime_type"] != "image/png" {
		t.Fatalf("batch item 0 = %v", first)
	}
	second := items[1].(map[string]any)
	if second["exists"] != false || second["sha256"] != "missing" || second["file_id"] != nil || second["size"] != nil || second["mime_type"] != nil {
		t.Fatalf("batch item 1 = %v", second)
	}
	// 错误：缺 ledger_id / sha256_list 非数组 / 不存在账本。
	status, body, raw = env.send(editorTok, http.MethodPost, "/api/v1/attachments/batch-exists", map[string]any{"sha256_list": []any{}}, nil)
	if status != http.StatusUnprocessableEntity || body["error"].(map[string]any)["code"] != "VALIDATION_ERROR" {
		t.Fatalf("batch missing ledger = %d %s", status, raw)
	}
	status, _, raw = env.send(editorTok, http.MethodPost, "/api/v1/attachments/batch-exists", map[string]any{"ledger_id": "ATT1", "sha256_list": "x"}, nil)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("batch bad list = %d %s", status, raw)
	}
	status, body, raw = env.send(otherTok, http.MethodPost, "/api/v1/attachments/batch-exists", map[string]any{"ledger_id": "ATT1", "sha256_list": []any{sha}}, nil)
	requireError(t, status, body, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "batch other ledger")

	// 分类图标：无 ledger_id，路径 user/category-icons。
	iconData := []byte("category-icon")
	status, icon, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/category-icons/upload", nil, "file", "icon.png", "image/png", iconData)
	requireOK(t, status, icon, raw, "category icon upload")
	if icon["ledger_id"] != "" || icon["file_name"] != "icon.png" || icon["sha256"] != shaHex(iconData) {
		t.Fatalf("icon body = %s", raw)
	}
	iconID := icon["file_id"].(string)
	var iconPath string
	var iconKind string
	var iconLedger sql.NullString
	if err := env.store.DB().QueryRowContext(context.Background(), `SELECT storage_path, attachment_kind, ledger_id FROM attachment_files WHERE id=?`, iconID).Scan(&iconPath, &iconKind, &iconLedger); err != nil {
		t.Fatalf("query icon: %v", err)
	}
	if iconKind != "category_icon" || iconLedger.Valid {
		t.Fatalf("icon kind/ledger = %s %+v", iconKind, iconLedger)
	}
	if filepath.Dir(iconPath) != filepath.Join(root, ownerID, "category-icons", shaHex(iconData)[:2]) {
		t.Fatalf("icon path = %s", iconPath)
	}
	status, iconDup, raw := attMultipart(t, env.app, ownerTok, "/api/v1/attachments/category-icons/upload", nil, "file", "again.png", "image/png", iconData)
	requireOK(t, status, iconDup, raw, "icon dedup")
	if iconDup["file_id"] != iconID {
		t.Fatalf("icon dedup body = %s", raw)
	}
	// editor 上传同 sha 图标 → 独立行。
	status, iconEditor, raw := attMultipart(t, env.app, editorTok, "/api/v1/attachments/category-icons/upload", nil, "file", "e.png", "image/png", iconData)
	requireOK(t, status, iconEditor, raw, "editor icon")
	editorIconID := iconEditor["file_id"].(string)
	if editorIconID == iconID {
		t.Fatalf("editor icon must not dedup owner icon")
	}

	// 下载权限：上传者本人 / 账本成员 / admin 旁路 / 他人 403 / 缺行/缺文件。
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/api/v1/attachments/"+fileID, nil)
	req.Header.Set("Authorization", "Bearer "+editorTok)
	resp, err := env.app.Test(req)
	if err != nil {
		t.Fatalf("download tx: %v", err)
	}
	dlRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(dlRaw) != string(data) || resp.Header.Get("Content-Type") != "image/png" || !strings.Contains(resp.Header.Get("Content-Disposition"), "evil name.png") {
		t.Fatalf("download tx status=%d headers=%v body=%q", resp.StatusCode, resp.Header, dlRaw)
	}
	if strings.Contains(string(dlRaw), storagePath) || strings.Contains(resp.Header.Get("Content-Disposition"), storagePath) {
		t.Fatalf("download leaked storage path")
	}
	// owner 作为同账本成员也能下载 editor 上传的交易附件。
	status, _, raw = attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+fileID, ownerTok)
	if status != http.StatusOK {
		t.Fatalf("owner download tx = %d %s", status, raw)
	}
	// viewer 仍可只读下载与 batch-exists。
	status, _, raw = attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+fileID, viewerTok)
	if status != http.StatusOK {
		t.Fatalf("viewer download tx = %d %s", status, raw)
	}
	status, body, raw = env.send(viewerTok, http.MethodPost, "/api/v1/attachments/batch-exists",
		map[string]any{"ledger_id": "ATT1", "sha256_list": []any{sha}}, nil)
	requireOK(t, status, body, raw, "viewer batch-exists")
	if items := body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["exists"] != true {
		t.Fatalf("viewer batch-exists items = %v", body)
	}
	status, body, raw = env.send(otherTok, http.MethodGet, "/api/v1/attachments/"+fileID, nil, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "ATTACHMENT_ACCESS_FORBIDDEN", "Attachment access forbidden", "other download tx")
	// 提升 other 为 admin → 旁路（仅附件端点）。
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin=1 WHERE id=?`, otherID); err != nil {
		t.Fatal(err)
	}
	status, _, raw = attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+fileID, otherTok)
	if status != http.StatusOK {
		t.Fatalf("admin bypass download = %d %s", status, raw)
	}
	if _, err := env.store.DB().ExecContext(context.Background(), `UPDATE users SET is_admin=0 WHERE id=?`, otherID); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(ownerTok, http.MethodGet, "/api/v1/attachments/no-such-id", nil, nil)
	requireError(t, status, body, raw, http.StatusNotFound, "ATTACHMENT_NOT_FOUND", "Attachment not found", "missing attachment row")
	// 分类图标共享：owner 的 icon 对同账本成员 editor 可见；editor 的 icon 不对 owner 共享（非 owner 角色）。
	status, _, raw = attDoRaw(t, env.app, http.MethodGet, "/api/v1/attachments/"+iconID, editorTok)
	if status != http.StatusOK {
		t.Fatalf("editor download owner icon = %d %s", status, raw)
	}
	status, body, raw = env.send(ownerTok, http.MethodGet, "/api/v1/attachments/"+editorIconID, nil, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "ATTACHMENT_ACCESS_FORBIDDEN", "Attachment access forbidden", "owner download editor icon")
	status, body, raw = env.send(otherTok, http.MethodGet, "/api/v1/attachments/"+iconID, nil, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "ATTACHMENT_ACCESS_FORBIDDEN", "Attachment access forbidden", "other download owner icon")

	// 缺文件 404。
	if err := os.Remove(storagePath); err != nil {
		t.Fatal(err)
	}
	status, body, raw = env.send(editorTok, http.MethodGet, "/api/v1/attachments/"+fileID, nil, nil)
	requireError(t, status, body, raw, http.StatusNotFound, "ATTACHMENT_FILE_MISSING", "Attachment file missing", "missing physical file")

	// PAT 一律 403（即便 token scope 合法）。
	status, pat, raw := env.send(ownerTok, http.MethodPost, "/api/v1/profile/pats", map[string]any{"name": "p", "scopes": []any{"mcp:read"}, "expires_in_days": 1}, nil)
	if status != http.StatusCreated {
		t.Fatalf("create pat = %d %s", status, raw)
	}
	patToken := pat["token"].(string)
	status, body, raw = env.send(patToken, http.MethodGet, "/api/v1/attachments/"+iconID, nil, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "pat attachment")
	status, body, raw = env.send(patToken, http.MethodPost, "/api/v1/attachments/batch-exists", map[string]any{"ledger_id": "ATT1", "sha256_list": []any{}}, nil)
	requireError(t, status, body, raw, http.StatusForbidden, "", "PAT can only be used for MCP endpoints", "pat batch")

	// 个人账本 owner 正常上传，不受共享账本 viewer 收紧影响。
	personalTok, _, personalID := env.register("att-personal@example.com", "web")
	seedLedger(t, env, "l-personal", "PERS", personalID, nil)
	personalData := []byte("personal-attachment")
	status, personal, raw := attMultipart(t, env.app, personalTok, "/api/v1/attachments/upload", map[string]string{"ledger_id": "PERS"}, "file", "personal.png", "image/png", personalData)
	requireOK(t, status, personal, raw, "personal owner upload")
	if personal["ledger_id"] != "PERS" || personal["sha256"] != shaHex(personalData) || int(personal["size"].(float64)) != len(personalData) {
		t.Fatalf("personal upload body = %s", raw)
	}
}

// TestAttachmentsExternalIDPrecedenceAndLegacyOwnerHTTP 覆盖 HTTP 路径：
// 同名 external_id 优先本人账本（即使较新且还以 viewer 身份在更早的他人同名账本里）；
// 无 ledger_members owner 行的个人账本由其 user_id 本人上传成功；viewer 拒绝且无副作用。
func TestAttachmentsExternalIDPrecedenceAndLegacyOwnerHTTP(t *testing.T) {
	env := newWriteTestEnv(t, nil)
	aTok, _, aID := env.register("att-dup-a@example.com", "web")
	bTok, _, bID := env.register("att-dup-b@example.com", "web")
	vTok, _, vID := env.register("att-dup-viewer@example.com", "web")
	cTok, _, cID := env.register("att-legacy-owner@example.com", "web")
	db := env.store.DB()
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	const early = "2026-01-01 00:00:00.000000"
	const late = "2026-01-02 00:00:00.000000"
	// B 更早的共享账本 DUP：bID 为 owner，aID 与 vID 为 viewer。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-dup-b', ?, 'DUP', 'Earlier Shared', 'CNY', 1, ?)`, bID, early)
	mustExec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES
		('l-dup-b', ?, 'owner', ?), ('l-dup-b', ?, 'viewer', ?), ('l-dup-b', ?, 'viewer', ?)`,
		bID, early, aID, early, vID, early)
	// A 更晚的自有账本 DUP：aID 为 owner。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-dup-a', ?, 'DUP', 'Later Own', 'CNY', 1, ?)`, aID, late)
	mustExec(`INSERT INTO ledger_members(ledger_id,user_id,role,joined_at) VALUES ('l-dup-a', ?, 'owner', ?)`, aID, late)
	// C 的旧库/恢复库个人账本 SOLO：ledgers.user_id=cID，但缺 ledger_members owner 行。
	mustExec(`INSERT INTO ledgers(id,user_id,external_id,name,currency,month_start_day,created_at)
		VALUES ('l-solo', ?, 'SOLO', 'Legacy Solo', 'CNY', 1, ?)`, cID, early)

	// A 上传 DUP → 选择本人较新的 l-dup-a，物理路径按 A 的 owner 目录。
	aData := []byte("http-dup-a-owned")
	status, aBody, raw := attMultipart(t, env.app, aTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "DUP"}, "file", "a.png", "image/png", aData)
	requireOK(t, status, aBody, raw, "A same-name upload")
	aFileID := aBody["file_id"].(string)
	shaA := shaHex(aData)
	var aLedger, aUser, aStorage string
	if err := db.QueryRowContext(context.Background(), `SELECT ledger_id, user_id, storage_path FROM attachment_files WHERE id = ?`, aFileID).
		Scan(&aLedger, &aUser, &aStorage); err != nil {
		t.Fatalf("query A attachment: %v", err)
	}
	wantADir := filepath.Join(env.cfg.AttachmentStorageDir, aID, "DUP", shaA[:2])
	if aLedger != "l-dup-a" || aUser != aID || filepath.Dir(aStorage) != wantADir {
		t.Fatalf("A attachment ledger/user/dir = %q/%q/%q want l-dup-a/%q/%q", aLedger, aUser, filepath.Dir(aStorage), aID, wantADir)
	}
	if got := dbCount(t, db, `SELECT COUNT(*) FROM attachment_files WHERE ledger_id = 'l-dup-b'`); got != 0 {
		t.Fatalf("B ledger rows after A upload = %d want 0", got)
	}

	// viewer v 上传同名 DUP：只解析到 B 的 viewer 角色 → 404 且无行/文件副作用。
	rowsBefore := dbCount(t, db, `SELECT COUNT(*) FROM attachment_files`)
	filesBefore := countFilesUnder(t, env.cfg.AttachmentStorageDir)
	status, vBody, raw := attMultipart(t, env.app, vTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "DUP"}, "file", "v.png", "image/png", []byte("viewer-denied-dup"))
	requireError(t, status, vBody, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "viewer same-name upload")
	if got := dbCount(t, db, `SELECT COUNT(*) FROM attachment_files`); got != rowsBefore {
		t.Fatalf("attachment rows after viewer DUP upload = %d want %d", got, rowsBefore)
	}
	if got := countFilesUnder(t, env.cfg.AttachmentStorageDir); got != filesBefore {
		t.Fatalf("attachment files after viewer DUP upload = %d want %d", got, filesBefore)
	}

	// B owner 上传同名 DUP → 落 B 自己的账本 l-dup-b。
	bData := []byte("http-dup-b-shared")
	status, bBody, raw := attMultipart(t, env.app, bTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "DUP"}, "file", "b.png", "image/png", bData)
	requireOK(t, status, bBody, raw, "B owner same-name upload")
	bFileID := bBody["file_id"].(string)
	shaB := shaHex(bData)
	var bLedger string
	if err := db.QueryRowContext(context.Background(), `SELECT ledger_id FROM attachment_files WHERE id = ?`, bFileID).Scan(&bLedger); err != nil || bLedger != "l-dup-b" {
		t.Fatalf("B attachment ledger = %q err=%v want l-dup-b", bLedger, err)
	}

	// A 的 batch-exists 解析到本人 l-dup-a：只见 shaA，不见 B 的 shaB。
	status, batchBody, raw := env.send(aTok, http.MethodPost, "/api/v1/attachments/batch-exists",
		map[string]any{"ledger_id": "DUP", "sha256_list": []any{shaA, shaB}}, nil)
	requireOK(t, status, batchBody, raw, "A same-name batch-exists")
	items, _ := batchBody["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("A batch items = %v", batchBody)
	}
	first, _ := items[0].(map[string]any)
	second, _ := items[1].(map[string]any)
	if first["exists"] != true || first["file_id"] != aFileID || second["exists"] != false || second["file_id"] != nil {
		t.Fatalf("A batch items = %v want shaA exists(%s)/shaB missing", items, aFileID)
	}

	// C 的无成员行个人账本：本人按 owner 处理上传成功；batch-exists 命中；非成员 404。
	cData := []byte("http-legacy-solo")
	status, cBody, raw := attMultipart(t, env.app, cTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "SOLO"}, "file", "c.png", "image/png", cData)
	requireOK(t, status, cBody, raw, "legacy owner upload")
	cFileID := cBody["file_id"].(string)
	shaC := shaHex(cData)
	var cLedger, cUser string
	if err := db.QueryRowContext(context.Background(), `SELECT ledger_id, user_id FROM attachment_files WHERE id = ?`, cFileID).Scan(&cLedger, &cUser); err != nil || cLedger != "l-solo" || cUser != cID {
		t.Fatalf("legacy attachment ledger/user = %q/%q err=%v want l-solo/%s", cLedger, cUser, err, cID)
	}
	status, cBatch, raw := env.send(cTok, http.MethodPost, "/api/v1/attachments/batch-exists",
		map[string]any{"ledger_id": "SOLO", "sha256_list": []any{shaC}}, nil)
	requireOK(t, status, cBatch, raw, "legacy owner batch-exists")
	if cItems, _ := cBatch["items"].([]any); len(cItems) != 1 || cItems[0].(map[string]any)["exists"] != true || cItems[0].(map[string]any)["file_id"] != cFileID {
		t.Fatalf("legacy batch items = %v want exists %s", cBatch, cFileID)
	}
	rowsBefore = dbCount(t, db, `SELECT COUNT(*) FROM attachment_files`)
	filesBefore = countFilesUnder(t, env.cfg.AttachmentStorageDir)
	status, aSoloBody, raw := attMultipart(t, env.app, aTok, "/api/v1/attachments/upload",
		map[string]string{"ledger_id": "SOLO"}, "file", "x.png", "image/png", []byte("non-owner-solo"))
	requireError(t, status, aSoloBody, raw, http.StatusNotFound, "LEDGER_NOT_FOUND", "Ledger not found", "non-owner legacy SOLO upload")
	if got := dbCount(t, db, `SELECT COUNT(*) FROM attachment_files`); got != rowsBefore {
		t.Fatalf("attachment rows after non-owner SOLO = %d want %d", got, rowsBefore)
	}
	if got := countFilesUnder(t, env.cfg.AttachmentStorageDir); got != filesBefore {
		t.Fatalf("attachment files after non-owner SOLO = %d want %d", got, filesBefore)
	}
}
