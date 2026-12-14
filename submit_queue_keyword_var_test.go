package htcondor

import (
	"strings"
	"testing"
)

// TestQueueVariableMayBeAKeyword guards that a queue loop variable can be
// named after a configuration keyword.
//
// condor_submit never tokenizes a queue line with the configuration grammar:
// parse_q_args hands the whole line to parse_queue_args, which looks for
// `from`, `in` and `matching` and splits everything before them on
// whitespace and commas. So `use`, `if` and `include` are ordinary names
// there. Reading the line with the config lexer, `queue use in (a b)`
// produced one job instead of two, and `queue if in (a b)` was a syntax
// error outright.
//
// The counts were measured against a condor_submit oracle.
func TestQueueVariableMayBeAKeyword(t *testing.T) {
	for _, c := range []struct {
		queue string
		procs int
	}{
		{"queue use in (a b)", 2},
		{"queue USE in (a b)", 2},
		{"queue if in (a b)", 2},
		{"queue include in (a b)", 2},
		{"queue error in (a b)", 2},
		{"queue true in (a b)", 2},
		{"queue use,x in (a b)", 2},
		{"queue 2 use in (a b)", 4},
		{"queue use in 0 00", 2},
		{"queue use in (a)", 1},
		// Unaffected, as a control.
		{"queue x in (a b)", 2},
		{"queue usex in (a b)", 2},
		{"queue 2", 2},
	} {
		sf, err := ParseSubmitFileWithOptions(
			strings.NewReader("executable = /bin/sleep\n"+c.queue), SubmitParseOptions{})
		if err != nil {
			t.Errorf("%q: parse: %v", c.queue, err)
			continue
		}
		n := 0
		for _, err := range sf.SubmitEach(1) {
			if err != nil {
				t.Errorf("%q: submit: %v", c.queue, err)
				break
			}
			n++
		}
		if n != c.procs {
			t.Errorf("%q: %d procs, want %d", c.queue, n, c.procs)
		}
	}

	// The three queue keywords keep their meaning: parse_queue_args looks
	// for them before it takes the rest as names, so `queue in (a b)` is
	// still the variable-less form rather than a variable called "in".
	sf, err := ParseSubmitFileWithOptions(
		strings.NewReader("executable = /bin/sleep\nqueue in (a b)"), SubmitParseOptions{})
	if err != nil {
		t.Fatalf("queue in (a b): parse: %v", err)
	}
	n := 0
	for _, err := range sf.SubmitEach(1) {
		if err != nil {
			t.Fatalf("queue in (a b): submit: %v", err)
		}
		n++
	}
	if n != 2 {
		t.Errorf("queue in (a b): %d procs, want 2", n)
	}
}
