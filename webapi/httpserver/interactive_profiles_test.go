package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/desktop"
	"github.com/htcondor/golang-htcondor/webapi/displayname"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
	"github.com/htcondor/golang-htcondor/webapi/submitpolicy"
)

func profileConfig(t *testing.T, lines ...string) *config.Config {
	t.Helper()
	cfg, err := config.NewFromReader(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	if err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

// The profiles the rest of these tests use.
var profileTestLines = []string{
	"HTTP_API_INTERACTIVE_PROFILES = qgis, Jupyter_GPU, shell, labshell, desk, plaindesk, plaincode",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_TYPE = vscode",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_LABEL = QGIS desktop",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_DESCRIPTION = A Linux desktop with QGIS, in your browser.",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_IMAGE = hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_CPUS = 2",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_MEMORY = 8G",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_DISK = 30000",
	"HTTP_API_INTERACTIVE_PROFILE_QGIS_EXTRA_SUBMIT = +QGISProfile = true",
	"HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_TYPE = Jupyter",
	"HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_LABEL = Notebook with a GPU",
	"HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_IMAGE = docker://quay.io/jupyter/pytorch-notebook:cuda12",
	"HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_GPUS = 1",
	"HTTP_API_INTERACTIVE_PROFILE_JUPYTER_GPU_GROUPS = gpu_lab",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_TYPE = terminal",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_LABEL = Big shell",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_CPUS = 4",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_MEMORY = 16384",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_GPUS = 0",
	"HTTP_API_INTERACTIVE_PROFILE_SHELL_EXTRA_SUBMIT = +ShellProfile = \"big\"",
	"HTTP_API_INTERACTIVE_PROFILE_LABSHELL_TYPE = terminal",
	"HTTP_API_INTERACTIVE_PROFILE_LABSHELL_LABEL = Lab shell",
	`HTTP_API_INTERACTIVE_PROFILE_LABSHELL_GROUPS = ["smith lab, the"]`,
	"HTTP_API_INTERACTIVE_PROFILE_DESK_TYPE = desktop",
	"HTTP_API_INTERACTIVE_PROFILE_DESK_LABEL = GIS desktop",
	"HTTP_API_INTERACTIVE_PROFILE_DESK_IMAGE = example/qgis-desktop:1",
	"HTTP_API_INTERACTIVE_PROFILE_DESK_CPUS = 3",
	"HTTP_API_INTERACTIVE_PROFILE_DESK_MEMORY = 6G",
	"HTTP_API_INTERACTIVE_PROFILE_DESK_EXTRA_SUBMIT = +DeskProfile = true",
	"HTTP_API_INTERACTIVE_PROFILE_PLAINDESK_TYPE = desktop",
	"HTTP_API_INTERACTIVE_PROFILE_PLAINDESK_LABEL = The site's desktop",
	"HTTP_API_INTERACTIVE_PROFILE_PLAINCODE_TYPE = vscode",
	"HTTP_API_INTERACTIVE_PROFILE_PLAINCODE_LABEL = The site's editor",
}

// profileTestDesktopImage is HTTP_API_DESKTOP_IMAGE in these tests;
// plaindesk, which sets no image, loads only because it is set.
const profileTestDesktopImage = "docker://site/desktop:1"

func profileIDs(set *interactiveProfileSet) []string {
	var out []string
	for _, p := range set.list {
		out = append(out, p.ID)
	}
	return out
}

func TestInteractiveProfilesLoadValid(t *testing.T) {
	set, errs := loadInteractiveProfiles(profileConfig(t, profileTestLines...), profileChecks{desktopImage: profileTestDesktopImage})
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if got, want := profileIDs(set), []string{"qgis", "jupyter_gpu", "shell", "labshell", "desk", "plaindesk", "plaincode"}; !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v (configuration order, lower-cased)", got, want)
	}
	q := set.byID["qgis"]
	if q.Type != "vscode" || q.Label != "QGIS desktop" || q.Description == "" {
		t.Errorf("qgis = %+v", q)
	}
	if q.Image != "docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214" {
		t.Errorf("image = %q, want docker:// added as the launch does", q.Image)
	}
	if q.Cpus == nil || *q.Cpus != 2 || q.MemoryMB == nil || *q.MemoryMB != 8192 || q.DiskMB == nil || *q.DiskMB != 30000 {
		t.Errorf("qgis resources = cpus %v memory %v disk %v", q.Cpus, q.MemoryMB, q.DiskMB)
	}
	if q.Gpus != nil {
		t.Errorf("qgis sets no gpus, got %v", *q.Gpus)
	}
	if q.extraSubmit != "+QGISProfile = true" {
		t.Errorf("extra = %q", q.extraSubmit)
	}
	j := set.byID["jupyter_gpu"]
	if j.Type != "jupyter" || j.Gpus == nil || *j.Gpus != 1 || !slices.Equal(j.groups, []string{"gpu_lab"}) {
		t.Errorf("jupyter_gpu = %+v groups %v", j, j.groups)
	}
	if s := set.byID["shell"]; s.Gpus == nil || *s.Gpus != 0 {
		t.Errorf("shell gpus = %v, want an explicit 0", s.Gpus)
	}
	if g := set.byID["labshell"].groups; !slices.Equal(g, []string{"smith lab, the"}) {
		t.Errorf("JSON group list = %q", g)
	}
	d := set.byID["desk"]
	if d.Type != "desktop" || d.Image != "docker://example/qgis-desktop:1" || d.Cpus == nil || *d.Cpus != 3 || d.MemoryMB == nil || *d.MemoryMB != 6144 {
		t.Errorf("desk = %+v", d)
	}
}

// Each invalid profile is left out, naming the setting at fault, and
// the valid one beside it still loads.
func TestInteractiveProfilesInvalidAreDroppedAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines []string
		param string
		says  string
	}{
		{"no type", []string{"X_LABEL = x"}, "HTTP_API_INTERACTIVE_PROFILE_X_TYPE", "required"},
		{"unknown type", []string{"X_TYPE = rstudio", "X_LABEL = x"}, "HTTP_API_INTERACTIVE_PROFILE_X_TYPE", "rstudio"},
		{"no label", []string{"X_TYPE = terminal"}, "HTTP_API_INTERACTIVE_PROFILE_X_LABEL", "required"},
		{"terminal image", []string{"X_TYPE = terminal", "X_LABEL = x", "X_IMAGE = ubuntu"}, "HTTP_API_INTERACTIVE_PROFILE_X_IMAGE", "takes no image"},
		{"vscode gpus", []string{"X_TYPE = vscode", "X_LABEL = x", "X_GPUS = 1"}, "HTTP_API_INTERACTIVE_PROFILE_X_GPUS", "takes no GPUs"},
		{"bad cpus", []string{"X_TYPE = terminal", "X_LABEL = x", "X_CPUS = two"}, "HTTP_API_INTERACTIVE_PROFILE_X_CPUS", "whole number"},
		{"zero cpus", []string{"X_TYPE = terminal", "X_LABEL = x", "X_CPUS = 0"}, "HTTP_API_INTERACTIVE_PROFILE_X_CPUS", "at least 1"},
		{"bad memory", []string{"X_TYPE = terminal", "X_LABEL = x", "X_MEMORY = lots"}, "HTTP_API_INTERACTIVE_PROFILE_X_MEMORY", "not a size"},
		{"launch refuses", []string{"X_TYPE = terminal", "X_LABEL = x", "X_CPUS = 100"}, "HTTP_API_INTERACTIVE_PROFILE_X_*", "cpus must be between"},
		{"empty groups", []string{"X_TYPE = terminal", "X_LABEL = x", "X_GROUPS = []"}, "HTTP_API_INTERACTIVE_PROFILE_X_GROUPS", "names no group"},
		{"image with space", []string{"X_TYPE = jupyter", "X_LABEL = x", `X_IMAGE = a b`}, "HTTP_API_INTERACTIVE_PROFILE_X_IMAGE", "whitespace"},
		{"desktop image with space", []string{"X_TYPE = desktop", "X_LABEL = x", "X_IMAGE = a\tb"}, "HTTP_API_INTERACTIVE_PROFILE_X_IMAGE", "whitespace"},
		{"desktop image with control", []string{"X_TYPE = desktop", "X_LABEL = x", "X_IMAGE = a\vb"}, "HTTP_API_INTERACTIVE_PROFILE_X_IMAGE", "whitespace"},
		{"desktop gpus", []string{"X_TYPE = desktop", "X_LABEL = x", "X_IMAGE = a", "X_GPUS = 1"}, "HTTP_API_INTERACTIVE_PROFILE_X_GPUS", "takes no GPUs"},
		{"desktop with no image anywhere", []string{"X_TYPE = desktop", "X_LABEL = x"}, "HTTP_API_INTERACTIVE_PROFILE_X_IMAGE", "HTTP_API_DESKTOP_IMAGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				"HTTP_API_INTERACTIVE_PROFILES = x, good",
				"HTTP_API_INTERACTIVE_PROFILE_GOOD_TYPE = terminal",
				"HTTP_API_INTERACTIVE_PROFILE_GOOD_LABEL = Good",
			}
			for _, l := range tc.lines {
				lines = append(lines, "HTTP_API_INTERACTIVE_PROFILE_"+l)
			}
			set, errs := loadInteractiveProfiles(profileConfig(t, lines...), profileChecks{})
			if got := profileIDs(set); !slices.Equal(got, []string{"good"}) {
				t.Errorf("loaded %v, want only good", got)
			}
			if len(errs) != 1 {
				t.Fatalf("errors = %v, want one", errs)
			}
			if errs[0].profile != "x" || errs[0].param != tc.param || !strings.Contains(errs[0].msg, tc.says) {
				t.Errorf("error = %+v, want profile x, parameter %s, mentioning %q", errs[0], tc.param, tc.says)
			}
		})
	}
}

func TestInteractiveProfilesNamesInTheList(t *testing.T) {
	set, errs := loadInteractiveProfiles(profileConfig(t,
		"HTTP_API_INTERACTIVE_PROFILES = a-b, a_b, ok, OK, bad!",
		"HTTP_API_INTERACTIVE_PROFILE_A_B_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_A_B_LABEL = ambiguous",
		"HTTP_API_INTERACTIVE_PROFILE_OK_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_OK_LABEL = fine",
	), profileChecks{})
	if got := profileIDs(set); !slices.Equal(got, []string{"ok"}) {
		t.Errorf("loaded %v, want only ok", got)
	}
	var said []string
	for _, e := range errs {
		said = append(said, e.profile+": "+e.msg)
	}
	joined := strings.Join(said, "\n")
	for _, want := range []string{"a-b: profiles a-b and a_b share", "a_b: profiles a-b and a_b share", "listed more than once", "bad!"} {
		if !strings.Contains(joined, want) {
			t.Errorf("errors do not say %q:\n%s", want, joined)
		}
	}
}

// A profile's EXTRA_SUBMIT that breaks the submit file is refused at
// load, as the server-wide one is at startup.
func TestInteractiveProfileExtraSubmitChecked(t *testing.T) {
	h := &Handler{interactiveRequirements: "HasFileTransfer"}
	set, errs := loadInteractiveProfiles(profileConfig(t,
		"HTTP_API_INTERACTIVE_PROFILES = clobber, fine",
		"HTTP_API_INTERACTIVE_PROFILE_CLOBBER_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_CLOBBER_LABEL = c",
		"HTTP_API_INTERACTIVE_PROFILE_CLOBBER_EXTRA_SUBMIT = requirements = true",
		"HTTP_API_INTERACTIVE_PROFILE_FINE_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_FINE_LABEL = f",
		"HTTP_API_INTERACTIVE_PROFILE_FINE_EXTRA_SUBMIT = +Fine = true",
	), profileChecks{extraSubmit: h.checkProfileExtraSubmit})
	if got := profileIDs(set); !slices.Equal(got, []string{"fine"}) {
		t.Errorf("loaded %v, want only fine", got)
	}
	if len(errs) != 1 || errs[0].param != "HTTP_API_INTERACTIVE_PROFILE_CLOBBER_EXTRA_SUBMIT" ||
		!strings.Contains(errs[0].msg, "HTTP_API_INTERACTIVE_REQUIREMENTS would be discarded") {
		t.Errorf("errors = %+v", errs)
	}
}

// A reconfigure replaces the profiles whole: one added appears, one
// removed goes.
func TestInteractiveProfilesFollowReconfigure(t *testing.T) {
	h := &Handler{}
	h.SetInteractiveProfiles(profileConfig(t,
		"HTTP_API_INTERACTIVE_PROFILES = one",
		"HTTP_API_INTERACTIVE_PROFILE_ONE_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_ONE_LABEL = One",
	))
	if got := profileIDs(h.interactiveProfiles.Load()); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("at startup: %v", got)
	}
	h.SetInteractiveProfiles(profileConfig(t,
		"HTTP_API_INTERACTIVE_PROFILES = two",
		"HTTP_API_INTERACTIVE_PROFILE_TWO_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_TWO_LABEL = Two",
		"HTTP_API_INTERACTIVE_PROFILE_TWO_CPUS = 3",
	))
	set := h.interactiveProfiles.Load()
	if got := profileIDs(set); !slices.Equal(got, []string{"two"}) {
		t.Fatalf("after reconfigure: %v", got)
	}
	if c := set.byID["two"].Cpus; c == nil || *c != 3 {
		t.Errorf("two cpus = %v", c)
	}
}

// Every application in the registry can be named by a profile, and a
// profile can set an image exactly where the launch takes one.
func TestEveryInteractiveAppTakesProfiles(t *testing.T) {
	for app := range interactiveAppParam {
		launch, ok := profileLaunches[app]
		if !ok {
			t.Errorf("%s is an interactive application with no entry in profileLaunches", app)
			continue
		}
		takesImage := launch.request().profileFields().image != nil
		if takesImage != (launch.imageRef != nil) {
			t.Errorf("%s: launch takes an image = %v, but imageRef set = %v", app, takesImage, launch.imageRef != nil)
		}
	}
}

// profileServer is a server whose callers authenticate as X-Test-User,
// with the profiles above, and whose submissions are captured.
type profileServer struct {
	*Server
	mu      sync.Mutex
	submits []string
}

func newProfileServer(t *testing.T) *profileServer {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	if err := os.WriteFile(keyPath, key, 0o600); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(Config{
		Logger:                   testLogger(t),
		ScheddName:               "test-schedd",
		ScheddAddr:               testnet.HangUpAddr(t),
		UserHeader:               "X-Test-User",
		UserHeaderTrustAnyUnsafe: true,
		SigningKeyPath:           keyPath,
		TrustDomain:              "test.htcondor.org",
		UIDDomain:                "test.htcondor.org",
		OAuth2DBPath:             filepath.Join(t.TempDir(), "sessions.db"),
		HTCondorConfig:           profileConfig(t, profileTestLines...),
		InteractiveExtraSubmit:   "+SiteWide = true",
		VSCodeImage:              "docker://site/pinned:1",
		DesktopImage:             profileTestDesktopImage,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.setupRoutes()
	ps := &profileServer{Server: srv}
	srv.submitHook = func(_ context.Context, submitFile string) (int, []*classad.ClassAd, error) {
		ps.mu.Lock()
		ps.submits = append(ps.submits, submitFile)
		ps.mu.Unlock()
		ad := classad.New()
		_ = ad.Set("ClusterId", int64(42))
		_ = ad.Set("ProcId", int64(0))
		return 42, []*classad.ClassAd{ad}, nil
	}
	return ps
}

func (ps *profileServer) lastSubmit(t *testing.T) string {
	t.Helper()
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if len(ps.submits) == 0 {
		t.Fatal("nothing was submitted")
	}
	return ps.submits[len(ps.submits)-1]
}

func (ps *profileServer) submitCount() int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return len(ps.submits)
}

// do sends a request as alice, with a sign-in session in groups when
// groups is not nil.
func (ps *profileServer) do(t *testing.T, method, path, body string, groups []string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("X-Test-User", "alice")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if groups != nil {
		sid, _, err := ps.sessionStore.Create("alice", groups)
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	}
	rec := httptest.NewRecorder()
	ps.ServeHTTP(rec, req)
	return rec
}

func listedProfiles(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Profiles []map[string]any `json:"profiles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.Body.String())
	}
	if resp.Profiles == nil {
		t.Fatalf("profiles is null, want a list: %s", rec.Body.String())
	}
	var ids []string
	for _, p := range resp.Profiles {
		ids = append(ids, p["id"].(string))
		for _, hidden := range []string{"groups", "extra_submit", "extraSubmit"} {
			if _, ok := p[hidden]; ok {
				t.Errorf("profile %v exposes %s", p["id"], hidden)
			}
		}
	}
	return ids
}

func TestInteractiveProfilesListFiltersByGroupAndApp(t *testing.T) {
	ps := newProfileServer(t)
	const path = "/api/v1/interactive/profiles"

	ungated := []string{"desk", "plaindesk", "plaincode"}
	if rec := ps.do(t, http.MethodGet, path, "", []string{"GPU_Lab"}); !slices.Equal(listedProfiles(t, rec), append([]string{"qgis", "jupyter_gpu", "shell"}, ungated...)) {
		t.Errorf("gpu_lab member sees %v", listedProfiles(t, rec))
	}
	if got := listedProfiles(t, ps.do(t, http.MethodGet, path, "", []string{"staff"})); !slices.Equal(got, append([]string{"qgis", "shell"}, ungated...)) {
		t.Errorf("non-member sees %v", got)
	}
	if got := listedProfiles(t, ps.do(t, http.MethodGet, path, "", []string{"smith lab, the"})); !slices.Equal(got, append([]string{"qgis", "shell", "labshell"}, ungated...)) {
		t.Errorf("JSON-named group member sees %v", got)
	}
	// Groups unknown (no session, no account database): only the
	// profiles that name none.
	if got := listedProfiles(t, ps.do(t, http.MethodGet, path, "", nil)); !slices.Equal(got, append([]string{"qgis", "shell"}, ungated...)) {
		t.Errorf("caller of unknown groups sees %v", got)
	}

	// A disabled application's profiles are not offered.
	ps.SetInteractiveVSCode("false")
	if got := listedProfiles(t, ps.do(t, http.MethodGet, path, "", []string{"gpu_lab"})); !slices.Equal(got, []string{"jupyter_gpu", "shell", "desk", "plaindesk"}) {
		t.Errorf("with VS Code off: %v", got)
	}
	ps.SetInteractiveVSCode("true")
	ps.SetInteractiveDesktop("false")
	if got := listedProfiles(t, ps.do(t, http.MethodGet, path, "", []string{"staff"})); !slices.Equal(got, []string{"qgis", "shell", "plaincode"}) {
		t.Errorf("with desktops off: %v", got)
	}
	ps.SetInteractiveDesktop("true")

	// The shape the site app reads.
	rec := ps.do(t, http.MethodGet, path, "", []string{"staff"})
	var resp InteractiveProfilesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	want := `{"id":"qgis","type":"vscode","label":"QGIS desktop","description":"A Linux desktop with QGIS, in your browser.",` +
		`"image":"docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214","cpus":2,"memory_mb":8192,"disk_mb":30000}`
	got, _ := json.Marshal(resp.Profiles[0])
	if string(got) != want {
		t.Errorf("qgis =\n%s\nwant\n%s", got, want)
	}

	if rec := ps.do(t, http.MethodGet, path, "", nil); rec.Code != http.StatusOK {
		t.Errorf("status %d", rec.Code)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	anon := httptest.NewRecorder()
	ps.ServeHTTP(anon, req)
	if anon.Code != http.StatusUnauthorized {
		t.Errorf("anonymous caller got %d, want 401", anon.Code)
	}
}

func TestInteractiveProfilesListEmpty(t *testing.T) {
	h := &Handler{}
	if got := h.visibleProfiles(t.Context(), nil, "alice"); len(got) != 0 {
		t.Errorf("no configuration offers %v", got)
	}
	resp, _ := json.Marshal(InteractiveProfilesResponse{Profiles: make([]InteractiveProfile, 0)})
	if string(resp) != `{"profiles":[]}` {
		t.Errorf("empty = %s", resp)
	}
}

func TestTerminalLaunchWithProfile(t *testing.T) {
	ps := newProfileServer(t)
	const path = "/api/v1/interactive/terminal"

	ps.do(t, http.MethodPost, path, `{"profile":"shell"}`, []string{"staff"})
	sub := ps.lastSubmit(t)
	for _, want := range []string{"request_cpus = 4", "request_memory = 16384", "+SiteWide = true", `+ShellProfile = "big"`} {
		if !strings.Contains(sub, want) {
			t.Errorf("submit file lacks %q:\n%s", want, sub)
		}
	}
	if strings.Index(sub, "+SiteWide") > strings.Index(sub, "+ShellProfile") {
		t.Errorf("profile extras come before the site-wide ones:\n%s", sub)
	}

	before := ps.submitCount()
	for _, tc := range []struct {
		name   string
		body   string
		groups []string
		status int
		says   string
	}{
		{"override", `{"profile":"shell","cpus":8,"memory_mb":2048}`, []string{"staff"}, http.StatusBadRequest, "leave cpus, memory_mb out"},
		{"wrong type", `{"profile":"qgis"}`, []string{"staff"}, http.StatusBadRequest, "is a vscode profile, and this request starts Terminal sessions; launch it with POST /api/v1/apps (type"},
		{"other group's", `{"profile":"labshell"}`, []string{"staff"}, http.StatusNotFound, "offered to you"},
		{"unknown", `{"profile":"nope"}`, []string{"staff"}, http.StatusNotFound, "offered to you"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ps.do(t, http.MethodPost, path, tc.body, tc.groups)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("status %d body %s; want %d mentioning %q", rec.Code, rec.Body.String(), tc.status, tc.says)
			}
		})
	}
	// The refusal for another group's profile reads exactly as for one
	// that does not exist.
	a := ps.do(t, http.MethodPost, path, `{"profile":"labshell"}`, []string{"staff"}).Body.String()
	b := ps.do(t, http.MethodPost, path, `{"profile":"labshell2"}`, []string{"staff"}).Body.String()
	if strings.ReplaceAll(a, "labshell", "X") != strings.ReplaceAll(b, "labshell2", "X") {
		t.Errorf("refusals differ:\n%s\n%s", a, b)
	}
	if n := ps.submitCount(); n != before {
		t.Errorf("a refused launch submitted %d jobs", n-before)
	}

	// The group member may use it.
	ps.do(t, http.MethodPost, path, `{"profile":"labshell"}`, []string{"Smith Lab, The"})
	if ps.submitCount() != before+1 {
		t.Error("the group member's launch did not submit")
	}

	// Without a profile, nothing changes.
	ps.do(t, http.MethodPost, path, `{"cpus":2}`, nil)
	sub = ps.lastSubmit(t)
	if !strings.Contains(sub, "request_cpus = 2") || strings.Contains(sub, "ShellProfile") {
		t.Errorf("a launch without a profile:\n%s", sub)
	}
}

func TestAppLaunchWithProfile(t *testing.T) {
	ps := newProfileServer(t)
	const path = "/api/v1/apps"

	for _, body := range []string{`{"profile":"qgis"}`, `{"type":"code-server","profile":"qgis"}`, `{"type":"vscode","profile":"qgis"}`} {
		before := ps.submitCount()
		ps.do(t, http.MethodPost, path, body, []string{"staff"})
		if ps.submitCount() != before+1 {
			t.Fatalf("%s did not submit", body)
		}
		sub := ps.lastSubmit(t)
		for _, want := range []string{
			"container_image = docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214",
			"request_cpus = 2", "request_memory = 8192", "+SiteWide = true", "+QGISProfile = true",
		} {
			if !strings.Contains(sub, want) {
				t.Errorf("%s: submit file lacks %q:\n%s", body, want, sub)
			}
		}
	}

	before := ps.submitCount()
	for _, tc := range []struct {
		name   string
		body   string
		status int
		says   string
	}{
		{"override image", `{"profile":"qgis","image":"ubuntu"}`, http.StatusBadRequest, "leave image out"},
		{"type disagrees", `{"type":"code-server","profile":"shell"}`, http.StatusBadRequest, "is a terminal profile, and this request starts VS Code sessions; launch it with POST /api/v1/interactive/terminal"},
		{"other group's", `{"profile":"jupyter_gpu"}`, http.StatusNotFound, "offered to you"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ps.do(t, http.MethodPost, path, tc.body, []string{"staff"})
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Errorf("status %d body %s; want %d mentioning %q", rec.Code, rec.Body.String(), tc.status, tc.says)
			}
		})
	}
	if n := ps.submitCount(); n != before {
		t.Errorf("a refused launch submitted %d jobs", n-before)
	}

	// Without a profile the site's pinned image still wins.
	ps.do(t, http.MethodPost, path, `{"image":"ubuntu"}`, nil)
	if sub := ps.lastSubmit(t); !strings.Contains(sub, "container_image = docker://site/pinned:1") {
		t.Errorf("without a profile:\n%s", sub)
	}
}

// The Jupyter launch cannot reach its submit in a build without the
// embedded helper, so its half is checked where it is decided: the
// request the profile produces, and the submit file built from it.
func TestJupyterLaunchWithProfile(t *testing.T) {
	h := &Handler{interactiveExtraSubmit: "+SiteWide = true"}
	h.SetInteractiveProfiles(profileConfig(t, profileTestLines...))
	ctx, r := groupCaller(t, h, "alice", []string{"gpu_lab"})

	var req JupyterCreateRequest
	w := httptest.NewRecorder()
	p, ok := h.launchProfile(ctx, w, r, "alice", appJupyter, "jupyter_gpu", req.profileFields())
	if !ok {
		t.Fatalf("refused: %s", w.Body.String())
	}
	req.applyDefaults()
	if err := req.validate(); err != nil {
		t.Fatal(err)
	}
	sub := buildJupyterSubmitFile(jupyterSubmitArgs{
		InstanceID: "i", Image: req.Image, Cpus: req.Cpus, MemoryMB: req.MemoryMB, DiskMB: req.DiskMB,
		Gpus: req.Gpus, Universe: "container", ExtraSubmitLines: h.launchExtraSubmit(p),
	})
	for _, want := range []string{"docker://quay.io/jupyter/pytorch-notebook:cuda12", "request_gpus = 1", "+SiteWide = true"} {
		if !strings.Contains(sub, want) {
			t.Errorf("submit file lacks %q:\n%s", want, sub)
		}
	}

	ctx2, r2 := groupCaller(t, h, "alice", []string{"staff"})
	var req2 JupyterCreateRequest
	w2 := httptest.NewRecorder()
	if _, ok := h.launchProfile(ctx2, w2, r2, "alice", appJupyter, "jupyter_gpu", req2.profileFields()); ok || w2.Code != http.StatusNotFound {
		t.Errorf("non-member: ok=%v status %d", ok, w2.Code)
	}
	req3 := JupyterCreateRequest{Gpus: 2}
	w3 := httptest.NewRecorder()
	if _, ok := h.launchProfile(ctx, w3, r, "alice", appJupyter, "jupyter_gpu", req3.profileFields()); ok || w3.Code != http.StatusBadRequest {
		t.Errorf("override: ok=%v status %d", ok, w3.Code)
	}
}

// The submit file a session gets carries the profile's block inside the
// operator section, after the server-wide one.
func TestProfileExtraSubmitOrder(t *testing.T) {
	h := &Handler{interactiveExtraSubmit: "+A = 1\n"}
	if got := h.profileExtraSubmit("+B = 2"); got != "+A = 1\n+B = 2" {
		t.Errorf("combined = %q", got)
	}
	src := buildInteractiveTerminalSubmitFile(interactive.SubmitArgs{
		InstanceID: "i", BatchName: "b", Cpus: 1, MemoryMB: 1024, DiskMB: 1024,
		ExtraSubmitLines: h.launchExtraSubmit(nil),
	})
	if strings.Contains(src, "+B") {
		t.Errorf("no profile, yet:\n%s", src)
	}
}

// A profile's image wins over the server-wide default image of its
// application: HTTP_API_VSCODE_IMAGE, which otherwise wins outright,
// and HTTP_API_DESKTOP_IMAGE.
func TestProfileImageBeatsServerDefault(t *testing.T) {
	ps := newProfileServer(t)
	for _, tc := range []struct {
		profile, want, notWant string
	}{
		{"qgis", "container_image = docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214", "site/pinned"},
		{"desk", "container_image = docker://example/qgis-desktop:1", "site/desktop"},
	} {
		before := ps.submitCount()
		rec := ps.do(t, http.MethodPost, "/api/v1/apps", `{"profile":"`+tc.profile+`"}`, []string{"staff"})
		if ps.submitCount() != before+1 {
			t.Fatalf("%s did not submit: %d %s", tc.profile, rec.Code, rec.Body.String())
		}
		sub := ps.lastSubmit(t)
		if !strings.Contains(sub, tc.want) || strings.Contains(sub, tc.notWant) {
			t.Errorf("%s: want %q and not %q:\n%s", tc.profile, tc.want, tc.notWant, sub)
		}
	}
}

// A launch with a profile may not set the image or a resource, whether
// or not the profile sets that one itself.
func TestProfileRefusesOverrides(t *testing.T) {
	ps := newProfileServer(t)
	for _, tc := range []struct {
		path, body, field string
	}{
		{"/api/v1/apps", `{"profile":"qgis","image":"ubuntu"}`, "image"},
		{"/api/v1/apps", `{"profile":"qgis","cpus":4}`, "cpus"},
		{"/api/v1/apps", `{"profile":"plaincode","image":"ubuntu"}`, "image"},
		{"/api/v1/apps", `{"profile":"plaincode","memory_mb":512}`, "memory_mb"},
		{"/api/v1/apps", `{"profile":"plaincode","disk_mb":512}`, "disk_mb"},
		{"/api/v1/apps", `{"profile":"desk","image":"other/desktop:2"}`, "image"},
		{"/api/v1/apps", `{"type":"desktop","profile":"desk","disk_mb":512}`, "disk_mb"},
		{"/api/v1/apps", `{"profile":"plaindesk","image":"other/desktop:2"}`, "image"},
		{"/api/v1/interactive/terminal", `{"profile":"shell","cpus":2}`, "cpus"},
		{"/api/v1/interactive/terminal", `{"profile":"shell","disk_mb":2048}`, "disk_mb"},
		{"/api/v1/interactive/terminal", `{"profile":"labshell","memory_mb":2048}`, "memory_mb"},
		{"/api/v1/interactive/terminal", `{"profile":"labshell","gpus":1}`, "gpus"},
		{"/api/v1/interactive/terminal", `{"profile":"labshell","require_gpus":"Capability >= 8"}`, "require_gpus"},
		{"/api/v1/interactive/terminal", `{"profile":"labshell","gpus_minimum_memory":8000}`, "gpus_minimum_memory"},
	} {
		groups := []string{"smith lab, the"}
		rec := ps.do(t, http.MethodPost, tc.path, tc.body, groups)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "leave "+tc.field+" out") {
			t.Errorf("%s %s: status %d body %s; want 400 naming %s", tc.path, tc.body, rec.Code, rec.Body.String(), tc.field)
		}
	}
	if n := ps.submitCount(); n != 0 {
		t.Errorf("refused launches submitted %d jobs", n)
	}

	// JupyterLab, where the launch is decided.
	h := &Handler{}
	h.SetInteractiveProfiles(profileConfig(t, profileTestLines...))
	ctx, r := groupCaller(t, h, "alice", []string{"gpu_lab"})
	for _, req := range []JupyterCreateRequest{
		{Image: "quay.io/jupyter/base-notebook"},
		{DiskMB: 1024},
		{CudaVersion: "12"},
		{GpusMinimumCapability: "8.0"},
	} {
		w := httptest.NewRecorder()
		if _, ok := h.launchProfile(ctx, w, r, "alice", appJupyter, "jupyter_gpu", req.profileFields()); ok || w.Code != http.StatusBadRequest {
			t.Errorf("jupyter %+v: ok=%v status %d", req, ok, w.Code)
		}
	}

	// A blank image is an image the request set, not a malformed one.
	blank := JupyterCreateRequest{Image: " "}
	w := httptest.NewRecorder()
	if _, ok := h.launchProfile(ctx, w, r, "alice", appJupyter, "jupyter_gpu", blank.profileFields()); ok ||
		w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "leave image out") {
		t.Errorf("jupyter blank image: ok=%v status %d %s", ok, w.Code, w.Body.String())
	}
	if rec := ps.do(t, http.MethodPost, "/api/v1/apps", `{"profile":"qgis","image":" "}`, []string{"staff"}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "leave image out") {
		t.Errorf("apps blank image: status %d %s", rec.Code, rec.Body.String())
	}

	// workdir is not a profile field. (The submit hook's job cannot be
	// spooled to, so a launch that submits answers 502 here; what was
	// submitted is what counts.)
	ps.do(t, http.MethodPost, "/api/v1/apps", `{"profile":"qgis","workdir":"/srv"}`, []string{"staff"})
	if ps.submitCount() != 1 {
		t.Errorf("workdir with a profile was not submitted")
	}
}

// profileJobAd is the job ad a submit file makes, for the attributes
// a profile decides.
func profileJobAd(t *testing.T, sub string) map[string]string {
	t.Helper()
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(sub))
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, sub)
	}
	ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
	if err != nil {
		t.Fatalf("job ad: %v\n%s", err, sub)
	}
	out := map[string]string{}
	for _, a := range []string{"ContainerImage", "RequestCpus", "RequestMemory", "RequestGPUs", "QGISProfile", "ShellProfile"} {
		if e, ok := ad.Lookup(a); ok {
			out[a] = e.String()
		}
	}
	return out
}

// A launch that names a profile takes no submit lines, on every
// endpoint: the profile is the whole launch. Without a profile they
// are taken as before.
func TestProfileLaunchTakesNoSubmitLines(t *testing.T) {
	ps := newProfileServer(t)
	for _, tc := range []struct{ path, body, profile string }{
		{"/api/v1/apps", `{"profile":"qgis","submit_lines":"container_image = docker://other/img:1\nrequest_cpus = 64"}`, "qgis"},
		{"/api/v1/apps", `{"profile":"qgis","submit_lines":"+QGISProfile = false"}`, "qgis"},
		{"/api/v1/apps", `{"profile":"desk","submit_lines":"request_memory = 262144"}`, "desk"},
		{"/api/v1/apps", `{"type":"desktop","profile":"plaindesk","submit_lines":"+Mine = 1"}`, "plaindesk"},
		{"/api/v1/interactive/terminal", `{"profile":"shell","submit_lines":"request_cpus = 64\nrequest_gpus = 4"}`, "shell"},
		{"/api/v1/interactive/terminal", `{"profile":"shell","submit_lines":"MY.ShellProfile = \"small\""}`, "shell"},
	} {
		rec := ps.do(t, http.MethodPost, tc.path, tc.body, []string{"staff"})
		want := `profile \"` + tc.profile + `\" decides the submit file; leave submit_lines out`
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s %s: status %d %s; want 400 saying %s", tc.path, tc.body, rec.Code, rec.Body.String(), want)
		}
	}
	if n := ps.submitCount(); n != 0 {
		t.Fatalf("refused launches submitted %d jobs", n)
	}

	// JupyterLab, where the launch is decided.
	h := &Handler{}
	h.SetInteractiveProfiles(profileConfig(t, profileTestLines...))
	ctx, r := groupCaller(t, h, "alice", []string{"gpu_lab"})
	req := JupyterCreateRequest{SubmitLines: "request_gpus = 8"}
	w := httptest.NewRecorder()
	if _, ok := h.launchProfile(ctx, w, r, "alice", appJupyter, "jupyter_gpu", req.profileFields()); ok ||
		w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "leave submit_lines out") {
		t.Errorf("jupyter: ok=%v status %d %s", ok, w.Code, w.Body.String())
	}

	// The job a profile launch submits has the profile's values.
	ps.do(t, http.MethodPost, "/api/v1/apps", `{"profile":"qgis"}`, []string{"staff"})
	ad := profileJobAd(t, ps.lastSubmit(t))
	if ad["ContainerImage"] != `"docker://hub.osg-htc.org/bbockelm_public/qgis-desktop-poc:20261214"` ||
		ad["RequestCpus"] != "2" || ad["RequestMemory"] != "8192" || ad["QGISProfile"] != "true" {
		t.Errorf("qgis job ad = %v", ad)
	}
	ps.do(t, http.MethodPost, "/api/v1/interactive/terminal", `{"profile":"shell"}`, []string{"staff"})
	if ad := profileJobAd(t, ps.lastSubmit(t)); ad["RequestCpus"] != "4" || ad["ShellProfile"] != `"big"` {
		t.Errorf("shell job ad = %v", ad)
	}

	// Without a profile, a caller's lines are taken as before.
	ps.do(t, http.MethodPost, "/api/v1/interactive/terminal", `{"submit_lines":"+Mine = 1"}`, []string{"staff"})
	if !strings.Contains(ps.lastSubmit(t), "+Mine = 1") {
		t.Errorf("a launch without a profile lost its submit lines:\n%s", ps.lastSubmit(t))
	}
}

// A profile's EXTRA_SUBMIT that site policy refuses at every launch is
// refused at load, whether or not HTTP_API_INTERACTIVE_REQUIREMENTS is
// set.
func TestProfileExtraSubmitCheckedAgainstSitePolicy(t *testing.T) {
	lines := []string{
		"HTTP_API_INTERACTIVE_PROFILES = x, ok",
		"HTTP_API_INTERACTIVE_PROFILE_X_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_X_LABEL = x",
		`HTTP_API_INTERACTIVE_PROFILE_X_EXTRA_SUBMIT = +AcctGroup = "gis_lab"`,
		"HTTP_API_INTERACTIVE_PROFILE_OK_TYPE = terminal",
		"HTTP_API_INTERACTIVE_PROFILE_OK_LABEL = ok",
		"HTTP_API_INTERACTIVE_PROFILE_OK_EXTRA_SUBMIT = +Fine = true",
	}
	policy := submitpolicy.Policy{Overrides: "accounting_group = site"}
	for _, reqs := range []string{"", "TARGET.AllowsSSH =?= true"} {
		h := &Handler{submitPolicy: policy, interactiveRequirements: reqs}
		set, errs := loadInteractiveProfiles(profileConfig(t, lines...), profileChecks{extraSubmit: h.checkProfileExtraSubmit})
		if got := profileIDs(set); !slices.Equal(got, []string{"ok"}) {
			t.Errorf("requirements %q: loaded %v, want only ok", reqs, got)
		}
		if len(errs) != 1 || errs[0].param != "HTTP_API_INTERACTIVE_PROFILE_X_EXTRA_SUBMIT" ||
			!strings.Contains(errs[0].msg, "HTTP_API_SUBMIT_FILE_OVERRIDES") || !strings.Contains(errs[0].msg, "AcctGroup") {
			t.Errorf("requirements %q: errors = %+v", reqs, errs)
		}
		// What loaded launches under the policy.
		sub := buildInteractiveTerminalSubmitFile(interactive.SubmitArgs{
			InstanceID: "i", BatchName: "b", Cpus: 1, MemoryMB: 1024, DiskMB: 1024,
			Requirements: reqs, ExtraSubmitLines: h.launchExtraSubmit(set.byID["ok"]),
		})
		if _, err := policy.Apply(sub); err != nil {
			t.Errorf("requirements %q: a loaded profile's launch is refused: %v", reqs, err)
		}
	}
}

// What a profile leaves unset gets the server's default, as a launch
// without a profile that set nothing would.
func TestProfileUnsetFieldsGetServerDefaults(t *testing.T) {
	ps := newProfileServer(t)
	launch := func(path, body string) string {
		t.Helper()
		before := ps.submitCount()
		rec := ps.do(t, http.MethodPost, path, body, []string{"smith lab, the"})
		if ps.submitCount() != before+1 {
			t.Fatalf("%s %s did not submit: %d %s", path, body, rec.Code, rec.Body.String())
		}
		return ps.lastSubmit(t)
	}
	resources := func(sub string) []string {
		var out []string
		for _, l := range strings.Split(sub, "\n") {
			if strings.HasPrefix(l, "request_") || strings.HasPrefix(l, "container_image") {
				out = append(out, l)
			}
		}
		return out
	}
	for _, tc := range []struct {
		path, profiled, plain string
	}{
		{"/api/v1/apps", `{"profile":"plaincode"}`, `{}`},
		{"/api/v1/apps", `{"profile":"plaindesk"}`, `{"type":"desktop"}`},
		{"/api/v1/interactive/terminal", `{"profile":"labshell"}`, `{}`},
	} {
		got, want := resources(launch(tc.path, tc.profiled)), resources(launch(tc.path, tc.plain))
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("%s %s: %q, want the defaults %q", tc.path, tc.profiled, got, want)
		}
	}
	// And a profile that sets some takes the defaults for the rest.
	sub := launch("/api/v1/apps", `{"profile":"desk"}`)
	for _, want := range []string{"request_cpus = 3", "request_memory = 6144", "request_disk = 10240"} {
		if !strings.Contains(sub, want) {
			t.Errorf("desk lacks %q:\n%s", want, sub)
		}
	}
	if !strings.Contains(launch("/api/v1/apps", `{"profile":"plaindesk"}`), "container_image = "+profileTestDesktopImage) {
		t.Error("a desktop profile with no image does not run HTTP_API_DESKTOP_IMAGE")
	}
}

// A desktop profile starts a desktop through /api/v1/apps, with or
// without the type, and not as another application.
func TestDesktopLaunchWithProfile(t *testing.T) {
	ps := newProfileServer(t)
	for _, body := range []string{`{"profile":"desk"}`, `{"type":"desktop","profile":"desk"}`} {
		before := ps.submitCount()
		rec := ps.do(t, http.MethodPost, "/api/v1/apps", body, []string{"staff"})
		if ps.submitCount() != before+1 {
			t.Fatalf("%s did not submit: %d %s", body, rec.Code, rec.Body.String())
		}
		sub := ps.lastSubmit(t)
		// The desktop declares its socket, so it shows on its job's
		// page as one launched without a profile does.
		vnc := "+" + jobvnc.Attr + " = " + strconv.Quote(desktop.SocketName)
		for _, want := range []string{`+HTCondorAPIApp = "desktop"`, "container_image = docker://example/qgis-desktop:1", "+SiteWide = true", "+DeskProfile = true", vnc} {
			if !strings.Contains(sub, want) {
				t.Errorf("%s: submit file lacks %q:\n%s", body, want, sub)
			}
		}
		if strings.Index(sub, "+SiteWide") > strings.Index(sub, "+DeskProfile") {
			t.Errorf("profile extras come before the site-wide ones:\n%s", sub)
		}
	}
	before := ps.submitCount()
	for _, tc := range []struct {
		body, says string
		status     int
	}{
		{`{"type":"code-server","profile":"desk"}`, "is a desktop profile, and this request starts VS Code sessions; launch it with POST /api/v1/apps (type", http.StatusBadRequest},
		{`{"type":"desktop","profile":"qgis"}`, "is a vscode profile, and this request starts Desktop sessions", http.StatusBadRequest},
		{`{"profile":"desk","workdir":"/srv"}`, "workdir", http.StatusBadRequest},
	} {
		rec := ps.do(t, http.MethodPost, "/api/v1/apps", tc.body, []string{"staff"})
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
			t.Errorf("%s: status %d body %s; want %d mentioning %q", tc.body, rec.Code, rec.Body.String(), tc.status, tc.says)
		}
	}
	// With desktops off the profile is not offered, as one that does not
	// exist is not.
	ps.SetInteractiveDesktop("false")
	if rec := ps.do(t, http.MethodPost, "/api/v1/apps", `{"profile":"desk"}`, []string{"staff"}); rec.Code != http.StatusNotFound {
		t.Errorf("desktops off: status %d: %s", rec.Code, rec.Body.String())
	}
	if rec := ps.do(t, http.MethodPost, "/api/v1/apps", `{"type":"desktop","profile":"desk"}`, []string{"staff"}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("desktops off, typed: status %d: %s", rec.Code, rec.Body.String())
	}
	ps.SetInteractiveDesktop("true")
	if n := ps.submitCount(); n != before {
		t.Errorf("refused launches submitted %d jobs", n-before)
	}
}

// /auth/me does not carry the profiles: clients read
// GET /api/v1/interactive/profiles.
func TestAuthMeCarriesNoProfiles(t *testing.T) {
	ps := newProfileServer(t)
	rec := ps.do(t, http.MethodGet, "/api/v1/auth/me", "", []string{"gpu_lab"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatal(err)
	}
	if me["authenticated"] != true {
		t.Fatalf("not signed in: %s", rec.Body.String())
	}
	for k := range me {
		if strings.Contains(strings.ToLower(k), "profile") {
			t.Errorf("/auth/me has %q: %s", k, rec.Body.String())
		}
	}
	if strings.Contains(rec.Body.String(), "qgis") {
		t.Errorf("/auth/me mentions a profile: %s", rec.Body.String())
	}
	got, _ := json.Marshal(me["interactive"])
	if string(got) != `["jupyter","vscode","desktop","terminal"]` {
		t.Errorf("interactive = %s", got)
	}
	if typ := reflect.TypeFor[AuthMeResponse](); hasFieldNamed(typ, "profile") {
		t.Errorf("AuthMeResponse has a profile field")
	}
}

func hasFieldNamed(typ reflect.Type, part string) bool {
	for i := range typ.NumField() {
		f := typ.Field(i)
		if strings.Contains(strings.ToLower(f.Name+" "+f.Tag.Get("json")), part) {
			return true
		}
	}
	return false
}

// A display name is not one of the fields a profile decides: a launch
// naming a profile takes one, and the job carries it; a bad one is
// refused before anything is submitted.
func TestProfileLaunchTakesADisplayName(t *testing.T) {
	ps := newProfileServer(t)
	want := `MY.` + displayname.Attr + ` = "Field maps"`
	for _, tc := range []struct{ path, profile string }{
		{"/api/v1/apps", "qgis"},
		{"/api/v1/apps", "desk"},
		{"/api/v1/interactive/terminal", "shell"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			before := ps.submitCount()
			rec := ps.do(t, http.MethodPost, tc.path, `{"profile":"`+tc.profile+`","display_name":"  Field maps "}`, []string{"staff"})
			if ps.submitCount() != before+1 {
				t.Fatalf("did not submit: %d %s", rec.Code, rec.Body.String())
			}
			if sub := ps.lastSubmit(t); !slices.Contains(strings.Split(sub, "\n"), want) {
				t.Errorf("submit file lacks %q:\n%s", want, sub)
			}

			rec = ps.do(t, http.MethodPost, tc.path, `{"profile":"`+tc.profile+`","display_name":"a$$b"}`, []string{"staff"})
			if rec.Code != http.StatusBadRequest {
				t.Errorf("bad name: status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if ps.submitCount() != before+1 {
				t.Error("a refused name submitted a job")
			}
		})
	}
}
