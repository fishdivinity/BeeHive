package store

import "testing"

func TestReadSupportMigrationSchema(t *testing.T) {
	s := openTestStore(t)
	wantColumns := map[string][]string{
		"exchange_rate_cache": {
			"base_currency", "rate_date", "source", "payload_json", "fetched_at",
		},
		"attachment_files": {
			"id", "ledger_id", "user_id", "sha256", "size_bytes", "mime_type",
			"file_name", "storage_path", "attachment_kind", "created_at",
		},
	}
	for table, want := range wantColumns {
		got := tableColumns(t, s, table)
		if len(got.columns) != len(want) {
			t.Fatalf("%s 列数 %d，期望 %d：%v", table, len(got.columns), len(want), got.columns)
		}
		for _, column := range want {
			if !got.columns[column] {
				t.Fatalf("%s 缺少列 %s（实际 %v）", table, column, got.columns)
			}
		}
	}
	cachePK := tableColumns(t, s, "exchange_rate_cache").primary
	if len(cachePK) != 1 || cachePK[0] != "base_currency" {
		t.Fatalf("exchange_rate_cache 主键 = %v", cachePK)
	}
	attachmentPK := tableColumns(t, s, "attachment_files").primary
	if len(attachmentPK) != 1 || attachmentPK[0] != "id" {
		t.Fatalf("attachment_files 主键 = %v", attachmentPK)
	}
	if SchemaVersion() != 14 {
		t.Fatalf("SchemaVersion = %d，期望 14", SchemaVersion())
	}
}
