package sync

import (
	"bytes"
	"time"

	"github.com/fishdivinity/beehive/internal/payload"
)

// decodePayload 是同步读取路径解析存储载荷的唯一入口。
func (e *Engine) decodePayload(raw []byte) (map[string]any, error) {
	started := time.Now()
	var (
		view payload.View
		err  error
	)
	if len(bytes.TrimSpace(raw)) == 0 {
		view, err = e.codec.Decode(raw)
	} else {
		// 与 read/MCP 对齐：已存载荷必须是单个完整 JSON 对象，拒绝尾随值；
		// 空载荷仍沿用“空对象”兼容语义。
		view, err = payload.DecodeStrictObject(e.codec, raw)
	}
	e.observer.Observe(payload.OpSyncDecode, e.codec.Info(), payload.Classify(err), time.Since(started))
	if err != nil {
		return nil, err
	}
	return view.Fields(), nil
}

// encodePayload 是同步写入路径序列化载荷的唯一入口。
func (e *Engine) encodePayload(fields map[string]any) ([]byte, error) {
	started := time.Now()
	view, err := e.codec.FromFields(fields)
	if err == nil {
		var raw []byte
		raw, err = e.codec.Encode(view)
		if err == nil {
			e.observer.Observe(payload.OpSyncEncode, e.codec.Info(), payload.ResultOK, time.Since(started))
			return raw, nil
		}
	}
	e.observer.Observe(payload.OpSyncEncode, e.codec.Info(), payload.Classify(err), time.Since(started))
	return nil, err
}
