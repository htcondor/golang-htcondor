package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/desktop"
	"github.com/htcondor/golang-htcondor/webapi/displayname"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/vscode"
)

// trickyDisplayName exercises every layer a display name passes through:
// a double quote and a backslash for the ClassAd literal, dollar signs
// for the submit language, a hash that would start a comment at the
// start of a line, and text that is not ASCII.
const trickyDisplayName = `Thesis "draft" C:\data $HOME $5 (v2) # 2 — ünï 日本`

// queueingFixture is twoOwnerScheddServer with a schedd that queues what
// is submitted, so a session created through the API is then listed and
// looked up through the API, from the schedd's own copy of the job.
func queueingFixture(t *testing.T) *twoOwnerFixture {
	t.Helper()
	f := twoOwnerScheddServer(t)
	f.schedd.QueueSubmissions(true)
	return f
}

// submittedAttr is the expression text the last submission set attr to on
// its proc, and whether it set it at all.
func submittedAttr(t *testing.T, s *fakeschedd.Schedd, attr string) (string, bool) {
	t.Helper()
	jobs := s.SubmittedJobs()
	for i := len(jobs) - 1; i >= 0; i-- {
		if jobs[i].Proc < 0 {
			continue
		}
		for k, v := range jobs[i].Attrs {
			if strings.EqualFold(k, attr) {
				return v, true
			}
		}
		// The cluster ad carries what is common to every proc.
		for _, c := range jobs {
			if c.Cluster == jobs[i].Cluster && c.Proc == -1 {
				for k, v := range c.Attrs {
					if strings.EqualFold(k, attr) {
						return v, true
					}
				}
			}
		}
		return "", false
	}
	t.Fatal("nothing was submitted")
	return "", false
}

// storedDisplayName is the value the schedd holds for the last submitted
// job's display name, read the way the schedd reads SetAttribute text.
func storedDisplayName(t *testing.T, s *fakeschedd.Schedd) string {
	t.Helper()
	text, ok := submittedAttr(t, s, displayname.Attr)
	if !ok {
		t.Fatalf("the submission set no %s", displayname.Attr)
	}
	expr, err := classad.ParseExprOld(text)
	if err != nil {
		t.Fatalf("%s = %s does not parse as the schedd reads it: %v", displayname.Attr, text, err)
	}
	ad := classad.New()
	ad.InsertExpr(displayname.Attr, expr)
	return displayname.FromAd(ad)
}

func decodeRecorder(t *testing.T, w *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
}

func TestAppDisplayNameRoundTrips(t *testing.T) {
	for _, tc := range []struct{ typ, body string }{
		{"code-server", `{"display_name":%s}`},
		{"desktop", `{"type":"desktop","image":"docker://example/desktop:1","display_name":%s}`},
	} {
		t.Run(tc.typ, func(t *testing.T) {
			f := queueingFixture(t)
			alice := f.bearer(t, "alice")
			name, _ := json.Marshal("  " + trickyDisplayName + "  ")

			w := f.do(t, http.MethodPost, "/api/v1/apps", strings.Replace(tc.body, "%s", string(name), 1), alice)
			if w.Code != http.StatusCreated {
				t.Fatalf("create: %d %s", w.Code, w.Body.String())
			}
			var created AppSummary
			decodeRecorder(t, w, &created)
			if created.DisplayName != trickyDisplayName {
				t.Errorf("create answered display_name %q, want %q (trimmed)", created.DisplayName, trickyDisplayName)
			}
			if got := storedDisplayName(t, f.schedd); got != trickyDisplayName {
				t.Errorf("the schedd holds %q, want %q", got, trickyDisplayName)
			}

			w = f.do(t, http.MethodGet, "/api/v1/apps", "", alice)
			if w.Code != http.StatusOK {
				t.Fatalf("list: %d %s", w.Code, w.Body.String())
			}
			var list AppListResponse
			decodeRecorder(t, w, &list)
			if len(list.Apps) != 1 || list.Apps[0].DisplayName != trickyDisplayName {
				t.Errorf("list = %+v, want the one app named %q", list.Apps, trickyDisplayName)
			}

			w = f.do(t, http.MethodGet, "/api/v1/apps/"+created.ID, "", alice)
			if w.Code != http.StatusOK {
				t.Fatalf("get: %d %s", w.Code, w.Body.String())
			}
			var got AppSummary
			decodeRecorder(t, w, &got)
			if got.DisplayName != trickyDisplayName {
				t.Errorf("get answered display_name %q, want %q", got.DisplayName, trickyDisplayName)
			}
		})
	}
}

// A client that predates display names sends none and gets none back:
// no attribute on the job and no key in the answer.
func TestAppWithoutDisplayName(t *testing.T) {
	f := queueingFixture(t)
	alice := f.bearer(t, "alice")
	w := f.do(t, http.MethodPost, "/api/v1/apps", `{"cpus":1}`, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "display_name") {
		t.Errorf("create answered a display_name for an app given none: %s", w.Body.String())
	}
	if text, ok := submittedAttr(t, f.schedd, displayname.Attr); ok {
		t.Errorf("the job was given %s = %s with no name asked for", displayname.Attr, text)
	}
	w = f.do(t, http.MethodGet, "/api/v1/apps", "", alice)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "display_name") {
		t.Errorf("list: %d %s, want no display_name", w.Code, w.Body.String())
	}
}

func TestBadDisplayNameIsRefusedBeforeSubmitting(t *testing.T) {
	stubJupyterHelper(t)
	f := queueingFixture(t)
	alice := f.bearer(t, "alice")
	for _, tc := range []struct{ path, body string }{
		{"/api/v1/apps", `{"display_name":"two\nlines"}`},
		{"/api/v1/apps", `{"type":"desktop","image":"x","display_name":"` + strings.Repeat("x", displayname.MaxRunes+1) + `"}`},
		{"/api/v1/interactive/terminal", `{"display_name":"tab\there"}`},
		{"/api/v1/interactive/terminal", `{"display_name":"$$(Memory)"}`},
		{"/api/v1/interactive/terminal", `{"display_name":"$INT(price $5)"}`},
		{"/api/v1/interactive/terminal", `{"display_name":"rlo \u202eevil"}`},
		// The connector rewrite reads the whole submit file, this line too.
		{"/api/v1/interactive/terminal", `{"display_name":"notes on google+gdrive://1AbCdEf/data.csv"}`},
		{"/api/v1/apps", `{"display_name":"google+gdrive://i/a?\" + Owner + google+gdrive://j/b+?\""}`},
		{"/api/v1/jupyter/instances", `{"display_name":"x+gdrive2://id/file.txt"}`},
	} {
		w := f.do(t, http.MethodPost, tc.path, tc.body, alice)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "display_name") {
			t.Errorf("POST %s %s: %d %s, want 400 naming display_name", tc.path, tc.body, w.Code, w.Body.String())
		}
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 {
		t.Errorf("%d jobs were submitted for refused requests", n)
	}
}

func TestTerminalDisplayNameRoundTrips(t *testing.T) {
	f := queueingFixture(t)
	alice := f.bearer(t, "alice")
	name, _ := json.Marshal(trickyDisplayName)

	w := f.do(t, http.MethodPost, "/api/v1/interactive/terminal", `{"display_name":`+string(name)+`}`, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created InteractiveCreateTerminalResponse
	decodeRecorder(t, w, &created)
	if created.DisplayName != trickyDisplayName {
		t.Errorf("create answered display_name %q", created.DisplayName)
	}
	if got := storedDisplayName(t, f.schedd); got != trickyDisplayName {
		t.Errorf("the schedd holds %q, want %q", got, trickyDisplayName)
	}

	// And one from an old client, beside it.
	if w := f.do(t, http.MethodPost, "/api/v1/interactive/terminal", `{}`, alice); w.Code != http.StatusCreated {
		t.Fatalf("create without a name: %d %s", w.Code, w.Body.String())
	}

	w = f.do(t, http.MethodGet, "/api/v1/interactive/terminal", "", alice)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Terminals []InteractiveTerminalSummary `json:"terminals"`
	}
	decodeRecorder(t, w, &list)
	byJob := map[string]string{}
	for _, term := range list.Terminals {
		byJob[term.JobID] = term.DisplayName
	}
	if len(byJob) != 2 {
		t.Fatalf("listed %d terminals, want 2: %s", len(byJob), w.Body.String())
	}
	if byJob[created.JobID] != trickyDisplayName {
		t.Errorf("listed the named terminal as %q, want %q", byJob[created.JobID], trickyDisplayName)
	}
	for id, dn := range byJob {
		if id != created.JobID && dn != "" {
			t.Errorf("the terminal given no name lists as %q", dn)
		}
	}
}

func TestJupyterDisplayNameRoundTrips(t *testing.T) {
	stubJupyterHelper(t)
	f := queueingFixture(t)
	alice := f.bearer(t, "alice")
	name, _ := json.Marshal(trickyDisplayName)

	w := f.do(t, http.MethodPost, "/api/v1/jupyter/instances", `{"display_name":`+string(name)+`}`, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	var created JupyterCreateResponse
	decodeRecorder(t, w, &created)
	if created.DisplayName != trickyDisplayName {
		t.Errorf("create answered display_name %q", created.DisplayName)
	}
	if got := storedDisplayName(t, f.schedd); got != trickyDisplayName {
		t.Errorf("the schedd holds %q, want %q", got, trickyDisplayName)
	}

	w = f.do(t, http.MethodGet, "/api/v1/jupyter/instances", "", alice)
	if w.Code != http.StatusOK {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	var list struct {
		Instances []JupyterInstanceSummary `json:"instances"`
	}
	decodeRecorder(t, w, &list)
	if len(list.Instances) != 1 || list.Instances[0].DisplayName != trickyDisplayName {
		t.Errorf("list = %s, want the one instance named %q", w.Body.String(), trickyDisplayName)
	}

	w = f.do(t, http.MethodGet, "/api/v1/jupyter/instances/"+created.InstanceID, "", alice)
	if w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	var got JupyterInstanceSummary
	decodeRecorder(t, w, &got)
	if got.DisplayName != trickyDisplayName {
		t.Errorf("get answered display_name %q, want %q", got.DisplayName, trickyDisplayName)
	}
}

// The Jupyter decoder refuses fields it does not know, so the new one has
// to be one it knows; an old client that sends nothing is unaffected.
func TestJupyterWithoutDisplayName(t *testing.T) {
	stubJupyterHelper(t)
	f := queueingFixture(t)
	alice := f.bearer(t, "alice")
	w := f.do(t, http.MethodPost, "/api/v1/jupyter/instances", `{"cpus":2}`, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	if text, ok := submittedAttr(t, f.schedd, displayname.Attr); ok {
		t.Errorf("the job was given %s = %s with no name asked for", displayname.Attr, text)
	}
	w = f.do(t, http.MethodPost, "/api/v1/jupyter/instances", `{"display_nam":"typo"}`, alice)
	if w.Code != http.StatusBadRequest {
		t.Errorf("an unknown field: %d %s, want 400", w.Code, w.Body.String())
	}
}

// Every builder writes the name as one correctly quoted line, and the
// real submit engine reads it back as given; with no name it writes
// nothing at all.
func TestSubmitFilesCarryTheDisplayName(t *testing.T) {
	builders := map[string]func(name string) string{
		"vscode": func(name string) string {
			out, err := vscode.BuildSubmitFile(vscode.SubmitArgs{SessionID: "s1", Universe: "container", Image: "img", DisplayName: name})
			if err != nil {
				t.Fatal(err)
			}
			return out
		},
		"desktop": func(name string) string {
			out, err := desktop.BuildSubmitFile(desktop.SubmitArgs{SessionID: "s1", Image: "img", DisplayName: name})
			if err != nil {
				t.Fatal(err)
			}
			return out
		},
		"jupyter": func(name string) string {
			return buildJupyterSubmitFile(jupyterSubmitArgs{InstanceID: "i1", Image: "img", Universe: "container",
				Cpus: 1, MemoryMB: 1024, DiskMB: 1024, HelperGOOS: "linux", HelperGOARCH: "amd64", DisplayName: name})
		},
		"terminal": func(name string) string {
			return buildInteractiveTerminalSubmitFile(interactive.SubmitArgs{InstanceID: "t1", BatchName: "b",
				Cpus: 1, MemoryMB: 1024, DiskMB: 1024, DisplayName: name})
		},
	}
	const wantLine = `MY.SessionDisplayName = "Thesis \"draft\" C:\data $(DOLLAR)HOME $(DOLLAR)5 (v2) # 2 — ünï 日本"`
	for kind, build := range builders {
		t.Run(kind, func(t *testing.T) {
			file := build(trickyDisplayName)
			if !slices.Contains(strings.Split(file, "\n"), wantLine) {
				t.Errorf("submit file lacks the line\n%s\n---\n%s", wantLine, file)
			}
			sf, err := htcondor.ParseSubmitFile(strings.NewReader(file))
			if err != nil {
				t.Fatalf("does not parse: %v\n%s", err, file)
			}
			ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 7, Proc: 0}, nil)
			if err != nil {
				t.Fatalf("no job ad: %v", err)
			}
			if got := displayname.FromAd(ad); got != trickyDisplayName {
				t.Errorf("job ad carries %q, want %q", got, trickyDisplayName)
			}

			if plain := build(""); strings.Contains(plain, displayname.Attr) {
				t.Errorf("a session with no name has a %s line:\n%s", displayname.Attr, plain)
			}
		})
	}
}
