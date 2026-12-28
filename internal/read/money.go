package read

import (
	"math"
	"math/big"
	"strconv"
)

// roundCurrencyAmount 复刻上游 src/money.py 的 round_currency_amount：
// 按两位小数 ROUND_HALF_UP 舍入，舍入结果为零时归一为 +0.0。
//
// 为什么不用 math.Round(v*100)/100：上游规则是 Decimal(str(v)) 的十进制舍入
// （先取 float 的最短可回读十进制表示），不是对二进制浮点做 round。.xx5 边界
// （1.005、2.675）与聚合尾差（0.1+0.2）必须按十进制半进位处理，且 HALF_UP 的
// tie 对负数远离零；math.Round 需额外区分符号，直接乘 100 还会引入新的二进制
// 误差。这里用 FormatFloat 取最短十进制串（与 Python str(v) 同值，仅科学计数法
// 切换阈值不同），交给 big.Rat 精确解析后 ×100、按半进位远离零取整、再正确
// 舍入回 float64，全程不经过浮点加减。所有币种统一两位小数（与上游
// currency_decimals 现行规则与 App/Web 展示一致），不做 ISO 零小数位特判。
func roundCurrencyAmount(value float64) float64 {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		// 与上游一致：非有限值原样返回，交由上层 schema 校验，不在此静默改写。
		return value
	}
	exact, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	if !ok {
		// 不可达：FormatFloat 对有限 float64 总是输出合法十进制串。
		return value
	}
	scaled := new(big.Rat).Mul(exact, big.NewRat(100, 1))
	cents := roundRatHalfAwayFromZero(scaled)
	if cents.Sign() == 0 {
		// 舍入为零时统一返回 +0.0，避免 JSON 输出 -0（Python 侧为 -0.0）。
		return 0
	}
	rounded, _ := new(big.Rat).SetFrac(cents, big.NewInt(100)).Float64()
	if rounded == 0 {
		return 0
	}
	return rounded
}

// roundRatHalfAwayFromZero 把有理数舍入到最近整数，恰好一半时远离零（ROUND_HALF_UP）。
func roundRatHalfAwayFromZero(r *big.Rat) *big.Int {
	numerator := new(big.Int).Set(r.Num())
	denominator := r.Denom()
	sign := numerator.Sign()
	if sign < 0 {
		numerator.Abs(numerator)
	}
	quotient, remainder := new(big.Int).QuoRem(numerator, denominator, new(big.Int))
	if new(big.Int).Lsh(remainder, 1).Cmp(denominator) >= 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if sign < 0 {
		quotient.Neg(quotient)
	}
	return quotient
}
