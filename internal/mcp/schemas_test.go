package mcp

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func jsonNumberEquals(v any, want string) bool {
	switch n := v.(type) {
	case json.Number:
		return n.String() == want
	case int64:
		return strconv.FormatInt(n, 10) == want
	case int:
		return strconv.Itoa(n) == want
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64) == want
	default:
		return false
	}
}

func loadGoldenWire(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/golden/wire_golden.json")
	if err != nil {
		t.Fatalf("read wire golden: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse wire golden: %v", err)
	}
	return doc
}

func goldenCase(t *testing.T, wire map[string]any, name string) map[string]any {
	t.Helper()
	cases, _ := wire["cases"].(map[string]any)
	c, ok := cases[name].(map[string]any)
	if !ok {
		t.Fatalf("golden case %q missing", name)
	}
	return c
}

func goldenJSONBody(t *testing.T, c map[string]any) map[string]any {
	t.Helper()
	body, _ := c["body"].(string)
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("golden body not JSON: %v (%q)", err, body)
	}
	return doc
}

// TestToolDefinitionsMatchGolden 锁定 55 个 tool 的顺序、名称、描述、固定 JSON Schema、
// outputSchema、annotations 与上游 FastMCP golden 逐字段一致（含显式 false 布尔）。
func TestToolDefinitionsMatchGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/golden/tools_golden.json")
	if err != nil {
		t.Fatalf("read tools golden: %v", err)
	}
	var doc struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatalf("ToolDefinitions: %v", err)
	}
	if len(specs) != 55 || len(doc.Result.Tools) != 55 {
		t.Fatalf("tool count = %d (golden %d), want 55", len(specs), len(doc.Result.Tools))
	}
	readCount := 0
	for i, spec := range specs {
		var golden map[string]any
		if err := json.Unmarshal(doc.Result.Tools[i], &golden); err != nil {
			t.Fatal(err)
		}
		if golden["name"] != spec.Name {
			t.Fatalf("tool[%d] name = %q, golden %q", i, spec.Name, golden["name"])
		}
		if isReadTool(spec.Name) {
			readCount++
			if spec.Scope != ScopeMCPRead {
				t.Fatalf("%s scope = %q want %q", spec.Name, spec.Scope, ScopeMCPRead)
			}
		} else if spec.Scope != ScopeMCPWrite {
			t.Fatalf("%s scope = %q want %q", spec.Name, spec.Scope, ScopeMCPWrite)
		}
		if spec.Description != golden["description"] {
			t.Fatalf("%s description mismatch", spec.Name)
		}

		// annotations 逐字段对齐上游显式布尔值。
		goldenAnn, _ := golden["annotations"].(map[string]any)
		gotTool, err := json.Marshal(spec.sdkTool())
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(gotTool, &got); err != nil {
			t.Fatal(err)
		}
		gotAnn, _ := got["annotations"].(map[string]any)
		for _, key := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			want, _ := goldenAnn[key].(bool)
			value, present := gotAnn[key]
			actual := false
			if present {
				actual, _ = value.(bool)
			}
			if actual != want {
				t.Fatalf("%s annotation %s = %v (present=%v) want %v", spec.Name, key, actual, present, want)
			}
		}

		// 期望 wire = golden 原样（SDK v1.9.1 显式输出 false 的 readOnlyHint/idempotentHint）。
		expected := cloneJSONValue(golden).(map[string]any)
		if !reflect.DeepEqual(got, expected) {
			gotPretty, _ := json.MarshalIndent(got, "", "  ")
			expPretty, _ := json.MarshalIndent(expected, "", "  ")
			t.Fatalf("%s wire definition differs from golden\n--- got ---\n%s\n--- want ---\n%s", spec.Name, gotPretty, expPretty)
		}
	}
	if readCount != 26 {
		t.Fatalf("read tool count = %d, want 26 (write=%d, want 29)", readCount, 55-readCount)
	}
}

// TestToolNamesMatchPlan 独立锁定 26 read / 29 write 名称清单（跟上古 READ_FUNCTIONS 对齐）。
func TestToolNamesMatchPlan(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	wantRead := map[string]bool{}
	for _, name := range readToolNames {
		wantRead[name] = true
	}
	if len(wantRead) != 26 {
		t.Fatalf("readToolNames len = %d", len(wantRead))
	}
	// 上游 server.py 的 _READ_NAMES（11 基础读）；其它模块读函数由 register_capabilities 决定。
	baseRead := []string{
		"list_ledgers", "get_active_ledger", "list_transactions", "get_transaction",
		"list_categories", "list_accounts", "list_tags", "list_budgets", "get_ledger_stats",
		"get_analytics_summary", "search",
	}
	for _, name := range baseRead {
		if !wantRead[name] {
			t.Fatalf("base read tool %s missing from read set", name)
		}
	}
	seen := map[string]bool{}
	for _, spec := range specs {
		if seen[spec.Name] {
			t.Fatalf("duplicate tool %s", spec.Name)
		}
		seen[spec.Name] = true
		var schema map[string]any
		if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
			t.Fatalf("%s inputSchema: %v", spec.Name, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("%s inputSchema type = %v", spec.Name, schema["type"])
		}
		props, _ := schema["properties"].(map[string]any)
		for _, forbidden := range []string{"ctx", "user", "user_id"} {
			if _, ok := props[forbidden]; ok {
				t.Fatalf("%s accepts forbidden parameter %s", spec.Name, forbidden)
			}
		}
		// annotations 规则（上游 server.py / register_capabilities.py，按 golden 实测规则）：
		// 基础 11 读全 true/true；基础 8 写 destructiveHint/idempotentHint 仅
		// update_transaction/delete_transaction/update_budget 为 true，openWorldHint 仅
		// parse_and_create_from_text；其它模块 readOnly = read 且非 export_transactions，
		// destructive = 非 read，idempotent = (read 且非 export) 或 retry_operation，
		// openWorld = parse_receipt / preview_text_transactions。
		baseWrite := map[string]bool{
			"upload_attachment": true, "create_transaction": true, "create_transactions": true,
			"update_transaction": true, "delete_transaction": true, "create_category": true,
			"update_budget": true, "parse_and_create_from_text": true,
		}
		read := spec.Scope == ScopeMCPRead
		wantReadOnly := read && spec.Name != "export_transactions"
		wantIdempotent := (read && spec.Name != "export_transactions") || spec.Name == "retry_operation"
		var wantDestructive, wantOpenWorld bool
		if baseWrite[spec.Name] {
			wantDestructive = spec.Name == "update_transaction" || spec.Name == "delete_transaction" || spec.Name == "update_budget"
			wantIdempotent = wantDestructive
			wantOpenWorld = spec.Name == "parse_and_create_from_text"
		} else {
			wantDestructive = !read
			wantOpenWorld = spec.Name == "parse_receipt" || spec.Name == "preview_text_transactions"
		}
		if spec.Annotations.ReadOnlyHint != wantReadOnly {
			t.Fatalf("%s readOnlyHint = %v want %v", spec.Name, spec.Annotations.ReadOnlyHint, wantReadOnly)
		}
		if spec.Annotations.DestructiveHint == nil || *spec.Annotations.DestructiveHint != wantDestructive {
			t.Fatalf("%s destructiveHint = %v want %v", spec.Name, spec.Annotations.DestructiveHint, wantDestructive)
		}
		if spec.Annotations.IdempotentHint != wantIdempotent {
			t.Fatalf("%s idempotentHint = %v want %v", spec.Name, spec.Annotations.IdempotentHint, wantIdempotent)
		}
		if spec.Annotations.OpenWorldHint == nil || *spec.Annotations.OpenWorldHint != wantOpenWorld {
			t.Fatalf("%s openWorldHint = %v want %v", spec.Name, spec.Annotations.OpenWorldHint, wantOpenWorld)
		}
	}
}

// TestFixedSchemaConstraints 抽查上游 Pydantic schema 的关键约束，防止抓包替换时遗漏。
func TestFixedSchemaConstraints(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*ToolSpec{}
	for _, spec := range specs {
		byName[spec.Name] = spec
	}
	propSchema := func(specName string, path ...string) map[string]any {
		t.Helper()
		spec := byName[specName]
		if spec == nil {
			t.Fatalf("unknown tool %s", specName)
		}
		var node any = spec.schemaNode
		for _, key := range path {
			m, _ := node.(map[string]any)
			node = m[key]
		}
		out, _ := node.(map[string]any)
		if out == nil {
			t.Fatalf("%s schema path %v missing", specName, path)
		}
		return out
	}

	// create_transactions：顶层 required=[transactions]；BatchTransactionItem extra=forbid、
	// amount>0。上游 1..200 条约束不在 JSON Schema 里（FastMCP 1.27 golden 的
	// transactions 只有 items/title/type），由业务 handler 校验。
	tr := propSchema("create_transactions", "properties", "transactions")
	if tr["type"] != "array" || propSchema("create_transactions", "properties", "transactions", "items")["$ref"] != "#/$defs/BatchTransactionItem" {
		t.Fatalf("create_transactions.transactions = %v", tr)
	}
	var createRequired []any
	rawRequired, _ := byName["create_transactions"].schemaNode["required"].([]any)
	createRequired = rawRequired
	if len(createRequired) != 1 || createRequired[0] != "transactions" {
		t.Fatalf("create_transactions.required = %v want [transactions]", createRequired)
	}
	batchItem := propSchema("create_transactions", "$defs", "BatchTransactionItem")
	if batchItem["additionalProperties"] != false {
		t.Fatalf("BatchTransactionItem.additionalProperties = %v want false", batchItem["additionalProperties"])
	}
	amount := propSchema("create_transactions", "$defs", "BatchTransactionItem", "properties", "amount")
	if !jsonNumberEquals(amount["exclusiveMinimum"], "0") || amount["type"] != "number" {
		t.Fatalf("BatchTransactionItem.amount = %v", amount)
	}
	required, _ := batchItem["required"].([]any)
	if len(required) != 1 || required[0] != "amount" {
		t.Fatalf("BatchTransactionItem.required = %v want [amount]", required)
	}

	// manage_account：AccountFields 禁止额外字段（extra=forbid）；credit_limit>=0；billing_day 取 1..31。
	acctItem := propSchema("manage_account", "$defs", "AccountFields")
	if acctItem["additionalProperties"] != false {
		t.Fatalf("AccountFields.additionalProperties = %v", acctItem["additionalProperties"])
	}
	billing := propSchema("manage_account", "$defs", "AccountFields", "properties", "billing_day")
	// 可空整数字段在 Pydantic schema 里是 anyOf [integer constraints, null]。
	branches, _ := billing["anyOf"].([]any)
	if len(branches) != 2 {
		t.Fatalf("AccountFields.billing_day branches = %v", billing)
	}
	billingInt := branches[0].(map[string]any)
	if !jsonNumberEquals(billingInt["minimum"], "1") || !jsonNumberEquals(billingInt["maximum"], "31") || billingInt["type"] != "integer" {
		t.Fatalf("AccountFields.billing_day = %v", billing)
	}
	if branches[1].(map[string]any)["type"] != "null" {
		t.Fatalf("AccountFields.billing_day second branch = %v", branches[1])
	}
	creditLimit := propSchema("manage_account", "$defs", "AccountFields", "properties", "credit_limit")
	creditBranches, _ := creditLimit["anyOf"].([]any)
	if len(creditBranches) != 2 || !jsonNumberEquals(creditBranches[0].(map[string]any)["minimum"], "0") {
		t.Fatalf("AccountFields.credit_limit = %v", creditLimit)
	}
	// analyze_transactions：TransactionFilter 的 maxItems 为 100 / amount >= 0 / extra=forbid（禁止额外字段）。
	tf := propSchema("analyze_transactions", "$defs", "TransactionFilter")
	if tf["additionalProperties"] != false {
		t.Fatalf("TransactionFilter.additionalProperties = %v", tf["additionalProperties"])
	}
	tagIDs := propSchema("analyze_transactions", "$defs", "TransactionFilter", "properties", "tag_ids")
	if !jsonNumberEquals(tagIDs["maxItems"], "100") {
		t.Fatalf("TransactionFilter.tag_ids.maxItems = %v", tagIDs["maxItems"])
	}
	// save_classification_rule：ClassificationRule 必填 name/category_id，except_sync_ids <=1000。
	rule := propSchema("save_classification_rule", "$defs", "ClassificationRule")
	if rule["additionalProperties"] != false {
		t.Fatalf("ClassificationRule.additionalProperties = %v", rule["additionalProperties"])
	}
	ruleRequired, _ := rule["required"].([]any)
	if len(ruleRequired) != 2 || ruleRequired[0] != "name" || ruleRequired[1] != "category_id" {
		t.Fatalf("ClassificationRule.required = %v", ruleRequired)
	}
	except := propSchema("save_classification_rule", "$defs", "ClassificationRule", "properties", "except_sync_ids")
	if !jsonNumberEquals(except["maxItems"], "1000") {
		t.Fatalf("ClassificationRule.except_sync_ids.maxItems = %v", except["maxItems"])
	}
	// read_attachment 无 outputSchema（内容由 handler 直接构造）。
	if len(byName["read_attachment"].OutputSchema) != 0 {
		t.Fatalf("read_attachment should not define outputSchema")
	}
	if byName["export_transactions"].Annotations.ReadOnlyHint {
		t.Fatal("export_transactions readOnlyHint must be false even though scope is mcp:read")
	}
}

func TestValidateArgumentsAndDefaults(t *testing.T) {
	specs, err := ToolDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*ToolSpec{}
	for _, spec := range specs {
		byName[spec.Name] = spec
	}

	// create_transactions：嵌套默认值 + 顶层默认值 + JSON 数字校验。
	args, err := byName["create_transactions"].validateArguments(json.RawMessage(
		`{"transactions":[{"amount":38.5}],"idempotency_key":"k1","bogus_top_level":1}`))
	if err != nil {
		t.Fatalf("validate create_transactions: %v", err)
	}
	tx := args["transactions"].([]any)[0].(map[string]any)
	if tx["tx_type"] != "expense" || tx["exclude_from_stats"] != false || tx["exclude_from_budget"] != false {
		t.Fatalf("BatchTransactionItem defaults = %#v", tx)
	}
	if args["ledger_id"] != nil || args["time_zone"] != nil {
		t.Fatalf("optional defaults = %#v", args)
	}
	if _, ok := args["bogus_top_level"]; !ok {
		t.Fatal("top-level extra field should be ignored like Pydantic extra=ignore (kept in raw map)")
	}

	// 必填缺失 / 类型错误 / 嵌套 extra=forbid / 金额约束。
	for name, raw := range map[string]string{
		"missing_required":   `{}`,
		"wrong_type":         `{"transactions":"x"}`,
		"extra_nested_field": `{"transactions":[{"amount":1,"nope":true}]}`,
		"zero_amount":        `{"transactions":[{"amount":0}]}`,
		"negative_amount":    `{"transactions":[{"amount":-3}]}`,
		"bool_amount":        `{"transactions":[{"amount":true}]}`,
	} {
		if _, err := byName["create_transactions"].validateArguments(json.RawMessage(raw)); err == nil {
			t.Fatalf("create_transactions %s should fail validation", name)
		}
	}
	if _, err := byName["get_transaction"].validateArguments(json.RawMessage(`{}`)); err == nil {
		t.Fatal("get_transaction without sync_id should fail")
	}
	if _, err := byName["list_transactions"].validateArguments(json.RawMessage(`{"limit":"abc"}`)); err == nil {
		t.Fatal("list_transactions limit=abc should fail")
	}
	// 顶层可选字段省略时补齐 schema 默认值。
	args, err = byName["list_transactions"].validateArguments(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("list_transactions empty args: %v", err)
	}
	if !jsonNumberEquals(args["limit"], "50") {
		t.Fatalf("list_transactions default limit = %v want 50", args["limit"])
	}
	args, err = byName["get_analytics_summary"].validateArguments(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("get_analytics_summary empty args: %v", err)
	}
	if args["scope"] != "month" || !jsonNumberEquals(args["tz_offset_minutes"], "0") {
		t.Fatalf("get_analytics_summary defaults = %#v", args)
	}
	// $ref/anyOf 子模型 defaults：manage_account.data.confirm 外层 + AccountFields 无默认。
	args, err = byName["manage_account"].validateArguments(json.RawMessage(
		`{"action":"create","ledger_id":"l1","data":{"name":"Cash"}}`))
	if err != nil {
		t.Fatalf("manage_account: %v", err)
	}
	if args["confirm"] != false {
		t.Fatalf("manage_account default confirm = %v", args["confirm"])
	}
	// TransactionFilter 默认数组/布尔被补齐（filters 通过 anyOf $ref）。
	args, err = byName["analyze_transactions"].validateArguments(json.RawMessage(
		`{"ledger_id":"l1","filters":{"min_amount":10}}`))
	if err != nil {
		t.Fatalf("analyze_transactions filters: %v", err)
	}
	filters := args["filters"].(map[string]any)
	if filters["include_excluded"] != false {
		t.Fatalf("TransactionFilter.include_excluded default = %v", filters["include_excluded"])
	}
	// read_attachment 无 outputSchema 但参数校验正常。
	if _, err := byName["read_attachment"].validateArguments(json.RawMessage(`{"file_id":"f1"}`)); err != nil {
		t.Fatalf("read_attachment: %v", err)
	}
}

func TestSchemaPropertyIsModel(t *testing.T) {
	specs, _ := ToolDefinitions()
	byName := map[string]*ToolSpec{}
	for _, spec := range specs {
		byName[spec.Name] = spec
	}
	cases := []struct {
		tool, prop string
		want       bool
	}{
		{"manage_account", "data", true},
		{"manage_account", "ledger_id", false},
		{"analyze_transactions", "filters", true},
		{"analyze_transactions", "comparison", true},
		{"preview_import", "candidates", false},
		{"save_classification_rule", "data", true},
		{"list_transactions", "limit", false},
	}
	for _, tc := range cases {
		if got := byName[tc.tool].schemaPropertyIsModel(tc.prop); got != tc.want {
			t.Fatalf("%s.%s isModel = %v want %v", tc.tool, tc.prop, got, tc.want)
		}
	}
}

// TestSummarizeArgs 转译上游 tests/test_mcp_call_log.py 的摘要用例。
func TestSummarizeArgs(t *testing.T) {
	summary := SummarizeArgs(map[string]any{
		"amount":   38.5,
		"tx_type":  "expense",
		"category": "咖啡",
		"note":     "今天心情不好,在咖啡店哭了一下午",
		"text":     "我今天在 xxx 花了 38",
	})
	if summary == nil {
		t.Fatal("summary should not be nil")
	}
	for _, want := range []string{"amount=38.5", "tx_type=expense", "category=咖啡"} {
		if !strings.Contains(*summary, want) {
			t.Fatalf("summary %q missing %q", *summary, want)
		}
	}
	for _, forbidden := range []string{"note", "心情", "text"} {
		if strings.Contains(*summary, forbidden) {
			t.Fatalf("summary %q leaks %q", *summary, forbidden)
		}
	}
	long := SummarizeArgs(map[string]any{"category": strings.Repeat("x", 100)})
	if long == nil || len([]rune(*long)) > 200 || !strings.Contains(*long, "category=") || !strings.Contains(*long, "…") {
		t.Fatalf("long summary = %v", long)
	}
	if got := SummarizeArgs(map[string]any{}); got != nil {
		t.Fatalf("empty summary = %q want nil", *got)
	}
	if got := SummarizeArgs(map[string]any{"x": nil}); got != nil {
		t.Fatalf("nil-only summary = %q want nil", *got)
	}
	// list/dict/bool/敏感字段与总长 200 截断。
	got := SummarizeArgs(map[string]any{
		"tags":           []any{"a", "b"},
		"filters":        map[string]any{"a": 1, "b": 2},
		"confirm":        true,
		"content_base64": "AAAA",
		"file_name":      "receipt.jpg",
	})
	if got == nil || *got != "confirm=True, filters={...2}, tags=[2]" {
		t.Fatalf("mixed summary = %v", got)
	}
	many := map[string]any{}
	for i := range 30 {
		many[string(rune('a'+i%26))+strings.Repeat("k", 2)] = strings.Repeat("v", 20)
	}
	truncated := SummarizeArgs(many)
	if truncated == nil || len([]rune(*truncated)) != 200 || !strings.HasSuffix(*truncated, "…") {
		t.Fatalf("total-length summary runes = %d, want 200 ending with ellipsis", len([]rune(*truncated)))
	}
	// 带 schema：子模型参数按 BaseModel 记 {fields:N}。
	specs, _ := ToolDefinitions()
	var manage *ToolSpec
	for _, spec := range specs {
		if spec.Name == "manage_account" {
			manage = spec
		}
	}
	modelSummary := summarizeArgs(manage, map[string]any{
		"action": "create", "ledger_id": "l1", "data": map[string]any{"name": "Cash"},
		"confirm": true,
	})
	if modelSummary == nil || !strings.Contains(*modelSummary, "data={fields:1}") {
		t.Fatalf("model summary = %v", modelSummary)
	}
}
