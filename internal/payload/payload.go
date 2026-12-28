package payload

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/fishdivinity/beehive/internal/pyjson"
)

// Mode 是载荷的编码模式。
type Mode string

// ModePlaintext 表示载荷是明文 JSON，也是当前唯一实现的模式。
const ModePlaintext Mode = "plaintext"

// EnvelopeVersion 是当前信封版本常量；线上与库里的载荷没有额外信封头。
const EnvelopeVersion = 1

var (
	// ErrMalformed 表示载荷不是合法的 JSON 对象或无法序列化。
	ErrMalformed = errors.New("malformed payload")
	// ErrUnsupportedMode 表示编解码器不认识的载荷模式。
	ErrUnsupportedMode = errors.New("unsupported payload mode")
	// ErrUnsupportedVersion 表示编解码器不认识的载荷信封版本。
	ErrUnsupportedVersion = errors.New("unsupported payload envelope version")
)

// Info 是载荷模式与信封版本的组合，用于启动诊断与边界观测。
type Info struct {
	Mode            Mode
	EnvelopeVersion int
}

// CurrentInfo 返回当前二进制写出的载荷格式。
func CurrentInfo() Info {
	return Info{Mode: ModePlaintext, EnvelopeVersion: EnvelopeVersion}
}

// View 是解码后的业务字段视图及其来源格式。
type View struct {
	info   Info
	fields map[string]any
}

// Info 返回该视图来自（或将要写入）的信封格式。
func (v View) Info() Info { return v.info }

// Mode 返回该视图的载荷模式。
func (v View) Mode() Mode { return v.info.Mode }

// EnvelopeVersion 返回该视图的信封版本。
func (v View) EnvelopeVersion() int { return v.info.EnvelopeVersion }

// Fields 返回业务字段视图；Decode 返回的 map 归调用方所有，可直接修改。
func (v View) Fields() map[string]any { return v.fields }

// Codec 是载荷字节与业务视图之间的唯一转换接口。
type Codec interface {
	Info() Info
	// Decode 把存储或线格式的载荷字节解码成业务视图；返回的字段 map 必须归调用方所有，
	// 不同调用之间不得共享同一可变 map。
	Decode(raw []byte) (View, error)
	// Encode 把业务视图编码成存储或线格式的载荷字节。
	Encode(view View) ([]byte, error)
	// FromFields 包装传输层已经解码成 JSON 对象的字段。
	//
	// 请求体在到达本边界前已由 HTTP 层解码；需要不同编码时替换这条入口，
	// 不在业务代码里另开解析入口。
	FromFields(fields map[string]any) (View, error)
}

// PlaintextCodec 是明文恒等编解码器。
type PlaintextCodec struct{}

var identity Codec = &PlaintextCodec{}

// Identity 返回共享的明文恒等编解码器；它是无状态且并发安全的。
func Identity() Codec { return identity }

// NewPlaintext 返回明文恒等编解码器。
func NewPlaintext() *PlaintextCodec { return &PlaintextCodec{} }

// Info 实现 Codec。
func (*PlaintextCodec) Info() Info { return CurrentInfo() }

// Decode 实现 Codec：空载荷视为空对象，其余按 JSON 对象解码并保留数字词法。
func (*PlaintextCodec) Decode(raw []byte) (View, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return View{info: CurrentInfo(), fields: map[string]any{}}, nil
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return View{}, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return View{info: CurrentInfo(), fields: out}, nil
}

// Encode 实现 Codec：nil 字段视为空对象，输出 pyjson.Dumps 字节。
func (*PlaintextCodec) Encode(view View) ([]byte, error) {
	if view.info.Mode != "" && view.info.Mode != ModePlaintext {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedMode, view.info.Mode)
	}
	if view.info.EnvelopeVersion != 0 && view.info.EnvelopeVersion != EnvelopeVersion {
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedVersion, view.info.EnvelopeVersion)
	}
	fields := view.fields
	if fields == nil {
		fields = map[string]any{}
	}
	raw, err := pyjson.Dumps(fields)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return raw, nil
}

// FromFields 实现 Codec：nil 字段视为空对象，不复制调用方传入的 map。
func (*PlaintextCodec) FromFields(fields map[string]any) (View, error) {
	if fields == nil {
		fields = map[string]any{}
	}
	return View{info: CurrentInfo(), fields: fields}, nil
}

// DecodeStrictObject 按严格单值 JSON 语义解码对象：拒绝尾随数据与空输入，
// 供要求严格整段输入的读取/名称回退入口使用。合法对象得到与 Decode 相同的视图。
func (c *PlaintextCodec) DecodeStrictObject(raw []byte) (View, error) {
	if !validSingleJSON(raw) {
		return View{}, fmt.Errorf("%w: invalid JSON", ErrMalformed)
	}
	return c.Decode(raw)
}

// DecodeValue 按严格单值 JSON 语义解码成通用值：保留 null、数组等通用 JSON 形状，
// 数字保留 json.Number；空输入、非法 JSON、尾随数据均返回 ErrMalformed。
func (*PlaintextCodec) DecodeValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("%w: trailing data", ErrMalformed)
		}
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	return out, nil
}

// DecodeStrictObject 通过 codec 的严格对象解码能力解码；codec 未提供该能力时退回 Decode。
// 读取与名称回退入口需要严格的整段输入语义；同步入口继续使用 Decode 的宽松解码。
func DecodeStrictObject(codec Codec, raw []byte) (View, error) {
	if strict, ok := codec.(interface {
		DecodeStrictObject([]byte) (View, error)
	}); ok {
		return strict.DecodeStrictObject(raw)
	}
	return codec.Decode(raw)
}

// DecodeValue 通过 codec 的通用值解码能力解码；codec 未提供该能力时返回对象字段视图。
func DecodeValue(codec Codec, raw []byte) (any, error) {
	if values, ok := codec.(interface {
		DecodeValue([]byte) (any, error)
	}); ok {
		return values.DecodeValue(raw)
	}
	view, err := codec.Decode(raw)
	if err != nil {
		return nil, err
	}
	return view.Fields(), nil
}

func validSingleJSON(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var value any
	if err := dec.Decode(&value); err != nil {
		return false
	}
	var extra any
	return dec.Decode(&extra) == io.EOF
}

// EncodeFields 用恒等编解码器编码服务端构造的字段。
//
// 用于所有写入方最终都汇聚到的唯一编码出口；调用方不再直接调用 pyjson。
func EncodeFields(fields map[string]any) ([]byte, error) {
	view, err := identity.FromFields(fields)
	if err != nil {
		return nil, err
	}
	return identity.Encode(view)
}
