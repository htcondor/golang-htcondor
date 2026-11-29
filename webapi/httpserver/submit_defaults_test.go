package httpserver

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/htcondor/golang-htcondor/webapi/appolicy"
)

// descendants is every span under parent, at any depth, named name.
func (st spanTree) descendants(parent sdktrace.ReadOnlySpan, name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, list := range st.children(parent) {
		for _, s := range list {
			if s.Name() == name {
				out = append(out, s)
			}
			out = append(out, st.descendants(s, name)...)
		}
	}
	return out
}

// A submission to an access point whose policy is not cached asks its
// schedd for the four request defaults -- one DC_CONFIG_VAL each -- and
// nothing more before the job goes in. The rest of the policy is read
// after, outside the request's trace: one ?names, and then only the knobs
// the schedd has.
func TestColdSubmitAsksOnlyForRequestDefaults(t *testing.T) {
	f := twoOwnerScheddServer(t)
	f.schedd.SetConfig(map[string]string{
		"JOB_DEFAULT_REQUESTMEMORY":   "3072",
		"JOB_DEFAULT_REQUESTCPUS":     "1",
		"MAX_JOBS_PER_OWNER":          "50000",
		"SUBMIT_REQUIREMENT_NAMES":    "A B",
		"SUBMIT_REQUIREMENT_A":        "true",
		"SUBMIT_REQUIREMENT_A_REASON": `"a"`,
		"SUBMIT_REQUIREMENT_B":        "true",
	})
	rec := installSpanRecorder(t, true)

	w, _ := postSubmitTraced(t, f, "executable = /bin/true\ntransfer_executable = false\nqueue\n")
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: status %d: %s", w.Code, w.Body.String())
	}

	st := spanTree{spans: rec.Ended()}
	var root sdktrace.ReadOnlySpan
	for _, s := range st.spans {
		if s.Name() == "POST /api/v1/jobs" {
			root = s
		}
	}
	if root == nil {
		t.Fatalf("no server span; spans: %v", spanNamesOf(st.spans))
	}
	job := st.one(t, root, "submit.job")
	defaults := st.one(t, job, "submit.defaults")
	if got := len(st.descendants(defaults, "cedar.command DC_CONFIG_VAL")); got != len(appolicy.RequestDefaultKnobs) {
		t.Errorf("submit.defaults made %d DC_CONFIG_VAL commands, want %d", got, len(appolicy.RequestDefaultKnobs))
	}
	if got := len(st.descendants(root, "cedar.command DC_CONFIG_VAL")); got != len(appolicy.RequestDefaultKnobs) {
		t.Errorf("the request's trace holds %d DC_CONFIG_VAL commands, want only the submission's %d",
			got, len(appolicy.RequestDefaultKnobs))
	}
	remote := st.one(t, job, "submit.remote")
	if remote.StartTime().Before(defaults.EndTime()) {
		t.Error("submit.remote started before submit.defaults ended")
	}

	var memory string
	for _, j := range f.schedd.SubmittedJobs() {
		if v, ok := j.Attrs["RequestMemory"]; ok {
			memory = v
		}
	}
	if memory != "3072" {
		t.Errorf("RequestMemory = %q, want the access point's 3072", memory)
	}

	// The background reading: the listing, then what it lists.
	deadline := time.Now().Add(10 * time.Second)
	var refresh sdktrace.ReadOnlySpan
	for refresh == nil {
		for _, s := range rec.Ended() {
			if s.Name() == "appolicy.refresh" {
				refresh = s
			}
		}
		if refresh == nil {
			if time.Now().After(deadline) {
				t.Fatalf("the rest of the policy was never read; reads: %v", f.schedd.ConfigReads())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if refresh.Parent().IsValid() || len(refresh.Links()) != 1 ||
		refresh.Links()[0].SpanContext.TraceID() != root.SpanContext().TraceID() {
		t.Errorf("appolicy.refresh: parent %v, links %v; want a root linked to the request", refresh.Parent(), refresh.Links())
	}
	reads := f.schedd.ConfigReads()
	listings := 0
	for _, r := range reads {
		if strings.HasPrefix(r, "?names:") {
			listings++
		}
	}
	if listings != 1 {
		t.Errorf("%d ?names listings, want 1: %v", listings, reads)
	}
	for _, want := range []string{"MAX_JOBS_PER_OWNER", "SUBMIT_REQUIREMENT_NAMES", "SUBMIT_REQUIREMENT_A_REASON"} {
		if !slices.Contains(reads, want) {
			t.Errorf("the reading never asked for %s: %v", want, reads)
		}
	}
	for _, absent := range []string{"SUBMIT_REQUIREMENT_B_REASON", "SUBMIT_REQUIREMENT_A_IS_WARNING", "MAX_JOBS_SUBMITTED"} {
		if slices.Contains(reads, absent) {
			t.Errorf("the reading asked for %s, which the schedd does not have: %v", absent, reads)
		}
	}
	for _, name := range appolicy.RequestDefaultKnobs {
		n := 0
		for _, r := range reads {
			if r == name {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s asked %d times, want once", name, n)
		}
	}
}
