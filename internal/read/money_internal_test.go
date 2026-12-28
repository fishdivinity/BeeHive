package read

import (
	"math"
	"testing"
)

func TestRoundCurrencyAmount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		{name: "binary tail 0.1+0.2", in: 0.1 + 0.2, want: 0.3},
		{name: "binary tail 0.1+0.7", in: 0.1 + 0.7, want: 0.8},
		{name: "negative tail -0.1-0.7", in: -0.1 - 0.7, want: -0.8},
		{name: "half up 1.005", in: 1.005, want: 1.01},
		{name: "half up -1.005", in: -1.005, want: -1.01},
		{name: "half up 2.675", in: 2.675, want: 2.68},
		{name: "half up 0.615", in: 0.615, want: 0.62},
		{name: "half up 0.125", in: 0.125, want: 0.13},
		{name: "half up 0.135", in: 0.135, want: 0.14},
		{name: "half up 0.005", in: 0.005, want: 0.01},
		{name: "half up -0.005", in: -0.005, want: -0.01},
		{name: "below half 0.0049", in: 0.0049, want: 0},
		{name: "below half -0.0049", in: -0.0049, want: 0},
		{name: "tiny negative -0.0001", in: -0.0001, want: 0},
		{name: "negative zero", in: math.Copysign(0, -1), want: 0},
		{name: "positive zero", in: 0, want: 0},
		{name: "two thirds", in: 2.0 / 3.0, want: 0.67},
		{name: "negative two thirds", in: -2.0 / 3.0, want: -0.67},
		{name: "integer valued float", in: 42, want: 42},
		{name: "fractional amount of zero-decimal currency kept", in: 100.50, want: 100.5},
		{name: "KRW-like SUM tail", in: 1000.4 + 0.1 + 0.2, want: 1000.7},
		{name: "scientific small 1e-5", in: 1e-5, want: 0},
		{name: "scientific small 1e-3", in: 1e-3, want: 0},
		{name: "scientific small 1e-2", in: 1e-2, want: 0.01},
		{name: "scientific large 1e15", in: 1e15, want: 1e15},
		{name: "scientific large 1e16", in: 1e16, want: 1e16},
		{name: "scientific large 1.2345678901234568e20", in: 1.2345678901234568e20, want: 1.2345678901234568e20},
		{name: "max float64", in: math.MaxFloat64, want: math.MaxFloat64},
		{name: "smallest nonzero float64", in: math.SmallestNonzeroFloat64, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := roundCurrencyAmount(tc.in)
			if got != tc.want {
				t.Fatalf("roundCurrencyAmount(%v) = %v, want %v", tc.in, got, tc.want)
			}
			if tc.want == 0 && math.Signbit(got) {
				t.Fatalf("roundCurrencyAmount(%v) = -0.0, want +0.0", tc.in)
			}
		})
	}
}

func TestRoundCurrencyAmountNonFinite(t *testing.T) {
	t.Parallel()
	if got := roundCurrencyAmount(math.Inf(1)); !math.IsInf(got, 1) {
		t.Fatalf("+Inf -> %v, want +Inf", got)
	}
	if got := roundCurrencyAmount(math.Inf(-1)); !math.IsInf(got, -1) {
		t.Fatalf("-Inf -> %v, want -Inf", got)
	}
	if got := roundCurrencyAmount(math.NaN()); !math.IsNaN(got) {
		t.Fatalf("NaN -> %v, want NaN", got)
	}
}
