package unparse

import "testing"

func TestSelectorWrittenRaw(t *testing.T) {
	cases := []struct {
		goText, cppText string
		want            bool
	}{
		// The blank before the dot.
		{"{ 0 .B }", "{ 0.B }", true},
		{"{ 0   .B }", "{ 0.B }", true},
		{"{ 0   .B }", "{ 0 .B }", true}, // part of the run, not all of it
		{"{ 0\t.B }", "{ 0.B }", true},
		{"0 .{ 0 .A }", "0 .{ 0.A }", true}, // only the dot inside the expression
		{"{ 0 .B }{ 0 .C }", "{ 0.B }{ 0.C }", true},
		{"{ 0.B }", "{ 0 .B }", false}, // the blank is Go's to have, not C++'s
		{"a b", "ab", false},           // a blank not before a dot
		{"a .b", "a .c", false},
		{"a .b", "a.c", false}, // a real difference alongside
		{"a .b", "", false},

		// The quotes around the name, and the escapes inside them.
		{"{ A.'0' }", "{ A.0 }", true},
		{"{ A.'a b' }", "{ A.a b }", true},
		{`{ A.'\\0' }`, `{ A.\0 }`, true},
		{`{ A.'\'0' }`, `{ A.'0 }`, true},
		{`{ A.'\\0' }`, `{ A.\\0 }`, false}, // C++ writes one backslash, not two
		{"{ A.'0',B.'0' }", "{ A.'0',B.0 }", true},
		{"{ A.0 }", "{ A.'0' }", false},
		{"{ '0',0.5 }", "{ 0,0.5 }", false}, // not after a dot
		{"{ A.'0' }", "{ A.1 }", false},
		{"{ A.'0' }", "{ A.0' }", false}, // only the opening quote went

		// Both at once.
		{"{ 0.0 .'' }", "{ 0.0. }", true},

		{"{ A.'", "{ A.", false}, // a name with no end

		// Identical text is not a difference.
		{"a .b", "a .b", false},
		{"", "", false},
	}
	for _, tc := range cases {
		if got := SelectorWrittenRaw(tc.goText, tc.cppText); got != tc.want {
			t.Errorf("SelectorWrittenRaw(%q, %q) = %v, want %v", tc.goText, tc.cppText, got, tc.want)
		}
	}
}
