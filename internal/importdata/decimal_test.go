package importdata

import (
	"errors"
	"testing"
)

func mustDecimal(t *testing.T, s string) Decimal {
	t.Helper()
	d, err := ParseDecimal(s)
	if err != nil {
		t.Fatalf("ParseDecimal(%q): %v", s, err)
	}
	return d
}

func TestDecimalParseAndStringMatchesPython(t *testing.T) {
	cases := map[string]string{
		"35.00":                          "35.00",
		".5":                             "0.5",
		"5.":                             "5",
		"1e3":                            "1E+3",
		"1.20e2":                         "120",
		"0.000001":                       "0.000001",
		"1e-7":                           "1E-7",
		"0.00":                           "0.00",
		"-0.00":                          "-0.00",
		"007":                            "7",
		"1_000.5":                        "1000.5",
		"+12.30":                         "12.30",
		"-1.5":                           "-1.5",
		"12345678901234567890123456.789": "12345678901234567890123456.789",
		" 42.10 ":                        "42.10",
	}
	for in, want := range cases {
		if got := mustDecimal(t, in).String(); got != want {
			t.Fatalf("ParseDecimal(%q).String() = %q want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", " ", "abc", "1.2.3", "1e", "e3", "--1", "1e+", "NaN", "Infinity", "12a"} {
		if _, err := ParseDecimal(bad); !errors.Is(err, ErrInvalidDecimal) {
			t.Fatalf("ParseDecimal(%q) err = %v want ErrInvalidDecimal", bad, err)
		}
	}
}

// Python oracle（本机 Python 3.13.17）：
// python -c "from decimal import Decimal; [print(v, '->', str(Decimal(v)), float(Decimal(v))) for v in
// ['12e2','1.50e3','1.5E+03','1.0e3','-5.00E+04','1e3','0E+3','123.45e1','12e-9','1.20e2']]"
func TestDecimalScientificMatchesPythonOracle(t *testing.T) {
	cases := []struct {
		in      string
		wantStr string
		wantF   float64
	}{
		{"12e2", "1.2E+3", 1200},
		{"1.50e3", "1.50E+3", 1500},
		{"1.5E+03", "1.5E+3", 1500},
		{"1.0e3", "1.0E+3", 1000},
		{"-5.00E+04", "-5.00E+4", -50000},
		{"1e3", "1E+3", 1000},
		{"0E+3", "0E+3", 0},
		{"123.45e1", "1234.5", 1234.5},
		{"12e-9", "1.2E-8", 1.2e-8},
		{"1.20e2", "120", 120},
	}
	for _, tc := range cases {
		d := mustDecimal(t, tc.in)
		if got := d.String(); got != tc.wantStr {
			t.Errorf("ParseDecimal(%q).String() = %q want %q", tc.in, got, tc.wantStr)
		}
		if got := d.Float64(); got != tc.wantF {
			t.Errorf("ParseDecimal(%q).Float64() = %v want %v", tc.in, got, tc.wantF)
		}
	}
}

func TestDecimalArithmeticAndCompare(t *testing.T) {
	add := func(a, b, want string) {
		t.Helper()
		if got := mustDecimal(t, a).Add(mustDecimal(t, b)).String(); got != want {
			t.Fatalf("%s + %s = %s want %s", a, b, got, want)
		}
	}
	add("0", "35.00", "35.00")
	add("1.5", "2", "3.5")
	add("35.00", "28.00", "63.00")
	add("0.1", "0.2", "0.3")
	add("-1.00", "1.00", "0.00")
	add("-1.00", "-2.50", "-3.50")
	add("2", "-5.00", "-3.00")
	// Go 精确和，有意偏离 Python 默认 context（prec=28, ROUND_HALF_EVEN）：
	// Python str(Decimal("123456789012345678901234567.89") + Decimal("0.01"))
	// == "123456789012345678901234567.9"。
	add("123456789012345678901234567.89", "0.01", "123456789012345678901234567.90")

	sub := func(a, b, want string) {
		t.Helper()
		if got := mustDecimal(t, a).Sub(mustDecimal(t, b)).String(); got != want {
			t.Fatalf("%s - %s = %s want %s", a, b, got, want)
		}
	}
	sub("35.00", "28.00", "7.00")
	sub("0", "35.00", "-35.00")
	sub("1.5", "2", "-0.5")

	d := mustDecimal(t, "-35.00")
	if !d.IsNegative() || d.Sign() != -1 || d.String() != "-35.00" {
		t.Fatalf("negative decimal = %+v", d)
	}
	if got := d.Abs().String(); got != "35.00" {
		t.Fatalf("abs = %s", got)
	}
	if got := d.Neg().String(); got != "35.00" {
		t.Fatalf("neg = %s", got)
	}
	if got := d.Float64(); got != -35.0 {
		t.Fatalf("float64 = %v", got)
	}
	if mustDecimal(t, "-0.00").IsNegative() || mustDecimal(t, "-0.00").Sign() != 0 {
		t.Fatal("-0.00 is not < 0")
	}
	if got := mustDecimal(t, "-0.00").Abs().String(); got != "0.00" {
		t.Fatalf("abs(-0.00) = %s", got)
	}
	if mustDecimal(t, "35").Cmp(mustDecimal(t, "35.00")) != 0 || mustDecimal(t, "35").Cmp(mustDecimal(t, "35.01")) != -1 ||
		mustDecimal(t, "-2").Cmp(mustDecimal(t, "-1.5")) != -1 || mustDecimal(t, "-2").Cmp(mustDecimal(t, "1")) != -1 {
		t.Fatal("Cmp mismatch")
	}
	if ZeroDecimal().String() != "0" || !ZeroDecimal().IsZero() {
		t.Fatal("ZeroDecimal mismatch")
	}
}
