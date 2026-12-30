package importdata

import (
	"errors"
	"math/big"
	"strconv"
	"strings"
)

// Decimal 是保留系数与指数的十进制数，对齐 Python decimal.Decimal 的字符串表示
// （保留输入尾零、超范围用科学计数法、-0 符号保留）。
// 使用 big.Int 而非 float64，避免金额精度丢失。
type Decimal struct {
	neg   bool
	coeff *big.Int // 非负系数
	exp   int      // 10 的指数（小数点位数取负）
}

// ErrInvalidDecimal 对应 Python decimal.InvalidOperation 的 ConversionSyntax。
var ErrInvalidDecimal = errors.New("[<class 'decimal.ConversionSyntax'>]")

// Decimal 输入上限：个人财务金额的实际量级远低于这些边界，超限按解析失败处理。
// 同时保证 align/pow10 的最大位移有界：对齐后的系数最多 MaxDecimalDigits+2*MaxDecimalExponent 位。
const (
	MaxDecimalExponent      = 1000
	MaxDecimalDigits        = 1000
	MaxDecimalAlignedDigits = MaxDecimalDigits + 2*MaxDecimalExponent
)

// pow10 仅由 align 在已解析的十进制数之间调用；ParseDecimal 的指数与精度上限
// 保证 n 不超过 2*MaxDecimalExponent，因此不会进行无界大整数分配。
func pow10(n int) *big.Int {
	if n <= 0 {
		return big.NewInt(1)
	}
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// ParseDecimal 解析十进制字符串（支持符号、小数点、e/E 指数与下划线）。
func ParseDecimal(raw string) (Decimal, error) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "_", "")
	if s == "" {
		return Decimal{}, ErrInvalidDecimal
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return Decimal{}, ErrInvalidDecimal
	}
	expPart := 0
	{
		idx := strings.IndexAny(s, "eE")
		if idx >= 0 {
			expText := s[idx+1:]
			s = s[:idx]
			if expText == "" {
				return Decimal{}, ErrInvalidDecimal
			}
			sign := 1
			if expText[0] == '+' || expText[0] == '-' {
				if expText[0] == '-' {
					sign = -1
				}
				expText = expText[1:]
			}
			if expText == "" {
				return Decimal{}, ErrInvalidDecimal
			}
			for _, r := range expText {
				if r < '0' || r > '9' {
					return Decimal{}, ErrInvalidDecimal
				}
			}
			n, err := strconv.Atoi(expText)
			if err != nil {
				return Decimal{}, ErrInvalidDecimal
			}
			expPart = sign * n
			if expPart < -MaxDecimalExponent || expPart > MaxDecimalExponent {
				return Decimal{}, ErrInvalidDecimal
			}
		}
	}
	intPart := s
	fracPart := ""
	if idx := strings.IndexByte(s, '.'); idx >= 0 {
		if strings.IndexByte(s[idx+1:], '.') >= 0 {
			return Decimal{}, ErrInvalidDecimal
		}
		intPart = s[:idx]
		fracPart = s[idx+1:]
	}
	for _, part := range []string{intPart, fracPart} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return Decimal{}, ErrInvalidDecimal
			}
		}
	}
	digits := intPart + fracPart
	if digits == "" {
		return Decimal{}, ErrInvalidDecimal
	}
	// 去掉前导零（Python Decimal 的系数不含前导零，尾零保留）。
	trimmed := strings.TrimLeft(digits, "0")
	if trimmed == "" {
		trimmed = "0"
	}
	if len(trimmed) > MaxDecimalDigits {
		return Decimal{}, ErrInvalidDecimal
	}
	exp := expPart - len(fracPart)
	if exp < -MaxDecimalExponent || exp > MaxDecimalExponent {
		return Decimal{}, ErrInvalidDecimal
	}
	coeff, ok := new(big.Int).SetString(trimmed, 10)
	if !ok {
		return Decimal{}, ErrInvalidDecimal
	}
	return Decimal{neg: neg, coeff: coeff, exp: exp}, nil
}

// ZeroDecimal 返回 Decimal("0")。
func ZeroDecimal() Decimal {
	return Decimal{coeff: big.NewInt(0)}
}

func (d Decimal) magnitude() *big.Int {
	if d.coeff == nil {
		return big.NewInt(0)
	}
	return new(big.Int).Set(d.coeff)
}

// IsZero 判断数值是否为 0（-0 也是 0）。
func (d Decimal) IsZero() bool {
	return d.magnitude().Sign() == 0
}

// Sign 返回 -1 / 0 / 1（数值符号；-0 为 0）。
func (d Decimal) Sign() int {
	s := d.magnitude().Sign()
	if s == 0 {
		return 0
	}
	if d.neg {
		return -s
	}
	return s
}

// IsNegative 对齐 Decimal < 0。
func (d Decimal) IsNegative() bool { return d.Sign() < 0 }

// Neg 返回 -d（保留 -0 符号）。
func (d Decimal) Neg() Decimal {
	return Decimal{neg: !d.neg, coeff: d.magnitude(), exp: d.exp}
}

// Abs 返回 |d|（零结果不带负号，对齐 abs(Decimal)）。
func (d Decimal) Abs() Decimal {
	return Decimal{neg: false, coeff: d.magnitude(), exp: d.exp}
}

func align(d Decimal, exp int) *big.Int {
	c := d.magnitude()
	if d.exp > exp {
		c.Mul(c, pow10(d.exp-exp))
	}
	return c
}

// Add 返回 d+other；结果指数取两者最小（对应 Python Decimal 同类运算尾零规则）。
func (d Decimal) Add(other Decimal) Decimal {
	exp := min(other.exp, d.exp)
	a := align(d, exp)
	b := align(other, exp)
	sum := new(big.Int)
	if d.neg {
		sum.Sub(sum, a)
	} else {
		sum.Add(sum, a)
	}
	if other.neg {
		sum.Sub(sum, b)
	} else {
		sum.Add(sum, b)
	}
	neg := sum.Sign() < 0
	if neg {
		sum.Neg(sum)
	}
	return Decimal{neg: neg, coeff: sum, exp: exp}
}

// Sub 返回 d-other。
func (d Decimal) Sub(other Decimal) Decimal { return d.Add(other.Neg()) }

// Cmp 返回 -1 / 0 / 1。
func (d Decimal) Cmp(other Decimal) int {
	if d.Sign() != other.Sign() {
		if d.Sign() < other.Sign() {
			return -1
		}
		return 1
	}
	if d.Sign() == 0 {
		return 0
	}
	exp := min(other.exp, d.exp)
	a := align(d, exp)
	b := align(other, exp)
	c := a.Cmp(b)
	if d.neg {
		return -c
	}
	return c
}

// String 对齐 Python Decimal.__str__。
func (d Decimal) String() string {
	coeff := d.magnitude()
	digits := coeff.String()
	exp := d.exp
	adjusted := exp + len(digits) - 1
	sign := ""
	if d.neg {
		sign = "-"
	}
	if coeff.Sign() == 0 {
		// Python 零值仍按指数决定形态：0 / 0.00 / 0E+3。
		if exp == 0 {
			return sign + "0"
		}
		if exp < 0 && adjusted >= -6 {
			return sign + "0." + strings.Repeat("0", -exp)
		}
		return sign + "0E" + signedExp(exp)
	}
	if exp <= 0 && adjusted >= -6 {
		if exp == 0 {
			return sign + digits
		}
		point := len(digits) + exp
		if point > 0 {
			return sign + digits[:point] + "." + digits[point:]
		}
		return sign + "0." + strings.Repeat("0", -point) + digits
	}
	mant := digits[:1]
	if len(digits) > 1 {
		mant += "." + digits[1:]
	}
	return sign + mant + "E" + signedExp(adjusted)
}

func signedExp(exp int) string {
	if exp >= 0 {
		return "+" + strconv.Itoa(exp)
	}
	return strconv.Itoa(exp)
}

// Float64 对齐 float(Decimal)。
func (d Decimal) Float64() float64 {
	f, err := strconv.ParseFloat(d.String(), 64)
	if err != nil {
		return 0
	}
	return f
}
