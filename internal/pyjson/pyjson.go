// Package pyjson 实现与 CPython 3.13 json.dumps 字节兼容的 JSON 编码器。
//
// 目标：凡由 Python 写入、字节被 checksum/size/ETL 或文件交付的 JSON，
// 在 Go 侧都经由本包输出，避免各包自写“近似 Python JSON”实现各偏一处。
//
// 与 encoding/json 的关键差异：
//   - 默认分隔符是 ", " 与 ": "（不是紧凑的 "," 与 ":"）；
//   - 浮点按 Python repr(float)：整数值保留 ".0"、最短往返、指数阈值 -4/16；
//   - 不转义 HTML 字符 < > &，不转义 U+2028/U+2029；
//   - 支持 Python 非标准常量 NaN/Infinity/-Infinity（AllowNaN）；
//   - 支持保持键插入序的 Object（Go map 没有插入序）；
//   - 输出没有末尾换行；Marshal/Dumps/Encoder.Encode 都不追加 '\n'（encoding/json.Encoder 会追加）。
//
// 调用方需要 Python 默认行为时用 Dumps（ensure_ascii=True、allow_nan=True）；
// 落库点通常需要 Options{SortKeys: ..., EnsureASCII: false, AllowNaN: true}。
//
// 已知编码边界差异（比对 allowlist 的 diff_type=encoder_limitation）：
// 孤立代理项转义拒绝（Python 保留）、整数位数限制（Python 3.11+ 默认 4300 位）、
// indent<=0 无法表达 indent=0、空 Separators 哨兵无法表达空分隔符、嵌套深度上限
// 10000 vs Python 递归界、Raw 不调用自定义 json.Marshaler 及 time.Time 项目扩展。
// 若上游/客户端出现对应输入，按 allowlist 的适用条件决定是否需要补齐；不宣称任意输入完全等价。
package pyjson

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 编码/解码错误哨兵。调用方可用 errors.Is 判断类别。
var (
	// ErrNaN 表示 AllowNaN=false 时遇到 NaN/Infinity/-Infinity（对应 Python 的 ValueError）。
	ErrNaN = errors.New("pyjson: out of range float values are not JSON compliant (allow_nan=false)")
	// ErrInvalidUTF8 表示字符串或对象键含非法 UTF-8 字节（Python 读取时抛 UnicodeDecodeError）。
	ErrInvalidUTF8 = errors.New("pyjson: invalid UTF-8 string")
	// ErrUnsupportedType 表示值类型无法映射为 JSON（函数、chan、complex、结构体里非法的 ,string 等）。
	ErrUnsupportedType = errors.New("pyjson: unsupported type")
	// ErrUnsupportedMapKey 表示 map 的键类型不是字符串类。
	ErrUnsupportedMapKey = errors.New("pyjson: unsupported map key type")
	// ErrCircularReference 表示值图中存在环（对应 Python 的 ValueError: Circular reference detected）。
	ErrCircularReference = errors.New("pyjson: circular reference detected")
	// ErrInvalidJSON 表示输入或 Raw/json.Number 不是合法 JSON。
	ErrInvalidJSON = errors.New("pyjson: invalid JSON")
	// ErrMaxDepth 表示嵌套层数超过 maxDepth（编码与解码共用上限）。
	ErrMaxDepth = errors.New("pyjson: maximum nesting depth exceeded")
)

// maxDepth 与 encoding/json 的嵌套上限一致；同时防止恶意输入耗尽栈。
const maxDepth = 10000

// Options 控制 Python json.dumps 兼容编码。
//
// 零值不是 Python 的默认值：零值对应 ensure_ascii=False、allow_nan=False、
// indent=None、sort_keys=False、separators=None。Python 默认值（ensure_ascii=True、
// allow_nan=True）由 DefaultOptions 返回，也是 Dumps/DumpsIndent 使用的配置。
type Options struct {
	// SortKeys 对应 sort_keys：对象键按 Unicode 码点升序输出（逐层生效）。
	SortKeys bool
	// EnsureASCII 对应 ensure_ascii：true 时非 ASCII（含 U+007F）全部转义为
	// \uXXXX，码点大于 U+FFFF 的输出 UTF-16 代理对；false 时原样输出 UTF-8。
	EnsureASCII bool
	// Indent 对应 indent=N（每层 N 个空格、逐项换行）。Indent<=0 表示 indent=None
	// （单行、不插入空白）。空对象/空数组始终是 {} 与 []，不换行。
	Indent int
	// Separators 对应 separators=(item_separator, key_separator)。某个元素为空串时
	// 该位置回落到 Python 默认：无缩进时 (", ", ": ")，有缩进时 (",", ": ")。
	// 缩进模式下显式指定分隔符会按 Python 的行为在换行前保留分隔符里的空格。
	Separators [2]string
	// AllowNaN 对应 allow_nan：true 时输出 NaN / Infinity / -Infinity；false 时
	// 遇到这些值返回 ErrNaN（对应 Python 的 ValueError）。
	AllowNaN bool
}

// DefaultOptions 返回 Python 3.13 json.dumps 的默认选项：
// ensure_ascii=True、allow_nan=True、indent=None、separators=None、sort_keys=False。
func DefaultOptions() Options {
	return Options{EnsureASCII: true, AllowNaN: true}
}

// Marshal 按 opts 把 v 编码为 Python json.dumps 兼容字节；不追加末尾换行。
//
// 支持的值：
//   - nil、bool、string、有符号/无符号整数（int8..int64、uint..uint64、uintptr）；
//   - float32/float64（按 Python repr(float) 输出；float32 先提升为 float64）；
//   - json.Number（等价于 json.loads(token) 后再 dumps：1e3→1000.0、-0→0）；
//   - *big.Int / big.Int（任意精度整数原样十进制输出）；
//   - Object（保持键插入序，重复键按 Python dict 规则去重：首次位置、末次值）；
//   - Raw / json.RawMessage（原样输出的预编码 JSON，见 Raw 文档）；
//   - time.Time（输出 Python str(datetime) 文本，如 "2006-01-02 15:04:05+00:00"，
//     是沿用 internal/write/canonical.go 的项目扩展，Python 默认 dumps 并不接受 datetime）；
//   - slice/array（[]byte 也按整数数组输出，不做 base64；nil slice 输出 null，空 slice 输出 []）；
//   - map（键类型须为字符串类；nil map 输出 {}；Go map 无插入序，一律按键升序输出，
//     需要 Python 插入序时用 Object 或 DecodeOrdered 的结果）；
//   - struct（按 encoding/json 的 json tag 语义：导出字段、字段声明顺序、json:"name"、
//     json:"-"、omitempty、omitzero、string，匿名字段（含 *struct）展平并按
//     encoding/json 的深度/显式 tag 规则消解同名冲突）；
//   - 指向上述类型的指针/接口（nil → null）。
func Marshal(v any, opts Options) ([]byte, error) {
	return Append(nil, v, opts)
}

// Append 按 opts 编码 v 并追加到 dst 末尾，返回追加后的切片；输出与 Marshal
// 逐字节一致。编码失败时返回 nil 与错误，此时 dst 原有元素的长度不变。
func Append(dst []byte, v any, opts Options) ([]byte, error) {
	e := newEncoderState(opts)
	b := &encodeSink{buf: dst}
	if err := e.encodeValue(b, v, 0); err != nil {
		return nil, err
	}
	return b.buf, nil
}

// EncodeString 按 opts 编码 v 并返回字符串，字节内容与 Marshal 逐字节一致。
// 输出由 strings.Builder 直接持有并零复制转成 string，适合调用方只需要 JSON
// 字符串、又不想承担 Marshal 后 []byte 到 string 整份复制的场景。
func EncodeString(v any, opts Options) (string, error) {
	var sb strings.Builder
	if err := Write(&sb, v, opts); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// encodeWriteBufferSize 是流式编码写入 io.Writer 时的缓冲大小：摊薄小片段写入
// 次数，同时保持单次编码的额外内存有界。
const encodeWriteBufferSize = 32 << 10

// Write 按 opts 将 v 流式编码到 w，输出与 Marshal 逐字节一致且不追加末尾换行。
// 编码错误或写入错误都会返回；流式输出可能在失败前已向 w 写出前缀。
func Write(w io.Writer, v any, opts Options) error {
	e := newEncoderState(opts)
	bw := bufio.NewWriterSize(w, encodeWriteBufferSize)
	b := &encodeSink{bw: bw}
	if err := e.encodeValue(b, v, 0); err != nil {
		return err
	}
	if b.err != nil {
		return b.err
	}
	return bw.Flush()
}

// Dumps 等价于 Python json.dumps(v)：使用 DefaultOptions()。
func Dumps(v any) ([]byte, error) {
	return Marshal(v, DefaultOptions())
}

// DumpsIndent 等价于 Python json.dumps(v, indent=indent)：ensure_ascii=True、
// allow_nan=True、不排序；indent<=0 时等价于 Dumps。
func DumpsIndent(v any, indent int) ([]byte, error) {
	opts := DefaultOptions()
	opts.Indent = indent
	return Marshal(v, opts)
}

// Encoder 把 Python 兼容 JSON 写入 io.Writer。
type Encoder struct {
	w    io.Writer
	opts Options
}

// NewEncoder 创建使用 opts 的编码器。
func NewEncoder(w io.Writer, opts Options) *Encoder {
	return &Encoder{w: w, opts: opts}
}

// Encode 把一个值编码写入底层 Writer；与 Python json.dumps 一致，不追加任何
// 末尾换行。需要换行（如 JSONL/哈希约定要求）由调用方自行写入。
func (e *Encoder) Encode(v any) error {
	b, err := Marshal(v, e.opts)
	if err != nil {
		return err
	}
	_, err = e.w.Write(b)
	return err
}

// DecodeUseNumber 严格解码单个 JSON 值并保留 json.Number 词法类型。
// 拒绝尾随数据；供参数解析、持久 JSON 列与指纹输入共用，避免整数经
// float64 往返后变成 .0。
func DecodeUseNumber(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("invalid JSON: trailing data")
		}
		return err
	}
	return nil
}

// Raw 是已按 Python 兼容语义编码好的 JSON 片段：Marshal 只校验其为一个完整
// 合法 JSON 值（允许 Python 的 NaN/Infinity 常量），随后原样输出（去掉首尾
// JSON 空白）。SortKeys、EnsureASCII、Indent、AllowNaN 不作用于 Raw 内部；
// Raw 为空或 nil 时输出 null。
type Raw []byte

// encoder 是一次编码的状态；不可跨 goroutine 复用。
type encoder struct {
	opts    Options
	itemSep string
	keySep  string
	seen    map[visit]struct{}
}

// encodeSink 是编码器的输出目标：buf 非 nil 时追加到切片，bw 非 nil 时写入
// 带缓冲的 Writer。写入错误保存在 err 中，后续写入成为空操作，由编码入口返回。
type encodeSink struct {
	buf []byte
	bw  *bufio.Writer
	err error
}

// writeString 将字符串写入当前输出目标。
func (b *encodeSink) writeString(s string) {
	if b.err != nil {
		return
	}
	if b.bw != nil {
		_, b.err = b.bw.WriteString(s)
		return
	}
	b.buf = append(b.buf, s...)
}

// writeByte 将单字节写入当前输出目标。
func (b *encodeSink) writeByte(c byte) {
	if b.err != nil {
		return
	}
	if b.bw != nil {
		b.err = b.bw.WriteByte(c)
		return
	}
	b.buf = append(b.buf, c)
}

// writeBytes 将字节切片写入当前输出目标。
func (b *encodeSink) writeBytes(p []byte) {
	if b.err != nil {
		return
	}
	if b.bw != nil {
		_, b.err = b.bw.Write(p)
		return
	}
	b.buf = append(b.buf, p...)
}

// visit 标识当前递归路径上的容器，用于检测环。
type visit struct {
	ptr uintptr
	len int
	typ reflect.Type
}

func newEncoderState(opts Options) *encoder {
	e := &encoder{opts: opts, seen: make(map[visit]struct{})}
	indented := opts.Indent > 0
	switch {
	case opts.Separators[0] != "":
		e.itemSep = opts.Separators[0]
	case indented:
		e.itemSep = ","
	default:
		e.itemSep = ", "
	}
	if opts.Separators[1] != "" {
		e.keySep = opts.Separators[1]
	} else {
		e.keySep = ": "
	}
	return e
}

func (e *encoder) encodeValue(b *encodeSink, v any, depth int) error {
	if b.err != nil {
		return b.err
	}
	switch x := v.(type) {
	case nil:
		b.writeString("null")
		return nil
	case bool:
		if x {
			b.writeString("true")
		} else {
			b.writeString("false")
		}
		return nil
	case string:
		return writeJSONString(b, x, e.opts.EnsureASCII)
	case json.Number:
		return e.encodeNumberToken(b, string(x))
	case float64:
		return e.encodeFloat(b, x)
	case float32:
		return e.encodeFloat(b, float64(x))
	case int:
		b.writeString(strconv.Itoa(x))
		return nil
	case int8:
		b.writeString(strconv.FormatInt(int64(x), 10))
		return nil
	case int16:
		b.writeString(strconv.FormatInt(int64(x), 10))
		return nil
	case int32:
		b.writeString(strconv.FormatInt(int64(x), 10))
		return nil
	case int64:
		b.writeString(strconv.FormatInt(x, 10))
		return nil
	case uint:
		b.writeString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint8:
		b.writeString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint16:
		b.writeString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint32:
		b.writeString(strconv.FormatUint(uint64(x), 10))
		return nil
	case uint64:
		b.writeString(strconv.FormatUint(x, 10))
		return nil
	case uintptr:
		b.writeString(strconv.FormatUint(uint64(x), 10))
		return nil
	case *big.Int:
		if x == nil {
			b.writeString("null")
			return nil
		}
		b.writeString(x.String())
		return nil
	case big.Int:
		b.writeString(x.String())
		return nil
	case Object:
		return e.encodeObject(b, x, depth)
	case Raw:
		return e.encodeRaw(b, x)
	case json.RawMessage:
		return e.encodeRaw(b, Raw(x))
	case time.Time:
		return writeJSONString(b, pythonStrTime(x), e.opts.EnsureASCII)
	}
	return e.encodeReflect(b, reflect.ValueOf(v), depth)
}

// encodeFloat 按 AllowNaN 校验后输出 Python repr(float)。
func (e *encoder) encodeFloat(b *encodeSink, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		if !e.opts.AllowNaN {
			return fmt.Errorf("%w: %v", ErrNaN, f)
		}
	}
	b.writeString(formatPythonFloat(f))
	return nil
}

// encodeNumberToken 把 JSON 数字/常量词法规范化为 Python json.loads 后再 dumps 的形态。
func (e *encoder) encodeNumberToken(b *encodeSink, tok string) error {
	tok = strings.Trim(tok, " \t\r\n")
	switch tok {
	case "NaN":
		return e.encodeFloat(b, math.NaN())
	case "Infinity":
		return e.encodeFloat(b, math.Inf(1))
	case "-Infinity":
		return e.encodeFloat(b, math.Inf(-1))
	}
	isFloat, ok := classifyJSONNumber(tok)
	if !ok {
		return fmt.Errorf("%w: invalid number token %q", ErrInvalidJSON, tok)
	}
	if !isFloat {
		z, ok := new(big.Int).SetString(tok, 10)
		if !ok {
			return fmt.Errorf("%w: invalid number token %q", ErrInvalidJSON, tok)
		}
		b.writeString(z.String())
		return nil
	}
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil && !isRangeErr(err) {
		return fmt.Errorf("%w: invalid number token %q", ErrInvalidJSON, tok)
	}
	if f == 0 && strings.HasPrefix(tok, "-") {
		f = math.Copysign(0, -1)
	}
	return e.encodeFloat(b, f)
}

func (e *encoder) encodeRaw(b *encodeSink, raw Raw) error {
	trimmed := bytes.Trim([]byte(raw), " \t\r\n")
	if len(trimmed) == 0 {
		b.writeString("null")
		return nil
	}
	decoded, err := DecodeOrdered(trimmed)
	if err != nil {
		return fmt.Errorf("pyjson: invalid raw JSON: %w", err)
	}
	if !e.opts.AllowNaN && containsNonFinite(decoded) {
		return fmt.Errorf("%w: raw JSON", ErrNaN)
	}
	b.writeBytes(trimmed)
	return nil
}

// containsNonFinite 用于让 Raw 在 AllowNaN=false 时也遵守 allow_nan 约束。
func containsNonFinite(v any) bool {
	switch x := v.(type) {
	case float64:
		return math.IsNaN(x) || math.IsInf(x, 0)
	case []any:
		if slices.ContainsFunc(x, containsNonFinite) {
			return true
		}
	case Object:
		for _, m := range x {
			if containsNonFinite(m.Value) {
				return true
			}
		}
	}
	return false
}

// encodeObject 输出保持插入序的对象；重复键按 Python dict 语义合并。
func (e *encoder) encodeObject(b *encodeSink, o Object, depth int) error {
	if len(o) == 0 {
		b.writeString("{}")
		return nil
	}
	members := make([]objMember, 0, len(o))
	index := make(map[string]int, len(o))
	for _, m := range o {
		if i, ok := index[m.Key]; ok {
			members[i].val = reflect.ValueOf(m.Value)
			continue
		}
		index[m.Key] = len(members)
		members = append(members, objMember{key: m.Key, val: reflect.ValueOf(m.Value)})
	}
	return e.encodeObjectMembers(b, members, depth)
}

type objMember struct {
	key string
	val reflect.Value // 无效 Value 表示 JSON null
}

// encodeObjectMembers 写对象成员。members 会被就地排序（SortKeys 时）。
// 调用方（Object/map）保证键唯一；structFields 已做冲突消解。
func (e *encoder) encodeObjectMembers(b *encodeSink, members []objMember, depth int) error {
	if e.opts.SortKeys && len(members) > 1 {
		// 合法 UTF-8 下 Go 的字节序与 Unicode 码点序一致（sort_keys 的语义）。
		sort.SliceStable(members, func(i, j int) bool { return members[i].key < members[j].key })
	}
	indented := e.opts.Indent > 0
	b.writeByte('{')
	for i := range members {
		if i > 0 {
			b.writeString(e.itemSep)
		}
		if indented {
			b.writeByte('\n')
			writeIndent(b, e.opts.Indent*(depth+1))
		}
		if err := writeJSONString(b, members[i].key, e.opts.EnsureASCII); err != nil {
			return fmt.Errorf("pyjson: object key: %w", err)
		}
		b.writeString(e.keySep)
		if err := e.encodeReflect(b, members[i].val, depth+1); err != nil {
			return err
		}
	}
	if indented {
		b.writeByte('\n')
		writeIndent(b, e.opts.Indent*depth)
	}
	b.writeByte('}')
	return b.err
}

func writeIndent(b *encodeSink, n int) {
	for range n {
		b.writeByte(' ')
	}
}

// push 记录当前递归路径上的指针/容器；返回键与是否已记录。
func (e *encoder) push(rv reflect.Value) (visit, bool, error) {
	var key visit
	kind := rv.Kind()
	switch kind {
	case reflect.Pointer:
		if rv.IsNil() {
			return key, false, nil
		}
		key = visit{ptr: rv.Pointer(), typ: rv.Type()}
	case reflect.Map:
		if rv.IsNil() {
			return key, false, nil
		}
		key = visit{ptr: rv.Pointer(), typ: rv.Type()}
	case reflect.Slice:
		if rv.IsNil() || rv.Len() == 0 {
			return key, false, nil
		}
		key = visit{ptr: rv.Pointer(), len: rv.Len(), typ: rv.Type()}
	case reflect.Invalid, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128, reflect.Array,
		reflect.Chan, reflect.Func, reflect.Interface, reflect.String, reflect.Struct, reflect.UnsafePointer:
		return key, false, nil
	default:
		return key, false, nil
	}
	if _, ok := e.seen[key]; ok {
		return key, false, ErrCircularReference
	}
	e.seen[key] = struct{}{}
	return key, true, nil
}

func (e *encoder) pop(key visit, pushed bool) {
	if pushed {
		delete(e.seen, key)
	}
}

// pythonStrTime 复刻 Python str(datetime)（UTC）文本，沿用 internal/write/canonical.go 的规则。
func pythonStrTime(t time.Time) string {
	u := t.UTC()
	if u.Nanosecond()/1000 == 0 {
		return u.Format("2006-01-02 15:04:05+00:00")
	}
	return u.Format("2006-01-02 15:04:05.000000+00:00")
}
