package importdata

import (
	"testing"
)

func TestImportAPIErrorHelpers(t *testing.T) {
	e := ErrUploadEmptyFile()
	if e.Status != 400 || e.Message != "" || e.Extra["error_code"] != "IMPORT_EMPTY_FILE" {
		t.Fatalf("empty file err = %+v", e)
	}
	e = ErrUploadFileTooLarge()
	if e.Status != 413 || e.Extra["error_code"] != "IMPORT_FILE_TOO_LARGE" || e.Extra["limit_bytes"] != MaxFileBytes {
		t.Fatalf("file too large err = %+v", e)
	}
	e = ErrUploadTooManyRows()
	if e.Status != 413 || e.Extra["limit_rows"] != MaxRowCount {
		t.Fatalf("too many rows err = %+v", e)
	}
	e = ErrUploadPayloadTooLarge(MaxTokenUserBytes)
	if e.Status != 413 || e.Extra["error_code"] != CodePayloadTooLarge || e.Extra["limit_bytes"] != int64(MaxTokenUserBytes) {
		t.Fatalf("payload too large err = %+v", e)
	}
	e = ErrUploadParseLimitExceeded(CSVLimitColumns, MaxCSVColumns)
	if e.Status != 413 || e.Extra["error_code"] != CodeParseLimitExceeded ||
		e.Extra["limit_kind"] != CSVLimitColumns || e.Extra["limit"] != MaxCSVColumns {
		t.Fatalf("parse limit err = %+v", e)
	}
	if e := ErrImportTokenExpired(); e.Status != 410 || e.Extra["error_code"] != "IMPORT_TOKEN_EXPIRED" {
		t.Fatalf("token expired err = %+v", e)
	}
	if e := ErrImportLedgerNotFound(); e.Status != 404 || e.Extra["error_code"] != "IMPORT_LEDGER_NOT_FOUND" {
		t.Fatalf("ledger not found err = %+v", e)
	}
	if e := APIError(400, CodeNoTargetLedger, "extra", 1, "bad"); e.Status != 400 || e.Extra["error_code"] != CodeNoTargetLedger || e.Extra["extra"] != 1 {
		t.Fatalf("custom err = %+v", e)
	}
}

func TestDecodePreviewAndMappingPayloads(t *testing.T) {
	m, err := DecodeFieldMappingJSON([]byte(`{"tx_type":"类型","amount":"金额","happened_at":"时间","category_name":"分类"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !m.RequiredComplete() || m.Tags == nil || !m.StripCurrencySymbols || m.ExpenseIsNegative || m.TZOffsetMinutes != nil {
		t.Fatalf("defaults = %+v", m)
	}
	m, err = DecodeFieldMappingJSON([]byte(`{"tx_type":"t","strip_currency_symbols":false,"expense_is_negative":true,"tz_offset_minutes":480,"tags":["a"],"unknown":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if m.StripCurrencySymbols || !m.ExpenseIsNegative || m.TZOffsetMinutes == nil || *m.TZOffsetMinutes != 480 || len(m.Tags) != 1 {
		t.Fatalf("explicit = %+v", m)
	}
	if _, err := DecodeFieldMappingJSON([]byte(`{"strip_currency_symbols":"yes"}`)); err == nil {
		t.Fatal("wrong field type should error")
	}

	req, err := DecodePreviewRequest([]byte(`{"mapping":{"tx_type":"T"},"target_ledger_id":"","dedup_strategy":"insert_all","auto_tag_names":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Mapping == nil || *req.Mapping.TxType != "T" || req.TargetLedgerID == nil || *req.TargetLedgerID != "" ||
		req.DedupStrategy == nil || *req.DedupStrategy != "insert_all" || req.AutoTagNames == nil || len(*req.AutoTagNames) != 0 {
		t.Fatalf("preview req = %+v", req)
	}
	empty, err := DecodePreviewRequest([]byte(`{}`))
	if err != nil || empty.Mapping != nil || empty.TargetLedgerID != nil || empty.DedupStrategy != nil || empty.AutoTagNames != nil {
		t.Fatalf("empty preview req = %+v err=%v", empty, err)
	}
	if _, err := DecodePreviewRequest([]byte(`{"dedup_strategy":"bad"}`)); err == nil {
		t.Fatal("bad dedup should error")
	}
}
