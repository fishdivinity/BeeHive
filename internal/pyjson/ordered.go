package pyjson

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// Member 是 Object 的一个键值成员。
type Member struct {
	Key   string
	Value any
}

// Object 是保持键插入序的 JSON 对象（Python dict 的对应物）。
// Go 的 map 不保留插入序，凡上游用 json.dumps 输出“未排序 dict”的落盘点，
// 都应从 DecodeOrdered 得到 Object 或手工构造 Object，再交给 Marshal。
// 重复键按 Python dict 语义合并：保留首次出现的位置、采用最后一次的值。
type Object []Member

// Get 按键查值。
func (o Object) Get(key string) (any, bool) {
	for _, m := range o {
		if m.Key == key {
			return m.Value, true
		}
	}
	return nil, false
}

// Set 更新已有键（保持原位置）或追加新键（放到末尾）。
func (o *Object) Set(key string, value any) {
	for i := range *o {
		if (*o)[i].Key == key {
			(*o)[i].Value = value
			return
		}
	}
	*o = append(*o, Member{Key: key, Value: value})
}

// DecodeOrdered 按 Python json.loads 的默认语义解析 JSON，并把结果表示为
// 可保持键序与数字类型的树：
//
//	null → nil；true/false → bool；字符串 → string；
//	整数 token → int64（超出 int64 时为 *big.Int；-0 归一为 0）；
//	带小数点或指数的 token → float64（1e3 → 1000.0，溢出为 ±Inf，下溢保留符号零）；
//	NaN/Infinity/-Infinity（Python 默认接受）→ float64；
//	数组 → []any（空数组是非 nil 的 []any{}）；对象 → Object。
//
// 重复键与 Python dict 一致：保留首次出现的位置、采用最后一次的值。
// 对象键与字符串必须是合法 UTF-8；Python 能表示但 Go 的 UTF-8 字符串无法表示的
// 孤立代理项转义（\ud800）返回 ErrInvalidJSON。顶层与值之间允许的空白只有
// 空格、\t、\n、\r；BOM、尾随逗号、注释、单引号等 Python 默认拒绝的输入同样拒绝。
// 嵌套深度上限为 maxDepth。
func DecodeOrdered(data []byte) (any, error) {
	p := &parser{data: data}
	p.skipSpace()
	if p.pos >= len(p.data) {
		return nil, p.errorf("unexpected end of input")
	}
	v, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.data) {
		return nil, p.errorf("extra data")
	}
	return v, nil
}

type parser struct {
	data  []byte
	pos   int
	depth int
}

func (p *parser) errorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s at byte %d", ErrInvalidJSON, fmt.Sprintf(format, args...), p.pos)
}

func (p *parser) depthError() error {
	return fmt.Errorf("%w: %w at byte %d", ErrInvalidJSON, ErrMaxDepth, p.pos)
}

func (p *parser) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *parser) parseValue() (any, error) {
	p.skipSpace()
	if p.pos >= len(p.data) {
		return nil, p.errorf("unexpected end of input")
	}
	switch c := p.data[p.pos]; c {
	case '{':
		return p.parseObject()
	case '[':
		return p.parseArray()
	case '"':
		return p.parseString()
	case 't':
		return p.parseKeyword("true", true)
	case 'f':
		return p.parseKeyword("false", false)
	case 'n':
		return p.parseKeyword("null", nil)
	case 'N':
		return p.parseKeyword("NaN", math.NaN())
	case 'I':
		return p.parseKeyword("Infinity", math.Inf(1))
	case '-':
		if p.hasPrefix("-Infinity") {
			p.pos += len("-Infinity")
			return math.Inf(-1), nil
		}
		return p.parseNumber()
	default:
		if c >= '0' && c <= '9' {
			return p.parseNumber()
		}
		return nil, p.errorf("unexpected character %q", c)
	}
}

func (p *parser) hasPrefix(s string) bool {
	if len(p.data)-p.pos < len(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if p.data[p.pos+i] != s[i] {
			return false
		}
	}
	return true
}

func (p *parser) parseKeyword(word string, val any) (any, error) {
	if !p.hasPrefix(word) {
		return nil, p.errorf("invalid literal")
	}
	p.pos += len(word)
	return val, nil
}

func (p *parser) parseArray() (any, error) {
	p.depth++
	if p.depth > maxDepth {
		return nil, p.depthError()
	}
	defer func() { p.depth-- }()
	p.pos++ // '['
	arr := []any{}
	p.skipSpace()
	if p.pos >= len(p.data) {
		return nil, p.errorf("unexpected end of input")
	}
	if p.data[p.pos] == ']' {
		p.pos++
		return arr, nil
	}
	for {
		v, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		p.skipSpace()
		if p.pos >= len(p.data) {
			return nil, p.errorf("unexpected end of input")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			return arr, nil
		default:
			return nil, p.errorf("expecting ',' delimiter")
		}
	}
}

func (p *parser) parseObject() (any, error) {
	p.depth++
	if p.depth > maxDepth {
		return nil, p.depthError()
	}
	defer func() { p.depth-- }()
	p.pos++ // '{'
	obj := Object{}
	index := make(map[string]int)
	p.skipSpace()
	if p.pos >= len(p.data) {
		return nil, p.errorf("unexpected end of input")
	}
	if p.data[p.pos] == '}' {
		p.pos++
		return obj, nil
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return nil, p.errorf("expecting property name enclosed in double quotes")
		}
		key, err := p.parseString()
		if err != nil {
			return nil, err
		}
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return nil, p.errorf("expecting ':' delimiter")
		}
		p.pos++
		val, err := p.parseValue()
		if err != nil {
			return nil, err
		}
		if i, ok := index[key]; ok {
			obj[i].Value = val
		} else {
			index[key] = len(obj)
			obj = append(obj, Member{Key: key, Value: val})
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return nil, p.errorf("unexpected end of input")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			return obj, nil
		default:
			return nil, p.errorf("expecting ',' delimiter")
		}
	}
}

func (p *parser) parseString() (string, error) {
	p.pos++ // '"'
	start := p.pos
	var sb strings.Builder
	hasEscape := false
	for {
		if p.pos >= len(p.data) {
			return "", p.errorf("unterminated string")
		}
		c := p.data[p.pos]
		if c == '"' {
			if !hasEscape {
				s := string(p.data[start:p.pos])
				if !utf8.ValidString(s) {
					return "", fmt.Errorf("%w: invalid UTF-8 in string at byte %d", ErrInvalidUTF8, start)
				}
				p.pos++
				return s, nil
			}
			_, _ = sb.Write(p.data[start:p.pos])
			p.pos++
			s := sb.String()
			if !utf8.ValidString(s) {
				return "", fmt.Errorf("%w: invalid UTF-8 in string at byte %d", ErrInvalidUTF8, start)
			}
			return s, nil
		}
		if c < 0x20 {
			return "", p.errorf("invalid control character in string")
		}
		if c != '\\' {
			p.pos++
			continue
		}
		hasEscape = true
		_, _ = sb.Write(p.data[start:p.pos])
		p.pos++
		if p.pos >= len(p.data) {
			return "", p.errorf("unterminated string escape")
		}
		esc := p.data[p.pos]
		p.pos++
		switch esc {
		case '"':
			_ = sb.WriteByte('"')
		case '\\':
			_ = sb.WriteByte('\\')
		case '/':
			_ = sb.WriteByte('/')
		case 'b':
			_ = sb.WriteByte('\b')
		case 'f':
			_ = sb.WriteByte('\f')
		case 'n':
			_ = sb.WriteByte('\n')
		case 'r':
			_ = sb.WriteByte('\r')
		case 't':
			_ = sb.WriteByte('\t')
		case 'u':
			r, err := p.parseHex4()
			if err != nil {
				return "", err
			}
			switch {
			case r >= 0xd800 && r <= 0xdbff:
				// 高代理项必须紧跟低代理项才能组成 Go 可表示的 UTF-8 标量。
				if p.pos+6 <= len(p.data) && p.data[p.pos] == '\\' && p.data[p.pos+1] == 'u' {
					p.pos += 2
					lo, err := p.parseHex4()
					if err != nil {
						return "", err
					}
					if lo < 0xdc00 || lo > 0xdfff {
						return "", p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
					}
					r = 0x10000 + (r-0xd800)<<10 + (lo - 0xdc00)
				} else {
					return "", p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
				}
			case r >= 0xdc00 && r <= 0xdfff:
				return "", p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
			}
			var runeBuf [utf8.UTFMax]byte
			_, _ = sb.Write(utf8.AppendRune(runeBuf[:0], r))
		default:
			return "", p.errorf("invalid escape character %q", esc)
		}
		start = p.pos
	}
}

func (p *parser) parseHex4() (rune, error) {
	if p.pos+4 > len(p.data) {
		return 0, p.errorf("incomplete \\u escape")
	}
	var r rune
	for i := range 4 {
		c := p.data[p.pos+i]
		var d rune
		switch {
		case c >= '0' && c <= '9':
			d = rune(c - '0')
		case c >= 'a' && c <= 'f':
			d = rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = rune(c-'A') + 10
		default:
			return 0, p.errorf("invalid \\u escape")
		}
		r = r<<4 | d
	}
	p.pos += 4
	return r, nil
}

func (p *parser) parseNumber() (any, error) {
	start := p.pos
	if p.pos < len(p.data) && p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return nil, p.errorf("invalid number")
	}
	switch c := p.data[p.pos]; {
	case c == '0':
		p.pos++
	case c >= '1' && c <= '9':
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	default:
		return nil, p.errorf("invalid number")
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		digits := p.pos
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == digits {
			return nil, p.errorf("invalid number")
		}
	}
	if p.pos < len(p.data) && (p.data[p.pos] == 'e' || p.data[p.pos] == 'E') {
		p.pos++
		if p.pos < len(p.data) && (p.data[p.pos] == '+' || p.data[p.pos] == '-') {
			p.pos++
		}
		digits := p.pos
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == digits {
			return nil, p.errorf("invalid number")
		}
	}
	tok := string(p.data[start:p.pos])
	v, err := numberFromToken(tok)
	if err != nil {
		return nil, fmt.Errorf("%w: %w at byte %d", ErrInvalidJSON, err, start)
	}
	return v, nil
}
