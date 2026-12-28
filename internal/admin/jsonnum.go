package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// decodeJSONUseNumber 解码 JSON 并保留 json.Number 词法类型。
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
