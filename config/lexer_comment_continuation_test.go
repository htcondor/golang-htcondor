package config

import (
	"strings"
	"testing"
)

// TestCommentedContinuationKeepsItsLastByte pins the odd half of
// getline_implementation: a continuation line that begins with '#' is NOT
// dropped and is NOT kept whole -- it collapses to its last byte.
//
// HTCondor means to treat it as whitespace; the comment above the code says
// so. What it does is `ptr = end_ptr-1`, which points at the final character
// rather than past it, and copies from there. These cases are what that
// produces, each confirmed against the C++ parser.
//
// The values are in config syntax rather than submit syntax because this is
// the config lexer; the submit side reaches the same function.
func TestCommentedContinuationKeepsItsLastByte(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"one character":          {"X = a\\\n#c\n", "ac"},
		"several, only the last": {"X = a\\\n#cde\n", "ae"},
		"nothing after the hash": {"X = a\\\n#\n", "a#"},
		"trailing space trimmed": {"X = a\\\n#  cd  \n", "ad"},
		"indented":               {"X = a\\\n   #cde\n", "ae"},
		// The kept byte is a backslash, so the line goes on continuing:
		// HTCondor clears in_comment when it clips, and the
		// comment-does-not-continue rule is only for an opening line.
		"clipped to a backslash": {"X = a\\\n#cd\\\ne\n", "ae"},
		"two commented in a row": {"X = a\\\n#c\\\n#de\n", "ae"},
		// The first line left nothing behind, which is still the line
		// that opened this one -- so the '#' line is a continuation and
		// clips like any other.
		"opening line was empty": {"X = \\\n#c\n", "c"},
		// end_ptr-1 is a char* decrement, so a multi-byte character is
		// cut in half and the trailing byte is what survives. The stored
		// value is not valid UTF-8, and that is what HTCondor stores.
		"multi-byte, last BYTE": {"X = a\\\n#cdé\n", "a\xa9"},
		// Not a continuation at all: '#' only means comment at the start
		// of a line.
		"hash inside a value": {"X = a#b\n", "a#b"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := NewFromReader(strings.NewReader(tc.in))
			if err != nil {
				t.Fatalf("parsing %q: %v", tc.in, err)
			}
			got, _ := cfg.Get("X")
			if got != tc.want {
				t.Errorf("X = %q, want %q", got, tc.want)
			}
		})
	}
}
