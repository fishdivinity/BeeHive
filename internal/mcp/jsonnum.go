package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// decodeJSONUseNumber 解码 JSON 并保留 json.Number 词法类型，
// 供 MCP 参数、持久 JSON 列与指纹使用（避免整数变 float64 后输出 .0）。
func decodeJSONUseNumber(raw []byte, v any) error {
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
