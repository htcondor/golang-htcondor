package htcondor

import (
	"strings"
	"testing"
)

// TestSignedCountIsALiteral guards that a count command whose value carries a
// sign is stored the way HTCondor's ClassAd lexer reads it, because that
// decides whether Requirements gains a clause for the resource.
//
// The lexer folds a '-' into the number when a digit follows it immediately,
// giving a literal; a space after the sign, a second sign or a parenthesis
// leaves it the unary minus operator, and '+' is never folded
// (src/classad/lexer.cpp). condor_submit then adds
// `TARGET.Cpus >= RequestCpus` only when RequestCpus is not a literal number
// or is a literal above 1 (SubmitHash::check_requirements).
//
// Every expectation below was measured against a condor_submit oracle.
func TestSignedCountIsALiteral(t *testing.T) {
	cases := []struct {
		value  string
		clause bool
		stored string
	}{
		// Folded into a literal: not above 1, so no clause.
		{"-0", false, "0"},
		{"-1", false, "-1"},
		{"-2", false, "-2"},
		{"-1.5", false, "-1.500000000000000E+00"},
		{"-0.0", false, "-0.0"},
		{"-.5", false, "-5.000000000000000E-01"},

		// An integer too big for int64 reads back as 0, because the lexer
		// keeps the accumulator it zeroed and ignores the conversion error.
		{"-9999999999999999999999", false, "0"},

		// Not folded, so not a literal: the clause goes in.
		{"- 1", true, ""},
		{"--1", true, ""},
		{"-(1)", true, ""},
		{"-x", true, ""},
		// '+' is never folded, so even +0 takes a clause.
		{"+0", true, " +0"},
		{"+2", true, " +2"},

		// Plain literals, for the boundary either side of 1.
		{"0", false, "0"},
		{"1", false, "1"},
		{"2", true, "2"},
		{"0.5", false, "5.000000000000000E-01"},
		{"1.5", true, "1.500000000000000E+00"},
	}
	for _, c := range cases {
		sf, err := ParseSubmitFileWithOptions(
			strings.NewReader("executable = /bin/sleep\nrequest_cpus = "+c.value+"\nqueue"),
			SubmitParseOptions{})
		if err != nil {
			t.Errorf("request_cpus = %s: parse: %v", c.value, err)
			continue
		}
		ad, err := sf.MakeJobAd(JobID{Cluster: 1}, nil)
		if err != nil {
			t.Errorf("request_cpus = %s: make ad: %v", c.value, err)
			continue
		}
		req, ok := ad.Lookup("Requirements")
		if !ok {
			t.Errorf("request_cpus = %s: no Requirements", c.value)
			continue
		}
		if got := strings.Contains(req.Unparse(), "TARGET.Cpus"); got != c.clause {
			t.Errorf("request_cpus = %s: Cpus clause = %v, want %v", c.value, got, c.clause)
		}
		if c.stored == "" {
			continue
		}
		e, ok := ad.Lookup("RequestCpus")
		if !ok {
			t.Errorf("request_cpus = %s: no RequestCpus", c.value)
			continue
		}
		if got := e.Unparse(); got != c.stored {
			t.Errorf("request_cpus = %s: RequestCpus = %q, want %q", c.value, got, c.stored)
		}
	}
}
