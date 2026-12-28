package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// decodeJSONUseNumber 解码 JSON 时保留数字词法类型（json.Number），
// 供落盘/回读数字列使用，避免整数经 float64 变成 .0。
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
