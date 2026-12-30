package payload

import (
	"errors"
	"log/slog"
	"strconv"
	"time"
)

// Result 是编解码边界结果码；取值有限且不依赖载荷内容。
type Result string

const (
	// ResultOK 表示编解码成功。
	ResultOK Result = "ok"
	// ResultInvalid 表示输入无效。
	ResultInvalid Result = "invalid"
	// ResultUnsupported 表示不支持的编码模式或信封版本。
	ResultUnsupported Result = "unsupported"
	// ResultError 表示编解码或边界操作失败。
	ResultError Result = "error"
)

// 边界操作名，作为指标标签的有限取值集合。
const (
	OpSyncDecode = "sync_decode"
	OpSyncEncode = "sync_encode"
	OpWrite      = "write"
)

// MetricsName 是编解码边界计数器名。
const MetricsName = "beehive_payload_operations_total"

// Counter 只需要按标签累加计数器；httpx.Metrics 满足该接口。
type Counter interface {
	IncLabeled(name string, labels map[string]string, delta float64)
}

// Observer 记录边界结果：只含模式、信封版本、结果码与耗时，不含载荷、
// 实体标识、用户标识或错误文本。nil 接收者与零值都不记录。
type Observer struct {
	logger  *slog.Logger
	counter Counter
}

// NewObserver 构造观测器；两个依赖都可为 nil。
func NewObserver(logger *slog.Logger, counter Counter) *Observer {
	if logger == nil && counter == nil {
		return nil
	}
	return &Observer{logger: logger, counter: counter}
}

// Observe 记录一次边界操作。op 必须来自本包的有限常量集合。
func (o *Observer) Observe(op string, info Info, result Result, elapsed time.Duration) {
	if o == nil {
		return
	}
	if o.counter != nil {
		o.counter.IncLabeled(MetricsName, map[string]string{
			"op":               op,
			"mode":             string(info.Mode),
			"envelope_version": strconv.Itoa(info.EnvelopeVersion),
			"result":           string(result),
		}, 1)
	}
	if o.logger != nil {
		o.logger.Debug("载荷编解码",
			"op", op,
			"mode", info.Mode,
			"envelope_version", info.EnvelopeVersion,
			"result", result,
			"duration_ms", float64(elapsed.Microseconds())/1000)
	}
}

// Classify 把编解码错误归为有限的结果码，不读取错误里的载荷细节。
func Classify(err error) Result {
	switch {
	case err == nil:
		return ResultOK
	case errors.Is(err, ErrMalformed):
		return ResultInvalid
	case errors.Is(err, ErrUnsupportedMode), errors.Is(err, ErrUnsupportedVersion):
		return ResultUnsupported
	default:
		return ResultError
	}
}
