package httpserver

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/internal/fakemirror"
)

// backslashAttrs are string attributes ending in a backslash, as a submit
// file spells them, with the string the job ad holds. Submit sends them in
// old ClassAd syntax, so the schedd's job queue log and history file carry
// "C:\", which the mirror's readers parse with classad.ParseOld.
var backslashAttrs = []struct{ attr, submit, want string }{
	{"EscTrailing", `"C:\"`, `C:\`},
	{"EscDoubleTrailing", `"a\\"`, `a\\`},
	{"EscPathTrailing", `"D:\data\"`, `D:\data\`},
}

// TestTrailingBackslashReadsBackFromTheMirror: a string ending in a
// backslash, submitted through the API, reads back unchanged from the
// htcondordb mirror's queue and history, where the rows are old ClassAd
// text. The schedd holds neither the job nor its record, so every answer
// is the mirror's.
func TestTrailingBackslashReadsBackFromTheMirror(t *testing.T) {
	f, m := mirrorFixture(t, fakemirror.Options{})
	alice := f.bearer(t, "alice")

	var sub strings.Builder
	sub.WriteString("executable = /bin/true\ntransfer_executable = false\n")
	for _, a := range backslashAttrs {
		fmt.Fprintf(&sub, "MY.%s = %s\n", a.attr, a.submit)
	}
	sub.WriteString("queue\n")
	body, err := json.Marshal(JobSubmitRequest{SubmitFile: sub.String()})
	if err != nil {
		t.Fatal(err)
	}
	if w := f.do(t, http.MethodPost, "/api/v1/jobs", string(body), alice); w.Code != http.StatusCreated {
		t.Fatalf("submit: status %d: %s", w.Code, w.Body.String())
	}

	// The job as the schedd logs it: the cluster ad's attributes, then the
	// proc's, each as the SetAttribute text the client sent.
	var cluster int
	attrs := map[string]string{}
	submitted := f.schedd.SubmittedJobs()
	for _, s := range submitted {
		if s.Proc == 0 {
			cluster = s.Cluster
		}
	}
	for _, proc := range []int{-1, 0} {
		for _, s := range submitted {
			if s.Cluster == cluster && s.Proc == proc {
				maps.Copy(attrs, s.Attrs)
			}
		}
	}
	for _, a := range backslashAttrs {
		if got := attrs[a.attr]; got != a.submit {
			t.Errorf("Submit sent %s = %s, want %s", a.attr, got, a.submit)
		}
	}
	now := time.Now().Unix()
	attrs["Owner"] = `"alice"`
	attrs["ClusterId"] = fmt.Sprint(cluster)
	attrs["ProcId"] = "0"
	logged := func(extra map[string]string) string {
		all := maps.Clone(attrs)
		maps.Copy(all, extra)
		var b strings.Builder
		for _, k := range slices.Sorted(maps.Keys(all)) {
			fmt.Fprintf(&b, "%s = %s\n", k, all[k])
		}
		return b.String()
	}
	m.Put(t, "jobs", fmt.Sprintf("%d.0", cluster), logged(map[string]string{"JobStatus": "1"}))
	m.Append(t, "history", logged(map[string]string{
		"JobStatus":          "4",
		"EnteredHistoryTime": fmt.Sprint(now),
		"CompletionDate":     fmt.Sprint(now),
	}))

	constraint := fmt.Sprintf("constraint=ClusterId%%3D%%3D%d&projection=*", cluster)
	for _, read := range []struct{ path, key string }{
		{"/api/v1/jobs?" + constraint, "jobs"},
		{"/api/v1/jobs/archive?" + constraint, "ads"},
	} {
		w := f.do(t, http.MethodGet, read.path, "", alice)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d: %s", read.path, w.Code, w.Body.String())
		}
		var resp map[string]json.RawMessage
		var ads []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET %s: decoding %s: %v", read.path, w.Body.String(), err)
		}
		if err := json.Unmarshal(resp[read.key], &ads); err != nil || len(ads) != 1 {
			t.Fatalf("GET %s: %q holds %d ads (%v), want 1: %s", read.path, read.key, len(ads), err, w.Body.String())
		}
		for _, a := range backslashAttrs {
			if got, _ := ads[0][a.attr].(string); got != a.want {
				t.Errorf("GET %s: %s = %q, want %q", read.path, a.attr, ads[0][a.attr], a.want)
			}
		}
	}
	if q, _ := f.schedd.JobQueries(); q != 0 {
		t.Errorf("the schedd answered %d queue reads; the mirror should have served them", q)
	}
}
