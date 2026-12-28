package payload

import (
	"errors"
	"fmt"
)

// ReasonEncryptedAggregationUnsupported 是密文账本被服务端聚合拒绝时的稳定原因码。
const ReasonEncryptedAggregationUnsupported = "encrypted_aggregation_unsupported"

// ErrEncryptedAggregationUnsupported 表示该账本的载荷模式不允许服务端聚合。
var ErrEncryptedAggregationUnsupported = errors.New("encrypted ledger does not support server-side aggregation")

// RequireAggregable 检查载荷模式是否允许服务端聚合。
//
// 密文账本必须在进入聚合查询前被拒绝，不能返回全 0、空列表或部分明文统计；
// 目前只有明文账本允许聚合，传入明文模式时不会触发拒绝分支。
func RequireAggregable(mode Mode) error {
	if mode == ModePlaintext {
		return nil
	}
	return fmt.Errorf("%w [%s]", ErrEncryptedAggregationUnsupported, ReasonEncryptedAggregationUnsupported)
}
