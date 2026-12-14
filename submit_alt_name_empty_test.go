package htcondor

import (
	"strings"
	"testing"
)

// requestMemoryOf submits body and returns what RequestMemory came out as.
func requestMemoryOf(t *testing.T, body string) string {
	t.Helper()
	sf, err := ParseSubmitFileWithOptions(
		strings.NewReader("executable = /bin/sleep\n"+body+"queue"), SubmitParseOptions{})
	if err != nil {
		t.Fatalf("%q: parse: %v", body, err)
	}
	ad, err := sf.MakeJobAd(JobID{Cluster: 1}, nil)
	if err != nil {
		t.Fatalf("%q: make ad: %v", body, err)
	}
	e, ok := ad.Lookup("RequestMemory")
	if !ok {
		return "<unset>"
	}
	return e.Unparse()
}

// TestEmptyPrimarySuppressesTheAltName guards submit_param's order: the
// submit command's own name is consulted for EXISTENCE first, and only if it
// was never assigned does the job attribute's name get a say. Emptiness is
// judged afterwards, on whichever name was picked.
//
// Written instead as two "is it set and non-empty" lookups, an empty primary
// reads as absent and the alternate answers in its place -- so
// `requestmemory = 7` with `request_memory =` came out as 7 where
// condor_submit leaves the attribute unset and the configured default
// applies.
//
// The expectations are relative to that default rather than to the literal
// 128, so the test says what it means and survives a change to
// JOB_DEFAULT_REQUESTMEMORY.
func TestEmptyPrimarySuppressesTheAltName(t *testing.T) {
	def := requestMemoryOf(t, "")
	if def == "<unset>" || def == "" {
		t.Fatalf("no configured default to compare against, got %q", def)
	}

	// An assigned-but-empty primary suppresses the alternate entirely, in
	// either order, so the default stands.
	for _, body := range []string{
		"requestmemory = 0\nrequest_memory =\n",
		"request_memory =\nrequestmemory = 0\n",
		"requestmemory = 7\nrequest_memory =\n",
	} {
		if got := requestMemoryOf(t, body); got != def {
			t.Errorf("%q: RequestMemory = %s, want the default %s", body, got, def)
		}
	}

	// A primary that was assigned a value still wins over the alternate,
	// whichever order they appear in.
	for _, c := range []struct{ body, want string }{
		{"requestmemory = 7\nrequest_memory = 9\n", "9"},
		{"request_memory = 9\nrequestmemory = 7\n", "9"},
		{"requestmemory =\nrequest_memory = 9\n", "9"},
	} {
		if got := requestMemoryOf(t, c.body); got != c.want {
			t.Errorf("%q: RequestMemory = %s, want %s", c.body, got, c.want)
		}
	}

	// With no primary at all the alternate answers, empty or not.
	if got := requestMemoryOf(t, "requestmemory = 0\n"); got != "0" {
		t.Errorf("alt name alone: RequestMemory = %s, want 0", got)
	}
	if got := requestMemoryOf(t, "requestmemory =\n"); got != def {
		t.Errorf("empty alt name alone: RequestMemory = %s, want the default %s", got, def)
	}
}
