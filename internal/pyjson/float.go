package pyjson

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// FloatRepr 返回 Python repr(float) / str(float) 的文本（Python 3 两者一致）：
// 有限值与 json.dumps 的浮点文本相同，NaN/±Inf 为小写 nan/inf/-inf。
// 用于非 JSON 的 Python 文本拼接（错误消息、导入统计、配置展示）。
func FloatRepr(f float64) string {
	if math.IsNaN(f) {
		return "nan"
	}
	if math.IsInf(f, 1) {
		return "inf"
	}
	if math.IsInf(f, -1) {
		return "-inf"
	}
	return formatPythonFloat(f)
}

// NumberFloat 按 Python json.loads + float() 语义解析 json.Number：
// 十进制溢出得到 ±Inf（不是失败），下溢保留零的符号。
func NumberFloat(n json.Number) (float64, bool) {
	tok := n.String()
	switch tok {
	case "NaN":
		return math.NaN(), true
	case "Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	isFloat, ok := classifyJSONNumber(tok)
	if !ok {
		return 0, false
	}
	if !isFloat {
		z, ok := new(big.Int).SetString(tok, 10)
		if !ok {
			return 0, false
		}
		f, _ := new(big.Float).SetInt(z).Float64()
		return f, true
	}
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil && !isRangeErr(err) {
		return 0, false
	}
	if f == 0 && strings.HasPrefix(tok, "-") {
		f = math.Copysign(0, -1)
	}
	return f, true
}

// NumberString 返回 Python str(json.loads(token)) 的文本：
// 整数 token 归一为十进制整数（-0 → "0"），浮点 token 用 repr(float)（1e3 → "1000.0"）。
func NumberString(n json.Number) string {
	tok := n.String()
	switch tok {
	case "NaN":
		return "nan"
	case "Infinity":
		return "inf"
	case "-Infinity":
		return "-inf"
	}
	isFloat, ok := classifyJSONNumber(tok)
	if !ok {
		return tok
	}
	if !isFloat {
		z, ok := new(big.Int).SetString(tok, 10)
		if !ok {
			return tok
		}
		return z.String()
	}
	f, ok := NumberFloat(n)
	if !ok {
		return tok
	}
	return FloatRepr(f)
}

// NumberTruthy 返回 Python bool(json.loads(token)) 的真值语义（0/0.0/-0.0 为假）。
func NumberTruthy(n json.Number) bool {
	tok := n.String()
	if tok == "NaN" || tok == "Infinity" || tok == "-Infinity" {
		return true
	}
	isFloat, ok := classifyJSONNumber(tok)
	if !ok {
		return tok != "" && tok != "0"
	}
	if !isFloat {
		z, ok := new(big.Int).SetString(tok, 10)
		return ok && z.Sign() != 0
	}
	f, ok := NumberFloat(n)
	return ok && f != 0
}

// formatPythonFloat 复刻 Python repr(float) / json.dumps 的浮点文本：
//   - NaN → "NaN"，±Inf → "Infinity"/"-Infinity"，±0 → "0.0"/"-0.0"；
//   - 最短往返十进制数字（与 Python dtoa 的 shortest 模式一致性由 testdata 向量与
//     随机位模式比对锁定）；
//   - 十进制指数（首个有效位的量级）在 [-4, 16) 内用定点，否则用科学计数法；
//   - 整数值的定点写法补 ".0"；科学计数法保留 1 位以上小数、指数至少两位并带符号
//     （如 1e-05、1e+16、1.7976931348623157e+308、5e-324）。
func formatPythonFloat(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	// Go 的 'e' 最短往返格式与 Python 的 shortest 数字位一致；差异只在阈值/补零。
	s := strconv.FormatFloat(f, 'e', -1, 64)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	mant, expPart, _ := strings.Cut(s, "e")
	exp, _ := strconv.Atoi(expPart)
	digits := strings.Replace(mant, ".", "", 1)
	digits = strings.TrimRight(digits, "0")
	if digits == "" {
		digits = "0"
	}
	var out string
	if exp >= -4 && exp < 16 {
		if exp >= 0 {
			intLen := exp + 1
			if len(digits) <= intLen {
				out = digits + strings.Repeat("0", intLen-len(digits)) + ".0"
			} else {
				out = digits[:intLen] + "." + digits[intLen:]
			}
		} else {
			out = "0." + strings.Repeat("0", -exp-1) + digits
		}
	} else {
		var sb strings.Builder
		sb.WriteByte(digits[0])
		if len(digits) > 1 {
			sb.WriteByte('.')
			sb.WriteString(digits[1:])
		}
		sb.WriteByte('e')
		if exp < 0 {
			sb.WriteByte('-')
			exp = -exp
		} else {
			sb.WriteByte('+')
		}
		es := strconv.Itoa(exp)
		if len(es) < 2 {
			sb.WriteByte('0')
		}
		sb.WriteString(es)
		out = sb.String()
	}
	if neg {
		out = "-" + out
	}
	return out
}

// classifyJSONNumber 判断 tok 是否是一个语法严格的 JSON 数字（无首尾空白），
// 并报告它是否带小数点/指数（Python json.loads 据此得到 float 还是 int）。
// 不接受 NaN/Infinity、十六进制、下划线、前导加号或前导零。
func classifyJSONNumber(tok string) (isFloat bool, ok bool) {
	i := 0
	n := len(tok)
	if i < n && tok[i] == '-' {
		i++
	}
	if i >= n {
		return false, false
	}
	switch c := tok[i]; {
	case c == '0':
		i++
	case c >= '1' && c <= '9':
		for i < n && tok[i] >= '0' && tok[i] <= '9' {
			i++
		}
	default:
		return false, false
	}
	if i < n && tok[i] == '.' {
		isFloat = true
		i++
		start := i
		for i < n && tok[i] >= '0' && tok[i] <= '9' {
			i++
		}
		if i == start {
			return false, false
		}
	}
	if i < n && (tok[i] == 'e' || tok[i] == 'E') {
		isFloat = true
		i++
		if i < n && (tok[i] == '+' || tok[i] == '-') {
			i++
		}
		start := i
		for i < n && tok[i] >= '0' && tok[i] <= '9' {
			i++
		}
		if i == start {
			return false, false
		}
	}
	return isFloat, i == n
}

func isRangeErr(err error) bool {
	var ne *strconv.NumError
	return errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange)
}

// numberFromToken 把 JSON 数字或 Python 常量的词法转为解码树中的 Go 值：
// 带小数点/指数的转 float64（溢出为 ±Inf，下溢保留符号零），纯整数在 int64
// 范围内返回 int64，否则返回 *big.Int。NaN/Infinity/-Infinity 返回对应 float64。
func numberFromToken(tok string) (any, error) {
	switch tok {
	case "NaN":
		return math.NaN(), nil
	case "Infinity":
		return math.Inf(1), nil
	case "-Infinity":
		return math.Inf(-1), nil
	}
	isFloat, ok := classifyJSONNumber(tok)
	if !ok {
		return nil, fmt.Errorf("invalid number %q", tok)
	}
	if !isFloat {
		z, ok := new(big.Int).SetString(tok, 10)
		if !ok {
			return nil, fmt.Errorf("invalid integer %q", tok)
		}
		if z.IsInt64() {
			return z.Int64(), nil
		}
		return z, nil
	}
	f, err := strconv.ParseFloat(tok, 64)
	if err != nil && !isRangeErr(err) {
		return nil, fmt.Errorf("invalid float %q", tok)
	}
	// 负数下溢时 Go 已保留符号；显式处理，保证 -1e-400 → -0.0。
	if f == 0 && strings.HasPrefix(tok, "-") {
		f = math.Copysign(0, -1)
	}
	return f, nil
}
