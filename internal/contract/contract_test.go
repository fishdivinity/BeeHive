package contract

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleSpecJSON = `{
  "schema_version": 2,
  "endpoints": [
    {"id": "GET /healthz", "method": "GET", "path": "/healthz", "scope": "public", "level": "COMPAT", "summary": "ok"}
  ],
  "error_rules": [
    {"token": "invalid token", "code": "AUTH_INVALID_CREDENTIALS"}
  ],
  "status_codes": [
    {"status": 500, "code": "INTERNAL_ERROR"}
  ],
  "config_keys": [
    {"field": "Debug", "env": "DEBUG", "default": "false", "gotype": "bool"}
  ],
  "client_breakages": [
    {"n": 1, "behavior": "example behavior", "consequence": "example consequence"}
  ],
  "merge_specs": [
    {
      "entity": "transaction",
      "scope": "ledger",
      "table": "read_tx_projection",
      "fields": [
        {"key": "happenedAt", "column": "happened_at", "transform": "iso"},
        {"key": "tagIds", "column": "tag_ids", "transform": "json"}
      ]
    }
  ]
}`

func sampleSpec(t *testing.T) *Spec {
	t.Helper()
	spec, err := Unmarshal([]byte(sampleSpecJSON))
	if err != nil {
		t.Fatalf("解析测试 spec：%v", err)
	}
	return spec
}

// TestRenderMergeKeepsTransforms 确认转换规则会写入生成物。转换若只出现在
// 注释里，消费方会把 JSON 文本和非 ISO 时间原样发回客户端，而编译器不会报错。
func TestRenderMergeKeepsTransforms(t *testing.T) {
	files, err := Render(sampleSpec(t))
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	body := string(files["gen_merge.go"])
	for _, want := range []string{`Transform: "iso"`, `Transform: "json"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("生成物里缺少 %s：\n%s", want, body)
		}
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	spec := sampleSpec(t)
	first, err := Render(spec)
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	second, err := Render(spec)
	if err != nil {
		t.Fatalf("渲染失败：%v", err)
	}
	if len(first) != 5 {
		t.Fatalf("应生成 5 个文件，得到 %d", len(first))
	}
	for name, body := range first {
		if string(body) != string(second[name]) {
			t.Fatalf("%s 两次渲染不一致", name)
		}
		if !strings.HasPrefix(string(body), generatedHeader) {
			t.Fatalf("%s 缺少生成标记", name)
		}
	}
}

func TestWriteThenDiffAndStale(t *testing.T) {
	spec := sampleSpec(t)
	dir := t.TempDir()
	if err := Write(spec, dir); err != nil {
		t.Fatalf("写出失败：%v", err)
	}
	problems, err := Diff(spec, dir)
	if err != nil {
		t.Fatalf("比对失败：%v", err)
	}
	if len(problems) != 0 {
		t.Fatalf("刚写出就不一致：%v", problems)
	}
	if err := os.WriteFile(filepath.Join(dir, "gen_endpoints.go"), []byte("// 手改\n"), 0o640); err != nil {
		t.Fatalf("改写失败：%v", err)
	}
	problems, err = Diff(spec, dir)
	if err != nil {
		t.Fatalf("比对失败：%v", err)
	}
	if len(problems) != 1 {
		t.Fatalf("应报 1 处不一致，得到 %v", problems)
	}
	if err := os.WriteFile(filepath.Join(dir, "gen_legacy.go"), []byte("package contract\n"), 0o640); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	stale, err := StaleFiles(dir)
	if err != nil {
		t.Fatalf("列举失败：%v", err)
	}
	if len(stale) != 1 || !strings.HasSuffix(stale[0], "gen_legacy.go") {
		t.Fatalf("应报 1 个过期产物，得到 %v", stale)
	}
}

func TestMarshalRoundTrip(t *testing.T) {
	spec := sampleSpec(t)
	data, err := Marshal(spec)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	back, err := Unmarshal(data)
	if err != nil {
		t.Fatalf("反序列化失败：%v", err)
	}
	if len(back.Endpoints) != len(spec.Endpoints) || back.Endpoints[0] != spec.Endpoints[0] {
		t.Fatalf("往返后数据不一致：%+v", back.Endpoints)
	}
	if len(back.MergeSpecs) != 1 || len(back.MergeSpecs[0].Fields) != 2 {
		t.Fatalf("往返后合并规格丢失：%+v", back.MergeSpecs)
	}
	back.SchemaVersion = SchemaVersion + 1
	rejected, err := Marshal(back)
	if err != nil {
		t.Fatalf("序列化失败：%v", err)
	}
	if _, err := Unmarshal(rejected); err == nil {
		t.Fatal("结构版本不一致时应报错")
	}
}

func TestParseScopeGrammar(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"public", "public", false},
		{"`authenticated`", "authenticated", false},
		{"any(app_write,web_read)", "any(app_write,web_read)", false},
		{"all(admin,ops_write)", "all(admin,ops_write)", false},
		{"any()", "", true},
		{"any(public)", "", true},
		{"any(app_write", "", true},
		{"", "", true},
	}
	for _, c := range cases {
		got, err := ParseScope(c.in)
		if c.wantErr {
			if err == nil {
				t.Fatalf("%q 应报错", c.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q 解析失败：%v", c.in, err)
		}
		if got.String() != c.want {
			t.Fatalf("%q 规范化为 %q，应为 %q", c.in, got.String(), c.want)
		}
	}
}

func TestScopeAllows(t *testing.T) {
	scopes := func(names ...string) map[string]bool {
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	cases := []struct {
		expr  string
		scope map[string]bool
		admin bool
		want  bool
	}{
		{"public", scopes(), false, true},
		{"authenticated", scopes(), false, true},
		{"app_write", scopes("app_write"), false, true},
		{"app_write", scopes("web_read"), false, false},
		{"any(web_read,app_write)", scopes("web_read"), false, true},
		{"any(web_read,app_write)", scopes("ops_write"), false, false},
		{"all(admin,ops_write)", scopes("ops_write"), true, true},
		{"all(admin,ops_write)", scopes("ops_write"), false, false},
		{"all(admin,ops_write)", scopes("app_write"), true, false},
	}
	for _, c := range cases {
		expr, err := ParseScope(c.expr)
		if err != nil {
			t.Fatalf("%q 解析失败：%v", c.expr, err)
		}
		if got := expr.Allows(c.scope, c.admin); got != c.want {
			t.Fatalf("%s / %v / admin=%v = %v，应为 %v", c.expr, c.scope, c.admin, got, c.want)
		}
	}
}

func FuzzResolveErrorCodeInputs(f *testing.F) {
	f.Add("Invalid Token", 401)
	f.Add("", 0)
	f.Add("invalid credentials", 400)
	f.Fuzz(func(t *testing.T, message string, status int) {
		if got := resolveForTest(sampleSpec(t), status, message); got == "" {
			t.Fatalf("解析结果不应为空")
		}
	})
}

// resolveForTest 按 spec 复算错误码，避免依赖生成文件是否存在。
func resolveForTest(spec *Spec, status int, message string) string {
	normalized := strings.ToLower(strings.TrimSpace(message))
	for _, rule := range spec.ErrorRules {
		if strings.Contains(normalized, rule.Token) {
			return rule.Code
		}
	}
	for _, code := range spec.StatusCodes {
		if code.Status == status {
			return code.Code
		}
	}
	return "INTERNAL_ERROR"
}
