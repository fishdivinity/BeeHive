package mcp

import (
	"bytes"
	"encoding/json"
)

// rawJSONObjectFields 把已校验的 JSON 对象拆成指向原字节的顶层字段切片；
// 输入不是合法 JSON 对象时返回 false，调用方回退到常规解码以保留原错误。
func rawJSONObjectFields(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, 4)
	i := rawJSONSkipSpace(trimmed, 1)
	if i < len(trimmed) && trimmed[i] == '}' {
		return fields, true
	}
	for {
		if i >= len(trimmed) || trimmed[i] != '"' {
			return nil, false
		}
		keyEnd := rawJSONStringEnd(trimmed, i)
		if keyEnd < 0 {
			return nil, false
		}
		var key string
		if err := json.Unmarshal(trimmed[i:keyEnd], &key); err != nil {
			return nil, false
		}
		i = rawJSONSkipSpace(trimmed, keyEnd)
		if i >= len(trimmed) || trimmed[i] != ':' {
			return nil, false
		}
		i = rawJSONSkipSpace(trimmed, i+1)
		valueEnd := rawJSONValueEnd(trimmed, i)
		if valueEnd <= i {
			return nil, false
		}
		fields[key] = json.RawMessage(trimmed[i:valueEnd])
		i = rawJSONSkipSpace(trimmed, valueEnd)
		if i >= len(trimmed) {
			return nil, false
		}
		switch trimmed[i] {
		case ',':
			i = rawJSONSkipSpace(trimmed, i+1)
		case '}':
			return fields, true
		default:
			return nil, false
		}
	}
}

// rawJSONSimpleASCIIString 只接受不含反斜杠转义、全部为 ASCII 的 JSON 字符串，
// 返回引号之间的原始字节。其他字符串回退常规 JSON 解码，保持转义与 UTF-8 语义。
func rawJSONSimpleASCIIString(raw []byte) ([]byte, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, false
	}
	inner := raw[1 : len(raw)-1]
	for _, c := range inner {
		if c == '\\' || c < 0x20 || c >= 0x80 {
			return nil, false
		}
	}
	return inner, true
}

// rawArgumentContentBase64 取 arguments 顶层最后一个 content_base64，仅当其是
// 无转义的 ASCII JSON 字符串时返回引号内字节，供大附件流式 base64 解码使用。
func rawArgumentContentBase64(raw json.RawMessage) ([]byte, bool) {
	fields, ok := rawJSONObjectFields(raw)
	if !ok {
		return nil, false
	}
	rawContent, ok := fields["content_base64"]
	if !ok {
		return nil, false
	}
	return rawJSONSimpleASCIIString(rawContent)
}

func rawJSONSkipSpace(data []byte, i int) int {
	for i < len(data) {
		switch data[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

func rawJSONStringEnd(data []byte, start int) int {
	for i := start + 1; i < len(data); i++ {
		switch data[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return -1
}

func rawJSONValueEnd(data []byte, start int) int {
	if start >= len(data) {
		return -1
	}
	switch data[start] {
	case '"':
		return rawJSONStringEnd(data, start)
	case '{', '[':
		depth := 0
		for i := start; i < len(data); i++ {
			switch data[i] {
			case '"':
				end := rawJSONStringEnd(data, i)
				if end < 0 {
					return -1
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	default:
		for i := start; i < len(data); i++ {
			switch data[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i
			}
		}
		return -1
	}
}
