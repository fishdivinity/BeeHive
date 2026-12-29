package importdata

import (
	"errors"
	"strconv"
	"strings"
	"testing"
)

func TestDecimalRejectsExtremeExponent(t *testing.T) {
	over := MaxDecimalExponent + 1
	for _, in := range []string{
		"1e" + strconv.Itoa(over),
		"1e-" + strconv.Itoa(over),
		"-1e+" + strconv.Itoa(over),
		"1e999999999",
		"1e-999999999",
		"0e" + strconv.Itoa(over),
		"0e-" + strconv.Itoa(over),
		".5e" + strconv.Itoa(over),
	} {
		if _, err := ParseDecimal(in); !errors.Is(err, ErrInvalidDecimal) {
			t.Fatalf("ParseDecimal(%q) err = %v want ErrInvalidDecimal", in, err)
		}
	}
}

func TestDecimalRejectsOversizedPrecision(t *testing.T) {
	tooLong := strings.Repeat("9", MaxDecimalDigits+1)
	for _, in := range []string{
		tooLong,
		"-" + tooLong,
		tooLong + ".0",
		"0" + tooLong,
		"1." + strings.Repeat("0", MaxDecimalDigits) + "1",
	} {
		if _, err := ParseDecimal(in); !errors.Is(err, ErrInvalidDecimal) {
			t.Fatalf("ParseDecimal(%q) err = %v want ErrInvalidDecimal", in, err)
		}
	}
}

func TestDecimalAcceptsBoundaryValuesAndBoundedAlignment(t *testing.T) {
	maxDigits := strings.Repeat("9", MaxDecimalDigits)
	if got := mustDecimal(t, maxDigits).String(); got != maxDigits {
		t.Fatalf("max precision roundtrip len = %d", len(got))
	}
	if got := mustDecimal(t, "0"+maxDigits).String(); got != maxDigits {
		t.Fatalf("leading zeros must not count toward precision: len=%d", len(got))
	}
	hi := mustDecimal(t, maxDigits+"e"+strconv.Itoa(MaxDecimalExponent))
	lo := mustDecimal(t, "1e-"+strconv.Itoa(MaxDecimalExponent))
	if hi.Add(ZeroDecimal()).Sign() != 1 || lo.Sign() != 1 {
		t.Fatal("boundary values should parse as positive")
	}
	sum := hi.Add(lo)
	if sum.Sign() != 1 || sum.Cmp(hi) <= 0 {
		t.Fatalf("aligned sum sign/cmps = %d/%d", sum.Sign(), sum.Cmp(hi))
	}
	if got := len(sum.coeff.String()); got > MaxDecimalAlignedDigits {
		t.Fatalf("aligned coefficient digits = %d, limit = %d", got, MaxDecimalAlignedDigits)
	}
}

func TestParseAmountRejectsExtremeExponent(t *testing.T) {
	over := "1e" + strconv.Itoa(MaxDecimalExponent+1)
	if _, _, err := ParseAmount(over, true); err == nil {
		t.Fatalf("ParseAmount(%q) should fail", over)
	}
	if got, _, err := ParseAmount("12.50", true); err != nil || got.String() != "12.50" {
		t.Fatalf("ordinary amount = %v err=%v", got, err)
	}
}

func TestApplyMappingReportsExtremeExponentAsParseError(t *testing.T) {
	mapping := ImportFieldMapping{
		TxType: new("类型"), Amount: new("金额"), HappenedAt: new("时间"), CategoryName: new("分类"),
		Tags: []string{}, StripCurrencySymbols: true,
	}
	rows := []ParsedRow{{
		RowNumber: 2,
		Cells: map[string]string{
			"类型": "支出",
			"金额": "1e1000000000",
			"时间": "2026-01-02 08:00:00",
			"分类": "餐饮",
		},
		RawLine: "支出,1e1000000000,2026-01-02 08:00:00,餐饮",
	}}
	txs, errs, _ := ApplyMapping(rows, mapping)
	if len(txs) != 0 || len(errs) != 1 {
		t.Fatalf("txs=%d errs=%+v, want one parse error", len(txs), errs)
	}
	if errs[0].Code != "PARSE_INVALID_FIELD" || errs[0].FieldName == nil || *errs[0].FieldName != "amount" {
		t.Fatalf("parse error = %+v", errs[0])
	}
}
