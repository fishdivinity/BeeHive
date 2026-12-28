package backup

import (
	"strings"
	"testing"
	"time"
)

// 快速手写冒烟用例；真实 APScheduler 3.11.2 的比对见 cron_oracle_test.go 的冻结语料。
func TestCronNextSmoke(t *testing.T) {
	utc := time.UTC
	cases := []struct {
		expr string
		now  time.Time
		want string // RFC3339; "" 表示无匹配
	}{
		{"* * * * *", time.Date(2026, 6, 2, 0, 0, 30, 0, utc), "2026-06-02T00:01:00Z"},
		{"0 0 * * *", time.Date(2026, 6, 2, 0, 0, 0, 0, utc), "2026-06-02T00:00:00Z"},
		{"*/15 * * * *", time.Date(2026, 6, 2, 0, 7, 0, 0, utc), "2026-06-02T00:15:00Z"},
		{"0 4 * * mon-fri", time.Date(2026, 6, 6, 12, 0, 0, 0, utc), "2026-06-08T04:00:00Z"},
		{"5,10 0-2 1,15 * *", time.Date(2026, 6, 2, 0, 0, 0, 0, utc), "2026-06-15T00:05:00Z"},
		{"0 0 1 * mon", time.Date(2026, 6, 1, 0, 0, 0, 0, utc), "2026-06-01T00:00:00Z"},
		{"0 0 1 * mon", time.Date(2026, 6, 2, 0, 0, 0, 0, utc), "2027-02-01T00:00:00Z"},
		{"0 0 * * mon", time.Date(2026, 6, 2, 0, 0, 0, 0, utc), "2026-06-08T00:00:00Z"},
		{"0 0 * * 0", time.Date(2026, 6, 2, 0, 0, 0, 0, utc), "2026-06-08T00:00:00Z"},
		{"5/2 * * * *", time.Date(2026, 6, 2, 0, 4, 0, 0, utc), "2026-06-02T00:05:00Z"},
		{"5/2 * * * *", time.Date(2026, 6, 2, 0, 5, 30, 0, utc), "2026-06-02T00:07:00Z"},
		{"* * * jan-mar mon-fri", time.Date(2026, 3, 31, 23, 59, 30, 0, utc), "2027-01-01T00:00:00Z"},
		{"0 0 last * *", time.Date(2026, 2, 10, 0, 0, 0, 0, utc), "2026-02-28T00:00:00Z"},
		{"0 0 last * *", time.Date(2028, 2, 10, 0, 0, 0, 0, utc), "2028-02-29T00:00:00Z"},
		{"0 0 31 2 *", time.Date(2026, 2, 10, 0, 0, 0, 0, utc), ""},
	}
	for _, tc := range cases {
		expr, err := ParseCrontab(tc.expr)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.expr, err)
		}
		got, ok := expr.Next(tc.now, utc)
		if tc.want == "" {
			if ok {
				t.Fatalf("%q after %s = %s, want no match", tc.expr, tc.now, got)
			}
			continue
		}
		want, _ := time.Parse(time.RFC3339, tc.want)
		if !ok || !got.Equal(want) {
			t.Fatalf("%q after %s = %v ok=%v, want %s", tc.expr, tc.now, got, ok, want)
		}
	}
}

func TestCronValidationMessages(t *testing.T) {
	cases := map[string]string{
		"not a cron":        "Wrong number of fields; got 3, expected 5",
		"* * * *":           "Wrong number of fields; got 4, expected 5",
		"* * * * * *":       "Wrong number of fields; got 6, expected 5",
		"@daily":            "Wrong number of fields; got 1, expected 5",
		"60 * * * *":        "the last value (60) is higher than the maximum value (59)",
		"* * * * 7":         "the last value (7) is higher than the maximum value (6)",
		"*/0 * * * *":       "Increment must be higher than 0",
		"5-2 * * * *":       "The minimum value in a range must not be higher than the maximum",
		"1,,2 * * * *":      `Unrecognized expression "" for field "minute"`,
		" 0 4 * * * extra ": "Wrong number of fields; got 6, expected 5",
	}
	for expr, want := range cases {
		_, err := ParseCrontab(expr)
		if err == nil {
			t.Fatalf("parse %q unexpectedly succeeded", expr)
		}
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("parse %q error = %q, want contains %q", expr, err.Error(), want)
		}
	}
	for _, expr := range []string{"*/15 * * * *", " 0 4 * * * ", "0 0 last * *", "0 0 * * mon,wed,fri", "0 0 1-31/2 * *", "* * * jan-mar mon-fri"} {
		if _, err := ParseCrontab(expr); err != nil {
			t.Fatalf("parse %q unexpectedly failed: %v", expr, err)
		}
	}
}
