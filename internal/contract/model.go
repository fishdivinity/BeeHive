package contract

// SchemaVersion 是 spec.json 的结构版本。结构变更时递增，让旧 spec 直接报错，
// 而不是被静默误读。
const SchemaVersion = 2

// Spec 是契约的中间规格，也是生成代码的唯一输入。
//
// 只收录"当下有消费者的"契约片段：每次新增一类表，都在同一提交里加上它的消费者，
// 避免生成一堆没人读的常量。
type Spec struct {
	SchemaVersion int          `json:"schema_version"`
	Endpoints     []Endpoint   `json:"endpoints"`
	ErrorRules    []ErrorRule  `json:"error_rules"`
	StatusCodes   []StatusCode `json:"status_codes"`
	ConfigKeys    []ConfigKey  `json:"config_keys"`
	Breakages     []Breakage   `json:"client_breakages"`
	MergeSpecs    []MergeSpec  `json:"merge_specs"`
}

// Endpoint 是一条 HTTP 线协议记录。
//
// Method、Path 与 Scope 逐字对齐契约；Query 单独存放，因为契约里的路径可能带查询串。
// RequestSchema/ResponseSchema 保留上游的模型名，供后续产出 OpenAPI 使用。
type Endpoint struct {
	ID             string `json:"id"`
	Method         string `json:"method"`
	Path           string `json:"path"`
	Query          string `json:"query,omitempty"`
	Scope          string `json:"scope"`
	Level          string `json:"level,omitempty"`
	RequestSchema  string `json:"request_schema,omitempty"`
	ResponseSchema string `json:"response_schema,omitempty"`
	Summary        string `json:"summary,omitempty"`
}

// ErrorRule 把响应 message 的子串映射成 error.code。
// 切片下标即匹配顺序：先命中先赢，所以没有单独的顺序字段。
type ErrorRule struct {
	Token string `json:"token"`
	Code  string `json:"code"`
}

// StatusCode 是规则表未命中时按 HTTP 状态码的默认映射。
type StatusCode struct {
	Status int    `json:"status"`
	Code   string `json:"code"`
}

// ConfigKey 是一个环境变量：字段名、env 名、默认值与推导出的 Go 类型。
// Note 是默认值后面的补充说明（单位、生效范围），不是值的一部分。
type ConfigKey struct {
	Field   string `json:"field"`
	Env     string `json:"env"`
	Default string `json:"default"`
	Note    string `json:"note,omitempty"`
	GoType  string `json:"gotype"`
}

// Breakage 是一条"服务端这样做就会打断客户端"的行为，按危害排序。
// 每一项都必须有对应的契约测试，登记在 testkit 的义务表里。
type Breakage struct {
	N           int    `json:"n"`
	Behavior    string `json:"behavior"`
	Consequence string `json:"consequence"`
}

// MergeSpec 是一种实体的增量 push 合并规格：payload 里值为 null 或缺失的键，
// 用投影表里现有行的旧值补齐。
//
// Scope 是同步通道（user / ledger），不是鉴权 scope；Table 是投影表名。
// Fields 按落列顺序排列。
type MergeSpec struct {
	Entity string       `json:"entity"`
	Scope  string       `json:"scope"`
	Table  string       `json:"table"`
	Fields []MergeField `json:"fields"`
}

// MergeField 是一个字段的落列规则。Transform 描述现有列值怎么回读到 payload
// 空间：空 = 原样，iso = 时间列转 ISO 字符串，json = JSON 文本解析成数组/对象。
// payload 侧的值不做转换，upsert 按 loose 规则落列。
type MergeField struct {
	Key       string `json:"key"`
	Column    string `json:"column"`
	Transform string `json:"transform,omitempty"`
}
