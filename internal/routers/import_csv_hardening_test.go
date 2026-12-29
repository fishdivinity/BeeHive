package routers

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/fishdivinity/beehive/internal/importdata"
)

func TestImportCSVRejectsRowLimitWithExistingError(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-csv-rows@example.com", "web")
	env.createLedger(token, "CSVROWS", "Rows", "CNY")
	raw := "类型,金额,时间,分类\n" + strings.Repeat("支出,1,2026-01-02,餐饮\n", importdata.MaxRowCount+1)
	up := doUpload(t, env.app, token, map[string]string{"target_ledger_id": "CSVROWS"}, "rows.csv", []byte(raw))
	if up.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("rows upload = %d %s", up.status, up.body)
	}
	body := parseJSONMap(t, up.body)
	if body["error_code"] != importdata.CodeTooManyRows || body["limit_rows"].(float64) != importdata.MaxRowCount {
		t.Fatalf("rows error envelope = %v", body)
	}
}

func TestImportCSVRejectsParseResourceLimits(t *testing.T) {
	env := newImportTestEnv(t, nil)
	token, _ := env.register("import-csv-limits@example.com", "web")
	env.createLedger(token, "CSVLIM", "CSV Limits", "CNY")
	hugeField := strings.Repeat("a", importdata.MaxCSVFieldBytes+1)
	hugeRow := strings.Repeat(strings.Repeat("b", importdata.MaxCSVFieldBytes)+",", 20) + "\n"
	cases := []struct {
		name  string
		data  string
		kind  string
		limit int
	}{
		{"columns", "a,b\n" + strings.Repeat("x,", importdata.MaxCSVColumns) + "x\n", importdata.CSVLimitColumns, importdata.MaxCSVColumns},
		{"cells", strings.Repeat(strings.Repeat(",", importdata.MaxCSVColumns-1)+"\n", importdata.MaxCSVCells/importdata.MaxCSVColumns+2), importdata.CSVLimitCells, importdata.MaxCSVCells},
		{"field_bytes", "a,b\n" + hugeField + "\n", importdata.CSVLimitFieldBytes, importdata.MaxCSVFieldBytes},
		{"row_bytes", "a,b\n" + hugeRow, importdata.CSVLimitRowBytes, importdata.MaxCSVRecordBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := doUpload(t, env.app, token, nil, tc.name+".csv", []byte(tc.data))
			if up.status != http.StatusRequestEntityTooLarge {
				t.Fatalf("upload = %d %s", up.status, up.body)
			}
			body := parseJSONMap(t, up.body)
			if body["error_code"] != importdata.CodeParseLimitExceeded {
				t.Fatalf("error_code = %v want %s (%s)", body["error_code"], importdata.CodeParseLimitExceeded, up.body)
			}
			if body["limit_kind"] != tc.kind {
				t.Fatalf("limit_kind = %v want %s", body["limit_kind"], tc.kind)
			}
			if got, _ := body["limit"].(float64); got != float64(tc.limit) {
				t.Fatalf("limit = %v want %d", body["limit"], tc.limit)
			}
		})
	}
}

func TestMCPPreviewImportCSVParseLimits(t *testing.T) {
	env := newSharedTestEnv(t, nil)
	token, _ := env.register("mcp-csv-limits@example.com", "web")
	env.createLedger(token, "CSVLIM", "CSV Limits", "CNY", 1)
	pat := env.createPAT(token, []string{"mcp:read", "mcp:write"})
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"columns", "a,b\n" + strings.Repeat("x,", importdata.MaxCSVColumns) + "x\n", "CSV row has more than 256 columns"},
		{"field_bytes", "a,b\n" + strings.Repeat("a", importdata.MaxCSVFieldBytes+1) + "\n", "CSV field exceeds 65536 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uploaded := mcpToolOK(t, env, pat, "upload_attachment", map[string]any{
				"file_name":      tc.name + ".csv",
				"content_base64": base64.StdEncoding.EncodeToString([]byte(tc.content)),
				"ledger_id":      "CSVLIM",
			})
			fileID := uploaded["file_id"].(string)
			text := mcpToolErr(t, env, pat, "preview_import_file", map[string]any{"file_id": fileID, "time_zone": "UTC"})
			if !strings.Contains(text, tc.want) {
				t.Fatalf("MCP preview error = %q want substring %q", text, tc.want)
			}
		})
	}
}
