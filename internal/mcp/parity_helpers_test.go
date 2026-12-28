package mcp

import (
	"encoding/json"
	"testing"
)

func TestMCPJSONNumberPreservation(t *testing.T) {
	obj := decodeJSONObject(`{"a":5,"b":5.0,"c":"中文","nested":{"sizeBytes":123}}`)
	if n, ok := obj["a"].(json.Number); !ok || n.String() != "5" {
		t.Errorf("decodeJSONObject a = %#v want json.Number 5", obj["a"])
	}
	if n, ok := obj["b"].(json.Number); !ok || n.String() != "5.0" {
		t.Errorf("decodeJSONObject b = %#v want json.Number 5.0", obj["b"])
	}
	cloned := cloneMapJSON(map[string]any{"f": float64(100), "i": 3, "zh": "中文<&>"})
	if n, ok := cloned["f"].(json.Number); !ok || n.String() != "100.0" {
		t.Errorf("cloneMapJSON float = %#v want json.Number 100.0", cloned["f"])
	}
	if n, ok := cloned["i"].(json.Number); !ok || n.String() != "3" {
		t.Errorf("cloneMapJSON int = %#v want json.Number 3", cloned["i"])
	}
	type sample struct {
		Amount float64 `json:"amount"`
		Count  int64   `json:"count"`
		Note   string  `json:"note"`
	}
	m := mapFromAny(sample{Amount: 12, Count: 3, Note: "中文"})
	if n, ok := m["amount"].(json.Number); !ok || n.String() != "12.0" {
		t.Errorf("mapFromAny float64 = %#v want json.Number 12.0", m["amount"])
	}
	if n, ok := m["count"].(json.Number); !ok || n.String() != "3" {
		t.Errorf("mapFromAny int64 = %#v want json.Number 3", m["count"])
	}
	sl := sliceFromAny([]float64{12, 1.5})
	if len(sl) != 2 || sl[0].(json.Number).String() != "12.0" || sl[1].(json.Number).String() != "1.5" {
		t.Errorf("sliceFromAny = %#v", sl)
	}
	nm := jsonNormalizedMap(map[string]any{"amount": float64(12), "ratio": 1.5})
	if nm["amount"].(json.Number).String() != "12.0" || nm["ratio"].(json.Number).String() != "1.5" {
		t.Errorf("jsonNormalizedMap = %#v", nm)
	}
}

func TestMCPSchemaNumberCoercion(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatalf("ToolDefinitions: %v", err)
	}
	byName := map[string]*ToolSpec{}
	for _, sp := range specs {
		byName[sp.Name] = sp
	}
	// JSON Schema number 字段按 Pydantic float 语义：输入整数 12 → float64(12)。
	args, err := byName["create_transaction"].validateArguments(json.RawMessage(
		`{"amount":12,"happened_at":"2026-01-02T03:04:05+00:00","note":"午餐<&>"}`))
	if err != nil {
		t.Fatalf("create_transaction validate: %v", err)
	}
	if f, ok := args["amount"].(float64); !ok || f != 12 {
		t.Errorf("create_transaction amount = %#v (%T) want float64 12", args["amount"], args["amount"])
	}
	if args["tx_type"] != "expense" {
		t.Errorf("create_transaction tx_type default = %#v", args["tx_type"])
	}
	if v, ok := args["exclude_from_stats"].(bool); !ok || v {
		t.Errorf("create_transaction exclude_from_stats default = %#v", args["exclude_from_stats"])
	}
	// integer schema 字段/default 保持 int64（limit=50 而非 50.0）。
	args, err = byName["list_transactions"].validateArguments(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("list_transactions validate: %v", err)
	}
	if n, ok := args["limit"].(int64); !ok || n != 50 {
		t.Errorf("list_transactions limit = %#v (%T) want int64 50", args["limit"], args["limit"])
	}
	// 嵌套 BatchTransactionItem number 字段也转 float64。
	args, err = byName["create_transactions"].validateArguments(json.RawMessage(`{"transactions":[{"amount":12}]}`))
	if err != nil {
		t.Fatalf("create_transactions validate: %v", err)
	}
	items := args["transactions"].([]any)
	body := items[0].(map[string]any)
	if f, ok := body["amount"].(float64); !ok || f != 12 {
		t.Errorf("create_transactions amount = %#v (%T) want float64 12", body["amount"], body["amount"])
	}
	// anyOf integer / null 字段保持 int64。
	args, err = byName["manage_recurring_rule"].validateArguments(json.RawMessage(
		`{"action":"pause","ledger_id":"L01","record_id":"rec-1","expected_revision":7}`))
	if err != nil {
		t.Fatalf("manage_recurring_rule validate: %v", err)
	}
	if n, ok := args["expected_revision"].(int64); !ok || n != 7 {
		t.Errorf("manage_recurring_rule expected_revision = %#v (%T) want int64 7", args["expected_revision"], args["expected_revision"])
	}
}
