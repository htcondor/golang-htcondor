package htcondor

import (
	"strings"
	"testing"
)

// TestItemListIsExpandedBeforeItIsSplit pins that an inline `queue ... in (...)`
// list is expanded as one piece of text and cut afterwards, rather than cut
// first and expanded piece by piece. The two differ whenever expanding changes
// where the cuts fall, which the fuzzer found with `queue in(0 $())`: the
// empty macro was one item here and none under condor_submit.
//
// Every expectation was measured against HTCondor's own parser (SubmitHash).
func TestItemListIsExpandedBeforeItIsSplit(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{{
		name: "a macro expanding to nothing is no item",
		src:  "A=\nqueue in(0 $(A))",
		want: []string{`"0"`},
	}, {
		name: "an undefined macro is no item",
		src:  "queue in(0 $(nosuch))",
		want: []string{`"0"`},
	}, {
		name: "an empty reference is no item",
		src:  "queue in(0 $())",
		want: []string{`"0"`},
	}, {
		name: "an empty reference first is no item",
		src:  "queue in($() 0)",
		want: []string{`"0"`},
	}, {
		name: "every item empty leaves the one that is not",
		src:  "queue in($() $() z)",
		want: []string{`"z"`},
	}, {
		name: "a macro holding two words is two items",
		src:  "A=x y\nqueue in($(A) b)",
		want: []string{`"x"`, `"y"`, `"b"`},
	}, {
		name: "a macro holding a comma list is two items",
		src:  "A=x,y\nqueue in($(A) b)",
		want: []string{`"x"`, `"y"`, `"b"`},
	}, {
		name: "a macro holding one word is one item",
		src:  "A=x\nqueue in($(A) b)",
		want: []string{`"x"`, `"b"`},
	}, {
		name: "an empty macro inside a word splits nothing",
		src:  "queue in(a$()b c)",
		want: []string{`"ab"`, `"c"`},
	}, {
		name: "a list with no macros is unchanged",
		src:  "queue in(0 1)",
		want: []string{`"0"`, `"1"`},
	}}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := argsOf(t, "executable = /bin/sleep\narguments = $(item)\n"+c.src+"\n")
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("%q queued %v, want %v", c.src, got, c.want)
			}
		})
	}
}

// TestFromRowIsExpandedBeforeItIsSplitIntoColumns pins the same rule for an
// inline `from` list. A `from` row is cut into columns rather than items, but
// it is expanded first all the same, so a macro that expands to nothing is
// gone before the column split looks for separators.
//
// Leaving the row unexpanded put `$()` in front of the first column's
// separator, which made the row one column of ` 0` instead of `0`:
// `queue B from($() 0)` named the executable `0 0` rather than `00`.
//
// Every expectation was measured against HTCondor's own parser (SubmitHash).
func TestFromRowIsExpandedBeforeItIsSplitIntoColumns(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want []string
	}{{
		name: "an empty reference leaves no separator behind",
		src:  "queue B from($() 0)",
		want: []string{`"0"`},
	}, {
		name: "the row is still one row, however many words it holds",
		src:  "A=x y\nqueue B from($(A))",
		want: []string{`"x y"`},
	}, {
		// An empty value is not the empty string: an empty `arguments`
		// writes no Args attribute at all, on either side.
		name: "a macro expanding to nothing empties the row",
		src:  "queue B from($())",
		want: []string{"<no Args>"},
	}, {
		name: "a row with no macros is unchanged",
		src:  "queue B from(a b)",
		want: []string{`"a b"`},
	}}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := argsOf(t, "executable = /bin/sleep\narguments = $(B)\n"+c.src+"\n")
			if strings.Join(got, "|") != strings.Join(c.want, "|") {
				t.Errorf("%q queued %v, want %v", c.src, got, c.want)
			}
		})
	}
}

// TestFromRowColumnsComeOutOfTheExpandedRow pins that the column split runs on
// the expanded row, so an expansion that introduces a separator introduces a
// column boundary with it.
func TestFromRowColumnsComeOutOfTheExpandedRow(t *testing.T) {
	got := argsOf(t, "executable = /bin/sleep\narguments = [$(B)][$(C)]\nqueue B,C from($() a b)\n")
	if want := `"[a][b]"`; len(got) != 1 || got[0] != want {
		t.Errorf("queued %v, want [%s]", got, want)
	}
}

// TestContinuedItemListIsNotExpanded pins that a list continued onto following
// lines is NOT expanded. condor_submit expands the queue line's arguments and
// then reads the continuation lines with getline_trim; nothing expands those
// afterwards, so the macro reference iterates as the text it was written as --
// and only expands later, if the value it lands in is itself expanded.
//
// Expanding them here cut `$(D)` into as many items as D had words, which
// turned one job into two.
func TestContinuedItemListIsNotExpanded(t *testing.T) {
	for _, kw := range []string{"in", "from"} {
		t.Run(kw, func(t *testing.T) {
			got := argsOf(t, "executable = /bin/sleep\nD = x y\narguments = [$(B)]\nqueue B "+kw+" (\n$(D)\n)\n")
			if want := `"[x y]"`; len(got) != 1 || got[0] != want {
				t.Errorf("queued %v, want [%s]", got, want)
			}
		})
	}
}
