package source

import (
	"strings"
	"testing"
)

func TestParsePosition(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  float64
		ok    bool
	}{
		{"3", 3, true}, {" 0.5 ", 0.5, true}, {"0", 0, true}, {"\t12\n", 12, true},
		{"2.50", 2.5, true}, {"007", 7, true},
		{"", 0, false}, {"1-3", 0, false}, {"Book 2", 0, false},
		// strconv.ParseFloat's other spellings are no position.
		{"1e1", 0, false}, {"1e999", 0, false}, {"-1", 0, false}, {"+1", 0, false},
		{"NaN", 0, false}, {"nan", 0, false}, {"Inf", 0, false}, {"+Inf", 0, false}, {"infinity", 0, false},
		{"0x1p3", 0, false}, {"0x10", 0, false}, {"1_0", 0, false},
		{".5", 0, false}, {"5.", 0, false}, {"1.2.3", 0, false}, {"1,5", 0, false},
		{"\u0663", 0, false}, // an Arabic-Indic digit
		{strings.Repeat("9", 400), 0, false},
	} {
		if got, ok := ParsePosition(tc.value); got != tc.want || ok != tc.ok {
			t.Errorf("ParsePosition(%q) = (%v, %t), want (%v, %t)", tc.value, got, ok, tc.want, tc.ok)
		}
	}
}
