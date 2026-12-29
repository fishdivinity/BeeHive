package pyjson

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// ErrNotObject 表示输入是合法 JSON，但顶层值不是对象。
var ErrNotObject = errors.New("pyjson: JSON value is not an object")

// ValidateObjectString 按与 DecodeOrdered 相同的 Python json.loads 语义校验 s：
// 必须是恰好一个合法的顶层 JSON 对象，允许 NaN/Infinity/-Infinity、重复键与首尾空白，
// 拒绝尾随数据、非法 JSON 空白、非法 UTF-8、孤立代理项转义与超深嵌套。
//
// 校验只扫描原字符串，不构建对象树，也不把 s 复制成 []byte；适合校验大段
// 已解码的 JSON 文本。输入不是合法 JSON 时返回包装 ErrInvalidJSON 或
// ErrInvalidUTF8 的错误；输入合法但顶层不是对象时返回 ErrNotObject。
func ValidateObjectString(s string) error {
	p := &validator{data: s}
	p.skipSpace()
	if p.pos >= len(p.data) {
		return p.errorf("unexpected end of input")
	}
	isObject := p.data[p.pos] == '{'
	if err := p.checkValue(); err != nil {
		return err
	}
	p.skipSpace()
	if p.pos != len(p.data) {
		return p.errorf("extra data")
	}
	if !isObject {
		return ErrNotObject
	}
	return nil
}

type validator struct {
	data  string
	pos   int
	depth int
}

func (p *validator) errorf(format string, args ...any) error {
	return fmt.Errorf("%w: %s at byte %d", ErrInvalidJSON, fmt.Sprintf(format, args...), p.pos)
}

func (p *validator) depthError() error {
	return fmt.Errorf("%w: %w at byte %d", ErrInvalidJSON, ErrMaxDepth, p.pos)
}

func (p *validator) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *validator) checkValue() error {
	p.skipSpace()
	if p.pos >= len(p.data) {
		return p.errorf("unexpected end of input")
	}
	switch c := p.data[p.pos]; c {
	case '{':
		return p.checkObject()
	case '[':
		return p.checkArray()
	case '"':
		return p.checkString()
	case 't':
		return p.checkKeyword("true")
	case 'f':
		return p.checkKeyword("false")
	case 'n':
		return p.checkKeyword("null")
	case 'N':
		return p.checkKeyword("NaN")
	case 'I':
		return p.checkKeyword("Infinity")
	case '-':
		if p.hasPrefix("-Infinity") {
			p.pos += len("-Infinity")
			return nil
		}
		return p.checkNumber()
	default:
		if c >= '0' && c <= '9' {
			return p.checkNumber()
		}
		return p.errorf("unexpected character %q", c)
	}
}

func (p *validator) hasPrefix(s string) bool {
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

func (p *validator) checkKeyword(word string) error {
	if !p.hasPrefix(word) {
		return p.errorf("invalid literal")
	}
	p.pos += len(word)
	return nil
}

func (p *validator) checkObject() error {
	p.depth++
	if p.depth > maxDepth {
		return p.depthError()
	}
	p.pos++ // '{'
	p.skipSpace()
	if p.pos >= len(p.data) {
		return p.errorf("unexpected end of input")
	}
	if p.data[p.pos] == '}' {
		p.pos++
		p.depth--
		return nil
	}
	for {
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != '"' {
			return p.errorf("expecting property name enclosed in double quotes")
		}
		if err := p.checkString(); err != nil {
			return err
		}
		p.skipSpace()
		if p.pos >= len(p.data) || p.data[p.pos] != ':' {
			return p.errorf("expecting ':' delimiter")
		}
		p.pos++
		if err := p.checkValue(); err != nil {
			return err
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return p.errorf("unexpected end of input")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case '}':
			p.pos++
			p.depth--
			return nil
		default:
			return p.errorf("expecting ',' delimiter")
		}
	}
}

func (p *validator) checkArray() error {
	p.depth++
	if p.depth > maxDepth {
		return p.depthError()
	}
	p.pos++ // '['
	p.skipSpace()
	if p.pos >= len(p.data) {
		return p.errorf("unexpected end of input")
	}
	if p.data[p.pos] == ']' {
		p.pos++
		p.depth--
		return nil
	}
	for {
		if err := p.checkValue(); err != nil {
			return err
		}
		p.skipSpace()
		if p.pos >= len(p.data) {
			return p.errorf("unexpected end of input")
		}
		switch p.data[p.pos] {
		case ',':
			p.pos++
		case ']':
			p.pos++
			p.depth--
			return nil
		default:
			return p.errorf("expecting ',' delimiter")
		}
	}
}

func (p *validator) checkString() error {
	p.pos++ // '"'
	start := p.pos
	invalidUTF8 := -1
	for {
		if p.pos >= len(p.data) {
			return p.errorf("unterminated string")
		}
		c := p.data[p.pos]
		if c == '"' {
			if invalidUTF8 < 0 && !utf8.ValidString(p.data[start:p.pos]) {
				invalidUTF8 = start
			}
			if invalidUTF8 >= 0 {
				return fmt.Errorf("%w: invalid UTF-8 in string at byte %d", ErrInvalidUTF8, invalidUTF8)
			}
			p.pos++
			return nil
		}
		if c < 0x20 {
			return p.errorf("invalid control character in string")
		}
		if c != '\\' {
			p.pos++
			continue
		}
		// 字符串被转义切成多段；每段单独做 UTF-8 校验与拼回整个缓冲区后校验等价，
		// 因为转义产生的字节总是完整的合法 UTF-8 标量，不会补全前一段的残字节。
		if invalidUTF8 < 0 && !utf8.ValidString(p.data[start:p.pos]) {
			invalidUTF8 = start
		}
		p.pos++
		if p.pos >= len(p.data) {
			return p.errorf("unterminated string escape")
		}
		esc := p.data[p.pos]
		p.pos++
		switch esc {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
		case 'u':
			r, err := p.parseHex4()
			if err != nil {
				return err
			}
			switch {
			case r >= 0xd800 && r <= 0xdbff:
				// 高代理项必须紧跟低代理项才能组成 Go 可表示的 UTF-8 标量。
				if p.pos+6 <= len(p.data) && p.data[p.pos] == '\\' && p.data[p.pos+1] == 'u' {
					p.pos += 2
					lo, err := p.parseHex4()
					if err != nil {
						return err
					}
					if lo < 0xdc00 || lo > 0xdfff {
						return p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
					}
				} else {
					return p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
				}
			case r >= 0xdc00 && r <= 0xdfff:
				return p.errorf("lone UTF-16 surrogate escape \\u%04x", r)
			}
		default:
			return p.errorf("invalid escape character %q", esc)
		}
		start = p.pos
	}
}

func (p *validator) parseHex4() (rune, error) {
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

func (p *validator) checkNumber() error {
	if p.pos < len(p.data) && p.data[p.pos] == '-' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return p.errorf("invalid number")
	}
	switch c := p.data[p.pos]; {
	case c == '0':
		p.pos++
	case c >= '1' && c <= '9':
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
	default:
		return p.errorf("invalid number")
	}
	if p.pos < len(p.data) && p.data[p.pos] == '.' {
		p.pos++
		digits := p.pos
		for p.pos < len(p.data) && p.data[p.pos] >= '0' && p.data[p.pos] <= '9' {
			p.pos++
		}
		if p.pos == digits {
			return p.errorf("invalid number")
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
			return p.errorf("invalid number")
		}
	}
	return nil
}
