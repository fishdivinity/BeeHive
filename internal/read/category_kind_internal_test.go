package read

import "testing"

func TestNormalizeCategoryKind(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"expense":  "expense",
		"income":   "income",
		"transfer": "transfer",
		"17":       "expense",
		"Expense":  "expense",
		" income ": "expense",
		"":         "expense",
		"支出":       "expense",
		"unknown":  "expense",
		"TRANSFER": "expense",
	}
	for in, want := range cases {
		if got := normalizeCategoryKind(in); got != want {
			t.Errorf("normalizeCategoryKind(%q) = %q, want %q", in, got, want)
		}
	}
}
