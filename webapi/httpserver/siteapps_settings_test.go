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

package httpserver

import (
	"archive/zip"
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
)

const settingsAppYAML = `name: Interactive
settings:
  - name: APPS
    description: Session types offered, in drop-down order.
    default: jupyter, terminal
  - name: JUPYTER_IMAGE
    description: Default image in the Custom JupyterLab form.
`

// settingsBundleZip is a bundle whose app.yaml declares settings.
func settingsBundleZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for entry, body := range map[string]string{
		"app.yaml":       settingsAppYAML,
		"web/index.html": "<html><head></head><body>interactive</body></html>",
	} {
		w, err := zw.Create(entry)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeSettingsApp puts the bundle in dir and publishes it through the
// configuration, with extra lines appended to the fragment.
func writeSettingsApp(t *testing.T, dir, extra string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "interactive.zip"), settingsBundleZip(t), 0o600); err != nil {
		t.Fatal(err)
	}
	publishSiteApp(t, dir, "interactive", "lab")
	//nolint:gosec // G304: the test's own temporary directory
	f, err := os.OpenFile(filepath.Join(dir, policyFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(extra); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// A configured app's declared settings are listed after the server's
// own, with the author's description and default, read-only.
func TestSiteAppConfigListsDeclaredSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSettingsApp(t, dir, "HTTP_API_SITE_APP_INTERACTIVE_APPS = jupyter, desktop\n"+
		"HTTP_API_SITE_APP_INTERACTIVE_UNDECLARED = hunter2\n")
	h := siteAppServer(t, dir)

	w, got := getSiteAppConfig(t, h, "interactive")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	apps := settingByName(t, got, "APPS")
	if apps.Key != "HTTP_API_SITE_APP_INTERACTIVE_APPS" || apps.Value != "jupyter, desktop" ||
		!apps.Declared || apps.Editable ||
		apps.Description != "Session types offered, in drop-down order." ||
		apps.Default != "jupyter, terminal" {
		t.Errorf("APPS = %+v", apps)
	}
	img := settingByName(t, got, "JUPYTER_IMAGE")
	if img.Value != "" || !img.Declared {
		t.Errorf("JUPYTER_IMAGE = %+v, want declared and unset", img)
	}
	if groups := settingByName(t, got, "GROUPS"); groups.Declared {
		t.Error("GROUPS is reported as app-declared")
	}
	for _, s := range got.Settings {
		if s.Setting == "UNDECLARED" || s.Value == "hunter2" {
			t.Errorf("an undeclared parameter is listed: %+v", s)
		}
	}
}

// condor_reconfig hands the server a new configuration; the published
// app must carry the new values from then on.
func TestSiteAppSettingsFollowAReconfigure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeSettingsApp(t, dir, "HTTP_API_SITE_APP_INTERACTIVE_APPS = jupyter\n")
	h := siteAppServer(t, dir)

	entry, ok := h.siteApps.Get("interactive")
	if !ok || entry.App.Settings["APPS"] != "jupyter" {
		t.Fatalf("before: %+v", entry)
	}

	next, err := config.NewFromReader(bytes.NewBufferString(
		"HTTP_API_SITE_APP_INTERACTIVE_GROUPS = lab\n" +
			"HTTP_API_SITE_APP_INTERACTIVE_APPS = terminal\n"))
	if err != nil {
		t.Fatal(err)
	}
	h.SetSiteAppPolicy(next)

	entry, ok = h.siteApps.Get("interactive")
	if !ok {
		t.Fatal("the app is gone after the reconfigure")
	}
	if !maps.Equal(entry.App.Settings, map[string]string{"APPS": "terminal"}) {
		t.Errorf("settings after reconfigure = %v", entry.App.Settings)
	}
}

// An uploaded app's declared settings are editable here, take effect
// on the rescan the write triggers, and survive a new bundle.
func TestSiteAppUploadedSettingsAreEditable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := uploadingServer(t, dir)

	upload := func() {
		t.Helper()
		w := httptest.NewRecorder()
		h.adminUploadSiteApp(w, uploadRequest(t, "interactive", "lab", settingsBundleZip(t)))
		if w.Code != http.StatusOK {
			t.Fatalf("upload: %d %s", w.Code, w.Body.String())
		}
	}
	upload()

	_, got := getSiteAppConfig(t, h, "interactive")
	if apps := settingByName(t, got, "APPS"); !apps.Editable || !apps.Declared {
		t.Fatalf("APPS on an uploaded app = %+v, want editable", apps)
	}

	w := putSiteAppConfig(t, h, "interactive", map[string]string{
		"HTTP_API_SITE_APP_INTERACTIVE_APPS":          "terminal, vscode",
		"HTTP_API_SITE_APP_INTERACTIVE_JUPYTER_IMAGE": "docker://img",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	entry, _ := h.siteApps.Get("interactive")
	want := map[string]string{"APPS": "terminal, vscode", "JUPYTER_IMAGE": "docker://img"}
	if !maps.Equal(entry.App.Settings, want) {
		t.Errorf("settings = %v, want %v", entry.App.Settings, want)
	}

	// An empty value unsets.
	w = putSiteAppConfig(t, h, "interactive", map[string]string{
		"HTTP_API_SITE_APP_INTERACTIVE_JUPYTER_IMAGE": "",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("put: %d %s", w.Code, w.Body.String())
	}
	entry, _ = h.siteApps.Get("interactive")
	if !maps.Equal(entry.App.Settings, map[string]string{"APPS": "terminal, vscode"}) {
		t.Errorf("settings after unsetting = %v", entry.App.Settings)
	}

	// A name the bundle does not declare is refused, and nothing in the
	// same request is applied.
	w = putSiteAppConfig(t, h, "interactive", map[string]string{
		"HTTP_API_SITE_APP_INTERACTIVE_APPS":       "jupyter",
		"HTTP_API_SITE_APP_INTERACTIVE_UNDECLARED": "x",
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("undeclared setting: status %d, want 400", w.Code)
	}
	entry, _ = h.siteApps.Get("interactive")
	if entry.App.Settings["APPS"] != "terminal, vscode" {
		t.Errorf("a refused request changed APPS to %q", entry.App.Settings["APPS"])
	}

	// A new bundle keeps what was set.
	upload()
	entry, _ = h.siteApps.Get("interactive")
	if entry.App.Settings["APPS"] != "terminal, vscode" {
		t.Errorf("settings after a new upload = %v", entry.App.Settings)
	}
}
