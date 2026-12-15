// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package siteapps

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

const settingsManifest = `name: Interactive
settings:
  - name: APPS
    description: Session types offered, in drop-down order.
    default: jupyter, terminal
  - name: JUPYTER_IMAGE
    description: Default image in the Custom JupyterLab form.
  - name: UNSET_ONE
`

func TestBundleManifestReadsSettings(t *testing.T) {
	m, err := ParseBundleManifest([]byte(settingsManifest))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []SettingDecl{
		{Name: "APPS", Description: "Session types offered, in drop-down order.", Default: "jupyter, terminal"},
		{Name: "JUPYTER_IMAGE", Description: "Default image in the Custom JupyterLab form."},
		{Name: "UNSET_ONE"},
	}
	if len(m.Settings) != len(want) {
		t.Fatalf("settings = %+v, want %+v", m.Settings, want)
	}
	for i := range want {
		if m.Settings[i] != want[i] {
			t.Errorf("setting %d = %+v, want %+v", i, m.Settings[i], want[i])
		}
	}
}

func TestBundleManifestRefusesBadSettings(t *testing.T) {
	many := strings.Builder{}
	many.WriteString("name: X\nsettings:\n")
	for i := 0; i <= maxSettings; i++ {
		fmt.Fprintf(&many, "  - name: S%d\n", i)
	}
	cases := map[string]string{
		"lower case":        "name: X\nsettings:\n  - name: apps\n",
		"leading digit":     "name: X\nsettings:\n  - name: 1APPS\n",
		"leading _":         "name: X\nsettings:\n  - name: _APPS\n",
		"hyphen":            "name: X\nsettings:\n  - name: MY-APPS\n",
		"empty":             "name: X\nsettings:\n  - description: no name\n",
		"duplicate":         "name: X\nsettings:\n  - name: APPS\n  - name: APPS\n",
		"unknown field":     "name: X\nsettings:\n  - name: APPS\n    secret: true\n",
		"too many":          many.String(),
		"reserved GROUPS":   "name: X\nsettings:\n  - name: GROUPS\n",
		"reserved HOME":     "name: X\nsettings:\n  - name: HOME\n",
		"reserved ENABLED":  "name: X\nsettings:\n  - name: ENABLED\n",
		"reserved NAME":     "name: X\nsettings:\n  - name: NAME\n",
		"reserved DESCRIPT": "name: X\nsettings:\n  - name: DESCRIPTION\n",
		"reserved ICON":     "name: X\nsettings:\n  - name: ICON\n",
		"ends in _GROUPS":   "name: X\nsettings:\n  - name: ALLOWED_GROUPS\n",
		"ends in _HOME":     "name: X\nsettings:\n  - name: LAB_HOME\n",
		"ends in _ENABLED":  "name: X\nsettings:\n  - name: GPU_ENABLED\n",
		"ends in _NAME":     "name: X\nsettings:\n  - name: QUEUE_NAME\n",
		"ends in _DESCRIPT": "name: X\nsettings:\n  - name: LONG_DESCRIPTION\n",
		"ends in _ICON":     "name: X\nsettings:\n  - name: APP_ICON\n",
	}
	for name, doc := range cases {
		if _, err := ParseBundleManifest([]byte(doc)); err == nil {
			t.Errorf("%s: manifest was accepted", name)
		}
	}

	// A built-in inside a name, or one not preceded by "_", is fine.
	for _, ok := range []string{"GROUPSIZE", "HOMEDIR", "NAMES", "MYICON", "ICON_SET"} {
		if _, err := ParseBundleManifest([]byte("name: X\nsettings:\n  - name: " + ok + "\n")); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}

	// Exactly the cap is fine.
	atCap := strings.Builder{}
	atCap.WriteString("name: X\nsettings:\n")
	for i := 0; i < maxSettings; i++ {
		fmt.Fprintf(&atCap, "  - name: S%d\n", i)
	}
	if _, err := ParseBundleManifest([]byte(atCap.String())); err != nil {
		t.Errorf("%d settings refused: %v", maxSettings, err)
	}
}

// recordingParams notes every parameter name it is asked for.
type recordingParams struct {
	*testParams
	mu    sync.Mutex
	asked map[string]bool
}

func (p *recordingParams) Get(key string) (string, bool) {
	p.mu.Lock()
	p.asked[strings.ToUpper(key)] = true
	p.mu.Unlock()
	return p.testParams.Get(key)
}

// pageGlobal fetches an app's page and decodes window.__HTCONDOR_APP__.
func pageGlobal(t *testing.T, h *Handler, id string) (appGlobal, string) {
	t.Helper()
	rec := get(h, "/site/"+id+"/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /site/%s/: status %d", id, rec.Code)
	}
	body := rec.Body.String()
	start := strings.Index(body, "window.__HTCONDOR_APP__=")
	if start < 0 {
		t.Fatalf("no app global: %s", body)
	}
	raw := body[start+len("window.__HTCONDOR_APP__="):]
	end := strings.Index(raw, ";</script>")
	if end < 0 {
		t.Fatalf("the app global is not terminated: %s", raw)
	}
	var got appGlobal
	if err := json.Unmarshal([]byte(raw[:end]), &got); err != nil {
		t.Fatalf("app global is not JSON (%v): %s", err, raw[:end])
	}
	return got, body
}

func settingsHandler(t *testing.T, cfg Params, id string) (*Handler, *Library) {
	t.Helper()
	dir := t.TempDir()
	writeBundle(t, dir, id, settingsManifest, defaultFiles())
	lib := NewLibrary(dir, NewConfigPolicy(cfg))
	t.Cleanup(func() { _ = lib.Close() })
	if _, problems := lib.Reload(); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	identify := func(*http.Request) Caller { return Caller{Authenticated: true, Groups: []string{"lab"}} }
	return NewHandler(lib, identify, nil), lib
}

// A declared setting that is set reaches the page; one that is unset
// is absent; a parameter the bundle did not declare is never even
// read, let alone handed over.
func TestOnlyDeclaredSettingsReachThePage(t *testing.T) {
	cfg := &recordingParams{testParams: newTestParams(), asked: map[string]bool{}}
	setPolicy(cfg.testParams, "interactive", "lab",
		"APPS", "jupyter, desktop, vscode, terminal",
		"JUPYTER_IMAGE", "docker://quay.io/jupyter/scipy-notebook",
		// Set, but not declared by the bundle.
		"SECRET_TOKEN", "hunter2")
	h, _ := settingsHandler(t, cfg, "interactive")

	got, body := pageGlobal(t, h, "interactive")
	want := map[string]string{
		"APPS":          "jupyter, desktop, vscode, terminal",
		"JUPYTER_IMAGE": "docker://quay.io/jupyter/scipy-notebook",
	}
	if !maps.Equal(got.Settings, want) {
		t.Errorf("settings = %v, want %v", got.Settings, want)
	}
	if strings.Contains(body, "hunter2") || strings.Contains(body, "SECRET_TOKEN") {
		t.Errorf("an undeclared parameter reached the page: %s", body)
	}
	if cfg.asked["HTTP_API_SITE_APP_INTERACTIVE_SECRET_TOKEN"] {
		t.Error("an undeclared parameter was read from the configuration")
	}
	if !cfg.asked["HTTP_API_SITE_APP_INTERACTIVE_UNSET_ONE"] {
		t.Error("a declared parameter was not looked up; the gate test above proves nothing")
	}
}

// An app with no settings still gets an object, so a page can index
// it without a guard.
func TestSettingsIsAlwaysAnObject(t *testing.T) {
	h := twoAppHandler(t, true, "smith_lab")
	rec := get(h, "/site/cryoem/")
	if !strings.Contains(rec.Body.String(), `"settings":{}`) {
		t.Errorf("no empty settings object: %s", rec.Body.String())
	}
}

// An empty value is unset, as it is for every other parameter.
func TestEmptySettingIsOmitted(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "interactive", "lab", "APPS", "   ", "JUPYTER_IMAGE", "img")
	h, _ := settingsHandler(t, cfg, "interactive")
	got, _ := pageGlobal(t, h, "interactive")
	if _, ok := got.Settings["APPS"]; ok {
		t.Errorf("an empty APPS was handed to the page: %v", got.Settings)
	}
}

// The id is folded into the parameter name the way every other per-app
// parameter folds it.
func TestSettingKeyUsesTheMacroID(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "my-app", "lab")
	cfg.m["HTTP_API_SITE_APP_MY_APP_APPS"] = "terminal"
	h, _ := settingsHandler(t, cfg, "my-app")
	got, _ := pageGlobal(t, h, "my-app")
	if got.Settings["APPS"] != "terminal" {
		t.Errorf("settings = %v, want APPS from HTTP_API_SITE_APP_MY_APP_APPS", got.Settings)
	}
}

// A reconfigure installs a freshly read configuration and rescans; the
// page must then carry the new value, not the one it was first built
// with.
func TestSettingsFollowAReconfigure(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "interactive", "lab", "APPS", "jupyter")
	h, lib := settingsHandler(t, cfg, "interactive")
	if got, _ := pageGlobal(t, h, "interactive"); got.Settings["APPS"] != "jupyter" {
		t.Fatalf("APPS = %q before the change", got.Settings["APPS"])
	}

	next := newTestParams()
	setPolicy(next, "interactive", "lab", "APPS", "terminal", "JUPYTER_IMAGE", "img")
	lib.SetPolicySource(NewConfigPolicy(next))
	if _, problems := lib.Reload(); len(problems) != 0 {
		t.Fatalf("problems: %v", problems)
	}
	got, _ := pageGlobal(t, h, "interactive")
	if got.Settings["APPS"] != "terminal" || got.Settings["JUPYTER_IMAGE"] != "img" {
		t.Errorf("settings after reconfigure = %v", got.Settings)
	}
}

// The value is the operator's, but it lands in an inline script. One
// holding </script> must come back as data, not end the element.
func TestSettingValueCannotLeaveTheScript(t *testing.T) {
	hostile := "</script><script>alert(1)</script>  &<!--"
	app := App{ID: "interactive", Name: "Interactive", Settings: map[string]string{"APPS": hostile}}
	head, err := HeadHTML(app)
	if err != nil {
		t.Fatal(err)
	}
	s := string(head)
	// One for the inline global, one for the overlay script.
	if n := strings.Count(s, "</script>"); n != 2 {
		t.Errorf("head holds %d </script>, want 2: %s", n, s)
	}
	for _, bad := range []string{"<script>alert", " ", " ", "<!--"} {
		if strings.Contains(s, bad) {
			t.Errorf("head holds %q unescaped: %s", bad, s)
		}
	}

	// And it still decodes to what was set.
	start := strings.Index(s, "window.__HTCONDOR_APP__=") + len("window.__HTCONDOR_APP__=")
	end := strings.Index(s[start:], ";</script>")
	var got appGlobal
	if err := json.Unmarshal([]byte(s[start:start+end]), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Settings["APPS"] != hostile {
		t.Errorf("APPS = %q, want %q", got.Settings["APPS"], hostile)
	}
}

// escapeScriptJSON is the second line of defence, behind json.Marshal's
// own HTML escaping. It must hold on its own.
func TestEscapeScriptJSON(t *testing.T) {
	in := "\"</script>&  \""
	out := escapeScriptJSON(in)
	if strings.ContainsAny(out, "<>&  ") {
		t.Errorf("escapeScriptJSON(%q) = %q, still holds a character it must escape", in, out)
	}
	var back string
	if err := json.Unmarshal([]byte(out), &back); err != nil || back != "</script>&  " {
		t.Errorf("escaped JSON decodes to %q (%v)", back, err)
	}
}

// A database-backed source hands over its stored values the same way.
func TestAppSettingsFromAMap(t *testing.T) {
	decls := []SettingDecl{{Name: "APPS"}, {Name: "UNSET"}}
	got := AppSettings(decls, SettingMap{"APPS": "terminal", "UNDECLARED": "x"})
	if !maps.Equal(got, map[string]string{"APPS": "terminal"}) {
		t.Errorf("AppSettings = %v", got)
	}
	if AppSettings(decls, nil) != nil {
		t.Error("a nil source answered settings")
	}
}

// Surrounding whitespace is trimmed, as the admin page trims what it
// stores, so the two paths hand the page the same value.
func TestSettingValuesAreTrimmed(t *testing.T) {
	got := AppSettings([]SettingDecl{{Name: "APPS"}}, SettingMap{"APPS": "  jupyter, terminal \t"})
	if got["APPS"] != "jupyter, terminal" {
		t.Errorf("APPS = %q", got["APPS"])
	}
}

// settingsLibrary loads bundles (id -> app.yaml) under cfg and reloads
// once, returning what the scan reported.
func settingsLibrary(t *testing.T, src PolicySource, bundles map[string]string) (*Library, []error) {
	t.Helper()
	dir := t.TempDir()
	for id, manifest := range bundles {
		writeBundle(t, dir, id, manifest, defaultFiles())
	}
	lib := NewLibrary(dir, src)
	t.Cleanup(func() { _ = lib.Close() })
	_, problems := lib.Reload()
	return lib, problems
}

func problemsMention(problems []error, words ...string) bool {
	for _, p := range problems {
		all := true
		for _, w := range words {
			all = all && strings.Contains(p.Error(), w)
		}
		if all {
			return true
		}
	}
	return false
}

// Setting PRIVATE_TOKEN of "lab" and setting TOKEN of "lab-private" are
// one parameter, HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN. Neither app gets
// it, and the operator is told which two apps share it.
func TestASettingNamedLikeAnotherAppsIsWithheld(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "lab", "*", "PRIVATE_TOKEN", "x", "OPEN", "fine")
	setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi")
	lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"lab":         "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n  - name: OPEN\n",
		"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
	})
	lab, ok := lib.Get("lab")
	if !ok {
		t.Fatalf("lab not published: %v", problems)
	}
	if _, leaked := lab.App.Settings["PRIVATE_TOKEN"]; leaked {
		t.Errorf("lab's page carries a parameter lab-private also has: %v", lab.App.Settings)
	}
	if lab.App.Settings["OPEN"] != "fine" {
		t.Errorf("a setting that collides with nothing was withheld too: %v", lab.App.Settings)
	}
	priv, _ := lib.Get("lab-private")
	if _, ok := priv.App.Settings["TOKEN"]; ok {
		t.Errorf("lab-private still gets the shared parameter: %v", priv.App.Settings)
	}
	if !problemsMention(problems, `"lab"`, `"lab-private"`, "HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN") {
		t.Errorf("the collision was not reported naming both apps: %v", problems)
	}
}

// The same check against another app's built-in parameter, should a
// name ever get past the manifest's reserved-suffix rule.
func TestASettingNamedLikeAnotherAppsBuiltinIsWithheld(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "lab", "*")
	setPolicy(cfg, "lab-x", "pi_only")
	lib, _ := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"lab":   "name: Lab\n",
		"lab-x": "name: Lab X\n",
	})
	// Built by hand: the manifest parser refuses X_GROUPS.
	snap := lib.snap.load()
	lab := snap.byID["lab"]
	lab.App.DeclaredSettings = []SettingDecl{{Name: "X_GROUPS"}}
	lab.App.Settings = map[string]string{"X_GROUPS": "pi_only"}
	lab.App.settingsFromConfig = true
	problems := withholdCollidingSettings(snap, map[string]string{"LAB": "lab", "LAB_X": "lab-x"})
	if _, ok := lab.App.Settings["X_GROUPS"]; ok || len(problems) != 1 {
		t.Errorf("settings %v, problems %v", lab.App.Settings, problems)
	}
}

// A declared setting cannot end in _GROUPS, so no value written for an
// app's setting can be the GROUPS of another app; and a parameter of
// that shape that no bundle answers to is reported as one.
func TestASettingCannotBeAnotherAppsGroups(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "interactive", "lab", "ALLOWED_GROUPS", "*")
	lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"interactive": "name: Interactive\nsettings:\n  - name: ALLOWED_GROUPS\n",
	})
	if _, ok := lib.Get("interactive"); ok {
		t.Error("a bundle declaring ALLOWED_GROUPS was published")
	}
	if !problemsMention(problems, "HTTP_API_SITE_APP_INTERACTIVE_ALLOWED_GROUPS", "no bundle") {
		t.Errorf("the orphaned GROUPS parameter was not reported: %v", problems)
	}
}

// fakeUploads stands in for the database source: an uploaded app whose
// settings come from its own row, not the configuration.
type fakeUploads map[string]Policy

func (f fakeUploads) Policy(id string) (Policy, bool) { p, ok := f[id]; return p, ok }
func (f fakeUploads) DeclaredIDs() []string {
	out := make([]string, 0, len(f))
	for id := range f {
		out = append(out, MacroID(id))
	}
	return out
}

// An uploaded app's settings never come from the configuration, so
// nothing about it may hide a configuration parameter nothing reads.
func TestAnUploadedAppHidesNoOrphan(t *testing.T) {
	cfg := newTestParams()
	cfg.m["HTTP_API_SITE_APP_INTERACTIVE_ALLOWED_GROUPS"] = "physics"
	on := true
	up := fakeUploads{"interactive": {Groups: []string{"lab"}, Enabled: &on,
		Settings: SettingMap{"ALLOWED": "gpu_users"}}}
	_, problems := settingsLibrary(t, Chain{NewConfigPolicy(cfg), up}, map[string]string{
		"interactive": "name: Interactive\nsettings:\n  - name: ALLOWED\n",
	})
	if !problemsMention(problems, "HTTP_API_SITE_APP_INTERACTIVE_ALLOWED_GROUPS") {
		t.Errorf("HTTP_API_SITE_APP_INTERACTIVE_ALLOWED_GROUPS is read by nothing, but was not "+
			"reported: %v", problems)
	}
}

// Values are bounded one by one and in total; what is over is withheld
// and reported, and the rest still reaches the page.
func TestSettingValuesAreBounded(t *testing.T) {
	big := strings.Repeat("x", MaxSettingValueBytes+1)
	cfg := newTestParams()
	setPolicy(cfg, "a", "lab", "BIG", big, "SMALL", "ok")
	lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"a": "name: A\nsettings:\n  - name: BIG\n  - name: SMALL\n",
	})
	e, _ := lib.Get("a")
	if _, present := e.App.Settings["BIG"]; present || e.App.Settings["SMALL"] != "ok" {
		t.Errorf("settings = %v (BIG present: %v)", len(e.App.Settings), present)
	}
	if !problemsMention(problems, "HTTP_API_SITE_APP_A_BIG", "limit") {
		t.Errorf("the oversized value was not reported: %v", problems)
	}

	// Each value at the cap, but too many of them.
	at := strings.Repeat("y", MaxSettingValueBytes)
	n := MaxSettingsBytes/MaxSettingValueBytes + 1
	cfg = newTestParams()
	setPolicy(cfg, "b", "lab")
	manifest := "name: B\nsettings:\n"
	for i := range n {
		manifest += fmt.Sprintf("  - name: S%d\n", i)
		cfg.m[ConfigKey("b", fmt.Sprintf("S%d", i))] = at
	}
	lib, problems = settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{"b": manifest})
	e, _ = lib.Get("b")
	if len(e.App.Settings) != 0 {
		t.Errorf("%d settings passed although they total over the limit", len(e.App.Settings))
	}
	if !problemsMention(problems, `"b"`, "total") {
		t.Errorf("the total was not reported: %v", problems)
	}

	// Exactly at both limits passes.
	cfg = newTestParams()
	setPolicy(cfg, "c", "lab")
	manifest = "name: C\nsettings:\n"
	for i := range MaxSettingsBytes / MaxSettingValueBytes {
		manifest += fmt.Sprintf("  - name: S%d\n", i)
		cfg.m[ConfigKey("c", fmt.Sprintf("S%d", i))] = at
	}
	lib, problems = settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{"c": manifest})
	e, _ = lib.Get("c")
	if len(e.App.Settings) != MaxSettingsBytes/MaxSettingValueBytes || len(problems) != 0 {
		t.Errorf("at the limits: %d settings, problems %v", len(e.App.Settings), problems)
	}
}

// The parameter is lab-private's whether or not lab-private is being
// served: disabled, unconfigured, absent from the directory, or known
// only by a built-in parameter.
func TestASettingIsWithheldWhateverTheOtherAppsState(t *testing.T) {
	both := map[string]string{
		"lab":         "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n",
		"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
	}
	labOnly := map[string]string{"lab": both["lab"]}
	cases := []struct {
		name    string
		bundles map[string]string
		setup   func(cfg *testParams)
	}{
		{"published", both, func(cfg *testParams) {
			setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi")
		}},
		{"disabled", both, func(cfg *testParams) {
			setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi", "ENABLED", "false")
		}},
		{"bundle found, unconfigured", both, func(cfg *testParams) {
			cfg.m["HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN"] = "only-for-pi"
		}},
		{"configured, bundle absent", labOnly, func(cfg *testParams) {
			setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi")
		}},
		{"known only by ENABLED", labOnly, func(cfg *testParams) {
			cfg.m["HTTP_API_SITE_APP_LAB_PRIVATE_ENABLED"] = "false"
			cfg.m["HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN"] = "only-for-pi"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newTestParams()
			setPolicy(cfg, "lab", "*", "OPEN", "fine")
			tc.setup(cfg)
			bundles := map[string]string{}
			for id, m := range tc.bundles {
				bundles[id] = strings.Replace(m, "  - name: PRIVATE_TOKEN\n",
					"  - name: PRIVATE_TOKEN\n  - name: OPEN\n", 1)
			}
			lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), bundles)
			lab, ok := lib.Get("lab")
			if !ok {
				t.Fatalf("lab not published: %v", problems)
			}
			if v, leaked := lab.App.Settings["PRIVATE_TOKEN"]; leaked {
				t.Errorf("lab gets %q from lab-private's parameter", v)
			}
			if lab.App.Settings["OPEN"] != "fine" {
				t.Errorf("an unrelated setting was withheld: %v", lab.App.Settings)
			}
			if !problemsMention(problems, `"lab"`, "HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN") {
				t.Errorf("not reported: %v", problems)
			}
		})
	}
}

// Nothing names an app LAB_PRIVATE anywhere: the parameter is lab's,
// and lab gets it. This is the accepted limit of the check.
func TestASettingWithNoOtherClaimantIsPassed(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "lab", "*", "PRIVATE_TOKEN", "lab-value")
	lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"lab": "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n",
	})
	lab, _ := lib.Get("lab")
	if lab.App.Settings["PRIVATE_TOKEN"] != "lab-value" || len(problems) != 0 {
		t.Errorf("settings %v, problems %v", lab.App.Settings, problems)
	}
}

// The longer id's own parameters are its own: lab-private's TOKEN is
// not withheld because an app "lab" exists, only when lab reads the
// same parameter.
func TestTheLongerIDKeepsItsOwnSettings(t *testing.T) {
	cfg := newTestParams()
	setPolicy(cfg, "lab", "*")
	setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi")
	lib, problems := settingsLibrary(t, NewConfigPolicy(cfg), map[string]string{
		"lab":         "name: Lab\nsettings:\n  - name: OTHER\n",
		"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
	})
	priv, _ := lib.Get("lab-private")
	if priv.App.Settings["TOKEN"] != "only-for-pi" || len(problems) != 0 {
		t.Errorf("settings %v, problems %v", priv.App.Settings, problems)
	}
}

// An uploaded app's settings come from its own row, so a collision of
// parameter names never withholds them; the configured app's reading
// of the shared name still is.
func TestAnUploadedAppsSettingsAreNotWithheld(t *testing.T) {
	on := true
	t.Run("uploaded app has the longer id", func(t *testing.T) {
		cfg := newTestParams()
		setPolicy(cfg, "lab", "*", "PRIVATE_TOKEN", "lab-value")
		up := fakeUploads{"lab-private": {Groups: []string{"pi_only"}, Enabled: &on,
			Settings: SettingMap{"TOKEN": "db-value"}}}
		lib, problems := settingsLibrary(t, Chain{NewConfigPolicy(cfg), up}, map[string]string{
			"lab":         "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n",
			"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
		})
		lab, _ := lib.Get("lab")
		priv, _ := lib.Get("lab-private")
		if priv.App.Settings["TOKEN"] != "db-value" {
			t.Errorf("the uploaded app's own setting was withheld: %v", priv.App.Settings)
		}
		if _, ok := lab.App.Settings["PRIVATE_TOKEN"]; ok {
			t.Errorf("the configured app still reads the shared parameter: %v", lab.App.Settings)
		}
		if problemsMention(problems, `not passed to "lab-private"`) {
			t.Errorf("the uploaded app is reported as withheld: %v", problems)
		}
	})
	t.Run("uploaded app has the shorter id", func(t *testing.T) {
		cfg := newTestParams()
		setPolicy(cfg, "lab-private", "pi_only", "TOKEN", "only-for-pi")
		up := fakeUploads{"lab": {Groups: []string{"*"}, Enabled: &on,
			Settings: SettingMap{"PRIVATE_TOKEN": "db-value"}}}
		lib, problems := settingsLibrary(t, Chain{NewConfigPolicy(cfg), up}, map[string]string{
			"lab":         "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n",
			"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
		})
		lab, _ := lib.Get("lab")
		priv, _ := lib.Get("lab-private")
		if lab.App.Settings["PRIVATE_TOKEN"] != "db-value" || priv.App.Settings["TOKEN"] != "only-for-pi" {
			t.Errorf("lab %v, lab-private %v, problems %v", lab.App.Settings, priv.App.Settings, problems)
		}
	})
}

// KnownIDs sees an id through any built-in parameter, set or empty.
func TestConfigKnownIDsCoversEveryBuiltin(t *testing.T) {
	cfg := newTestParams()
	cfg.m["HTTP_API_SITE_APP_A_GROUPS"] = "x"
	cfg.m["HTTP_API_SITE_APP_B_X_ENABLED"] = "false"
	cfg.m["HTTP_API_SITE_APP_C_HOME"] = ""
	cfg.m["HTTP_API_SITE_APP_D_TOKEN"] = "not a built-in"
	got := NewConfigPolicy(cfg).KnownIDs()
	if want := []string{"A", "B_X", "C"}; !slices.Equal(got, want) {
		t.Errorf("KnownIDs = %v, want %v", got, want)
	}
}
