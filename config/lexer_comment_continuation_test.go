package config

import (
	"slices"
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

// TestCommentDoesNotContinueItsOwnLine pins the other half of the '#' and '\'
// interaction: a line that BEGINS with '#' loses its trailing backslash and
// stops there, instead of swallowing the line after it.
//
// getline_implementation sets in_comment only when the '#' is the first
// character of the physical line (`line_ptr == buf`), and
// CONFIG_GETLINE_OPT_COMMENT_DOESNT_CONTINUE then returns the line with the
// backslash removed -- "a comment that has continuation is likely to be an
// error". Continuing it instead glued the next line onto the comment, where
// it was skipped along with it, so an item list lost items.
//
// A '#' part-way into a line is not a comment and is not covered by the rule;
// the cases below pin that too.
func TestCommentDoesNotContinueItsOwnLine(t *testing.T) {
	t.Run("item list", func(t *testing.T) {
		cases := map[string]struct {
			in   string
			want []string
		}{
			"commented continuation inside the list": {
				in:   "queue in (\n#0\\\n0 0\n)\n",
				want: []string{"0", "0"},
			},
			"an indented comment is still a comment": {
				in:   "queue in (\n  #a\\\nb c\n)\n",
				want: []string{"b", "c"},
			},
			"an ordinary continuation still joins": {
				in:   "queue in (\na\\\nb c\n)\n",
				want: []string{"ab", "c"},
			},
			"a hash part-way in is not a comment": {
				in:   "queue in (\nx#a\\\nb c\n)\n",
				want: []string{"x#ab", "c"},
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				stmts, err := parseQueueStatements(tc.in)
				if err != nil {
					t.Fatalf("parsing %q: %v", tc.in, err)
				}
				qs, ok := stmts[len(stmts)-1].(*QueueStatement)
				if !ok {
					t.Fatalf("parsing %q: last statement is %T, want *QueueStatement", tc.in, stmts[len(stmts)-1])
				}
				if !slices.Equal(qs.Items, tc.want) {
					t.Errorf("items = %q, want %q", qs.Items, tc.want)
				}
			})
		}
	})

	// A value whose text happens to start with '#' is not a comment: the
	// physical line starts at the key, so the continuation is ordinary.
	t.Run("value starting with a hash still continues", func(t *testing.T) {
		cfg, err := NewFromReader(strings.NewReader("X = #a\\\nb\n"))
		if err != nil {
			t.Fatalf("parsing: %v", err)
		}
		if got, _ := cfg.Get("X"); got != "#ab" {
			t.Errorf("X = %q, want %q", got, "#ab")
		}
	})
}
