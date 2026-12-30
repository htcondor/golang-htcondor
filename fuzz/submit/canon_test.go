package fuzzsubmit

import "testing"

// TestSameValue checks what the comparison forgives, and, as important, what
// it does not: a comparison that is too generous hides real findings.
func TestSameValue(t *testing.T) {
	cases := []struct {
		name, cpp, goVal string
		want             bool
	}{
		{"a stack of signs on zero", "+----0 % queue", "+---0 % queue", true},
		{"deep inside", "f({ [ a = -(-0) ] })", "f({ [ a = -0 ] })", true},
		{"zero alone", "-0", "0", true},
		{"signs on something else", "--x", "-x", false},
		{"signs on a one", "--1", "-1", false},
		{"arithmetic is not folded", "60 * 60", "3600", false},

		{"a selection from a number", "0.queue", "0 .queue", true},
		{"with another difference", "0.queue", "0 .other", false},
		{"C++ text that does not parse", "0 +", "0", false},
		{"Go text that does not parse", "0 .queue", "0.queue", false},
		{"a blank inside a string", `"a.b"`, `"a .b"`, false},
	}
	for _, tc := range cases {
		if got := sameValue(tc.cpp, tc.goVal); got != tc.want {
			t.Errorf("%s: sameValue(%q, %q) = %v, want %v", tc.name, tc.cpp, tc.goVal, got, tc.want)
		}
	}
}
