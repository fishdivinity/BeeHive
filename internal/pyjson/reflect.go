package pyjson

import (
	"encoding/json"
	"fmt"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	timeType           = reflect.TypeFor[time.Time]()
	bigIntType         = reflect.TypeFor[big.Int]()
	jsonNumberType     = reflect.TypeFor[json.Number]()
	rawType            = reflect.TypeFor[Raw]()
	jsonRawMessageType = reflect.TypeFor[json.RawMessage]()
	objectType         = reflect.TypeFor[Object]()
)

// encodeReflect 处理经反射得到的任意值：命名标量类型、指针/接口、slice/array、
// map、struct，以及嵌套在容器里的 time.Time/big.Int/json.Number/Raw。
func (e *encoder) encodeReflect(b *encodeSink, rv reflect.Value, depth int) error {
	if b.err != nil {
		return b.err
	}
	if !rv.IsValid() {
		b.writeString("null")
		return nil
	}
	if depth > maxDepth {
		return ErrMaxDepth
	}
	// 嵌套在容器/结构体字段里的特殊类型不能在 encodeValue 的类型 switch 命中。
	switch rv.Type() {
	case timeType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		return writeJSONString(b, pythonStrTime(rv.Interface().(time.Time)), e.opts.EnsureASCII)
	case bigIntType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		z := rv.Interface().(big.Int)
		b.writeString(z.String())
		return nil
	case jsonNumberType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		return e.encodeNumberToken(b, string(rv.Interface().(json.Number)))
	case rawType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		return e.encodeRaw(b, Raw(rv.Interface().(Raw)))
	case jsonRawMessageType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		return e.encodeRaw(b, Raw(rv.Interface().(json.RawMessage)))
	case objectType:
		if !rv.CanInterface() {
			return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
		}
		return e.encodeObject(b, rv.Interface().(Object), depth)
	}
	switch rv.Kind() {
	case reflect.Interface:
		if rv.IsNil() {
			b.writeString("null")
			return nil
		}
		return e.encodeReflect(b, rv.Elem(), depth)
	case reflect.Pointer:
		if rv.IsNil() {
			b.writeString("null")
			return nil
		}
		key, pushed, err := e.push(rv)
		if err != nil {
			return err
		}
		err = e.encodeReflect(b, rv.Elem(), depth)
		e.pop(key, pushed)
		return err
	case reflect.Bool:
		if rv.Bool() {
			b.writeString("true")
		} else {
			b.writeString("false")
		}
		return nil
	case reflect.String:
		return writeJSONString(b, rv.String(), e.opts.EnsureASCII)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b.writeString(strconv.FormatInt(rv.Int(), 10))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		b.writeString(strconv.FormatUint(rv.Uint(), 10))
		return nil
	case reflect.Float32:
		// Python 只有 64 位 float；float32 先提升再按 float64 repr 输出。
		return e.encodeFloat(b, float64(float32(rv.Float())))
	case reflect.Float64:
		return e.encodeFloat(b, rv.Float())
	case reflect.Slice:
		if rv.IsNil() {
			b.writeString("null")
			return nil
		}
		return e.encodeArray(b, rv, depth)
	case reflect.Array:
		return e.encodeArray(b, rv, depth)
	case reflect.Map:
		return e.encodeMap(b, rv, depth)
	case reflect.Struct:
		return e.encodeStruct(b, rv, depth)
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedType, rv.Type())
	}
}

func (e *encoder) encodeArray(b *encodeSink, rv reflect.Value, depth int) error {
	n := rv.Len()
	if n == 0 {
		b.writeString("[]")
		return nil
	}
	key, pushed, err := e.push(rv)
	if err != nil {
		return err
	}
	defer e.pop(key, pushed)
	indented := e.opts.Indent > 0
	b.writeByte('[')
	for i := range n {
		if i > 0 {
			b.writeString(e.itemSep)
		}
		if indented {
			b.writeByte('\n')
			writeIndent(b, e.opts.Indent*(depth+1))
		}
		if err := e.encodeReflect(b, rv.Index(i), depth+1); err != nil {
			return err
		}
	}
	if indented {
		b.writeByte('\n')
		writeIndent(b, e.opts.Indent*depth)
	}
	b.writeByte(']')
	return b.err
}

func (e *encoder) encodeMap(b *encodeSink, rv reflect.Value, depth int) error {
	if rv.IsNil() {
		b.writeString("{}")
		return nil
	}
	if rv.Type().Key().Kind() != reflect.String {
		return fmt.Errorf("%w: %s", ErrUnsupportedMapKey, rv.Type())
	}
	key, pushed, err := e.push(rv)
	if err != nil {
		return err
	}
	defer e.pop(key, pushed)
	refKeys := rv.MapKeys()
	members := make([]objMember, len(refKeys))
	for i, k := range refKeys {
		members[i] = objMember{key: k.String(), val: rv.MapIndex(k)}
	}
	// Go map 没有插入序：一律按 Unicode 码点序（合法 UTF-8 下等于字节序）确定性输出。
	// Object 才用于复现 Python dict 的插入序。
	if len(members) > 1 {
		sort.SliceStable(members, func(i, j int) bool { return members[i].key < members[j].key })
	}
	return e.encodeObjectMembers(b, members, depth)
}

// structField 是一个待输出字段（已按 encoding/json 的冲突规则筛选）。
type structField struct {
	name      string
	index     []int
	depth     int
	tagged    bool
	omitEmpty bool
	omitZero  bool
	quoted    bool
}

func parseJSONTag(tag string) (name, opts string) {
	if tag == "" {
		return "", ""
	}
	if before, after, ok := strings.Cut(tag, ","); ok {
		return before, after
	}
	return tag, ""
}

func hasTagOption(opts, want string) bool {
	for opts != "" {
		var cur string
		if i := strings.IndexByte(opts, ','); i >= 0 {
			cur, opts = opts[:i], opts[i+1:]
		} else {
			cur, opts = opts, ""
		}
		if cur == want {
			return true
		}
	}
	return false
}

// structFields 收集 t 的可输出字段：匿名字段（含 *struct）展平，json:"-" 跳过，
// 按 encoding/json 的规则处理同名冲突（浅层优先；同层显式 tag 优先；仍冲突则丢弃），
// 最终按字段声明顺序（索引路径字典序）返回。
func structFields(t reflect.Type) []structField {
	var all []structField
	collectStructFields(t, nil, &all)
	if len(all) == 0 {
		return nil
	}
	groups := make(map[string][]structField, len(all))
	var names []string
	for _, f := range all {
		if _, ok := groups[f.name]; !ok {
			names = append(names, f.name)
		}
		groups[f.name] = append(groups[f.name], f)
	}
	result := make([]structField, 0, len(all))
	for _, name := range names {
		cands := groups[name]
		minDepth := cands[0].depth
		for _, c := range cands[1:] {
			if c.depth < minDepth {
				minDepth = c.depth
			}
		}
		var shallow, tagged []structField
		for _, c := range cands {
			if c.depth != minDepth {
				continue
			}
			shallow = append(shallow, c)
			if c.tagged {
				tagged = append(tagged, c)
			}
		}
		switch {
		case len(tagged) == 1:
			result = append(result, tagged[0])
		case len(tagged) > 1:
			// 同层多个显式同名 tag：冲突，全部忽略（encoding/json 行为）。
		case len(shallow) == 1:
			result = append(result, shallow[0])
		}
	}
	sort.Slice(result, func(i, j int) bool { return lessIndex(result[i].index, result[j].index) })
	return result
}

func collectStructFields(t reflect.Type, index []int, out *[]structField) {
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		idx := make([]int, len(index)+1)
		copy(idx, index)
		idx[len(index)] = i
		rawTag := sf.Tag.Get("json")
		nameInTag, opts := parseJSONTag(rawTag)
		if rawTag == "-" {
			continue
		}
		unexported := sf.PkgPath != ""
		if sf.Anonymous {
			ft := sf.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if unexported && ft.Kind() != reflect.Struct {
				continue
			}
			if nameInTag == "" && ft.Kind() == reflect.Struct {
				collectStructFields(ft, idx, out)
				continue
			}
		} else if unexported {
			continue
		}
		name := nameInTag
		if name == "" {
			name = sf.Name
		}
		*out = append(*out, structField{
			name:      name,
			index:     idx,
			depth:     len(idx),
			tagged:    nameInTag != "",
			omitEmpty: hasTagOption(opts, "omitempty"),
			omitZero:  hasTagOption(opts, "omitzero"),
			quoted:    hasTagOption(opts, "string"),
		})
	}
}

func lessIndex(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

func fieldByIndex(rv reflect.Value, index []int) (reflect.Value, bool) {
	for _, x := range index {
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return reflect.Value{}, false
			}
			rv = rv.Elem()
		}
		rv = rv.Field(x)
	}
	return rv, true
}

// isEmptyValue 与 encoding/json 的 omitempty 判定一致（结构体不算空）。
func isEmptyValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Interface, reflect.Pointer:
		return v.IsNil()
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Chan, reflect.Func, reflect.Struct, reflect.UnsafePointer:
		return false
	}
	return false
}

// isZeroValue 用于 omitzero：优先调用类型的 IsZero() 方法（如 time.Time），否则 reflect.Value.IsZero。
func isZeroValue(v reflect.Value) bool {
	if v.IsValid() && v.CanInterface() {
		if z, ok := v.Interface().(interface{ IsZero() bool }); ok {
			return z.IsZero()
		}
	}
	return v.IsZero()
}

func (e *encoder) encodeStruct(b *encodeSink, rv reflect.Value, depth int) error {
	fields := structFields(rv.Type())
	if len(fields) == 0 {
		b.writeString("{}")
		return nil
	}
	members := make([]objMember, 0, len(fields))
	for _, f := range fields {
		fv, ok := fieldByIndex(rv, f.index)
		if !ok {
			continue
		}
		if f.omitEmpty && isEmptyValue(fv) {
			continue
		}
		if f.omitZero && isZeroValue(fv) {
			continue
		}
		if f.quoted && supportsQuoted(fv.Kind()) {
			raw, err := e.encodeQuotedField(fv)
			if err != nil {
				return err
			}
			members = append(members, objMember{key: f.name, val: reflect.ValueOf(raw)})
			continue
		}
		members = append(members, objMember{key: f.name, val: fv})
	}
	if len(members) == 0 {
		b.writeString("{}")
		return nil
	}
	return e.encodeObjectMembers(b, members, depth)
}

func supportsQuoted(k reflect.Kind) bool {
	switch k {
	case reflect.String, reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64:
		return true
	case reflect.Invalid, reflect.Complex64, reflect.Complex128, reflect.Array, reflect.Chan, reflect.Func,
		reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.Struct, reflect.UnsafePointer:
		return false
	}
	return false
}

// encodeQuotedField 实现 json:",string"：把字段值按 JSON 编码后的文本再作为 JSON 字符串输出。
// 返回的 Raw 是已经带引号的 JSON 字符串字面量，由 encodeRaw 校验后原样输出。
func (e *encoder) encodeQuotedField(fv reflect.Value) (Raw, error) {
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			return nil, nil
		}
		fv = fv.Elem()
	}
	opts := Options{EnsureASCII: e.opts.EnsureASCII, AllowNaN: e.opts.AllowNaN}
	inner, err := Marshal(fv.Interface(), opts)
	if err != nil {
		return nil, err
	}
	sb := &encodeSink{}
	if err := writeJSONString(sb, string(inner), e.opts.EnsureASCII); err != nil {
		return nil, err
	}
	return Raw(sb.buf), nil
}
