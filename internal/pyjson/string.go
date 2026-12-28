package pyjson

import (
	"strings"
	"unicode/utf8"
)

const hexDigits = "0123456789abcdef"

// writeJSONString 按 CPython json.encoder 的规则写字符串。
//
// 两种 ensure_ascii 模式都只对 `"`、`\` 与 U+0000–U+001F 使用短转义或 \u00xx；
// `/`、`<`、`>`、`&`、U+2028、U+2029 不转义。ensure_ascii=True 时额外把
// U+007F 及所有非 ASCII 码点转义为小写 \uXXXX，非 BMP 码点输出 UTF-16 代理对。
// 非法 UTF-8 返回 ErrInvalidUTF8，不静默替换为 U+FFFD。
func writeJSONString(b *strings.Builder, s string, ensureASCII bool) error {
	if !utf8.ValidString(s) {
		return ErrInvalidUTF8
	}
	b.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' && (!ensureASCII || c <= 0x7e) {
				i++
				continue
			}
			if start < i {
				b.WriteString(s[start:i])
			}
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				// 其余控制字符（U+0000–U+001F）以及 ensure_ascii=True 时的 U+007F。
				writeUnicodeEscape(b, rune(c))
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if !ensureASCII {
			i += size
			continue
		}
		if start < i {
			b.WriteString(s[start:i])
		}
		if r <= 0xffff {
			writeUnicodeEscape(b, r)
		} else {
			r -= 0x10000
			writeUnicodeEscape(b, 0xd800+(r>>10))
			writeUnicodeEscape(b, 0xdc00+(r&0x3ff))
		}
		i += size
		start = i
	}
	if start < len(s) {
		b.WriteString(s[start:])
	}
	b.WriteByte('"')
	return nil
}

func writeUnicodeEscape(b *strings.Builder, r rune) {
	var buf [6]byte
	buf[0] = '\\'
	buf[1] = 'u'
	buf[2] = hexDigits[(r>>12)&0xf]
	buf[3] = hexDigits[(r>>8)&0xf]
	buf[4] = hexDigits[(r>>4)&0xf]
	buf[5] = hexDigits[r&0xf]
	b.Write(buf[:])
}
