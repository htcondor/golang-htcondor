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
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/siteapps"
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
	return manifestBundleZip(t, settingsAppYAML)
}

// manifestBundleZip is a bundle with the given app.yaml.
func manifestBundleZip(t *testing.T, manifest string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for entry, body := range map[string]string{
		"app.yaml":       manifest,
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

// A form drawn before the bundle stopped declaring a setting may still
// send it. Unsetting it is accepted; setting it is not.
func TestSiteAppPutUnsetsANameNoLongerDeclared(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := uploadingServer(t, dir)
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, uploadRequest(t, "interactive", "lab", settingsBundleZip(t)))
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	if w := putSiteAppConfig(t, h, "interactive", map[string]string{
		"HTTP_API_SITE_APP_INTERACTIVE_GONE": "",
	}); w.Code != http.StatusOK {
		t.Errorf("unsetting an undeclared name: %d %s", w.Code, w.Body.String())
	}
	if w := putSiteAppConfig(t, h, "interactive", map[string]string{
		"HTTP_API_SITE_APP_INTERACTIVE_GONE": "x",
	}); w.Code != http.StatusBadRequest {
		t.Errorf("setting an undeclared name: %d, want 400", w.Code)
	}
	u, _, err := h.siteAppUploads.Get(t.Context(), "interactive")
	if err != nil {
		t.Fatal(err)
	}
	if _, stored := u.Settings["GONE"]; stored {
		t.Errorf("an undeclared name was stored: %v", u.Settings)
	}
}

// The admin page refuses what the page would not be given.
func TestSiteAppPutBoundsSettingValues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := uploadingServer(t, dir)
	n := siteapps.MaxSettingsBytes/siteapps.MaxSettingValueBytes + 1
	manifest := "name: Big\nsettings:\n"
	for i := range n {
		manifest += fmt.Sprintf("  - name: S%d\n", i)
	}
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, uploadRequest(t, "big", "lab", manifestBundleZip(t, manifest)))
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}

	if w := putSiteAppConfig(t, h, "big", map[string]string{
		"HTTP_API_SITE_APP_BIG_S0": strings.Repeat("x", siteapps.MaxSettingValueBytes+1),
	}); w.Code != http.StatusBadRequest {
		t.Errorf("an oversized value: %d, want 400", w.Code)
	}

	at := strings.Repeat("y", siteapps.MaxSettingValueBytes)
	fill := map[string]string{}
	for i := range n - 1 {
		fill[fmt.Sprintf("HTTP_API_SITE_APP_BIG_S%d", i)] = at
	}
	if w := putSiteAppConfig(t, h, "big", fill); w.Code != http.StatusOK {
		t.Fatalf("settings at the total limit: %d %s", w.Code, w.Body.String())
	}
	if w := putSiteAppConfig(t, h, "big", map[string]string{
		fmt.Sprintf("HTTP_API_SITE_APP_BIG_S%d", n-1): "z",
	}); w.Code != http.StatusBadRequest {
		t.Errorf("one byte over the total: %d, want 400", w.Code)
	}
}

// A settings change and a new bundle each write only their own columns,
// so neither undoes the other whichever lands second.
func TestSiteAppUploadAndSettingsChangeDoNotRevertEachOther(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := uploadingServer(t, dir)
	store := h.siteAppUploads
	ctx := t.Context()
	if err := store.Put(ctx, siteapps.Upload{AppID: "a", Groups: []string{"lab"}, Enabled: true,
		Digest: "d1", Settings: map[string]string{"APPS": "jupyter"}}); err != nil {
		t.Fatal(err)
	}

	// An upload lands after a settings change read the row.
	if err := store.Put(ctx, siteapps.Upload{AppID: "a", Groups: []string{"other"}, Enabled: true,
		Digest: "d2"}); err != nil {
		t.Fatal(err)
	}
	image := "img"
	if found, err := store.Update(ctx, "a", siteapps.PolicyChange{
		Settings: map[string]*string{"JUPYTER_IMAGE": &image},
	}); err != nil || !found {
		t.Fatalf("update: found=%v err=%v", found, err)
	}
	u, _, err := store.Get(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if u.Digest != "d2" || len(u.Groups) != 1 || u.Groups[0] != "other" {
		t.Errorf("the settings change reverted the upload: digest %q groups %v", u.Digest, u.Groups)
	}
	if !maps.Equal(u.Settings, map[string]string{"APPS": "jupyter", "JUPYTER_IMAGE": "img"}) {
		t.Errorf("settings = %v; the upload or the change dropped one", u.Settings)
	}

	// And unsetting one leaves the other.
	if _, err := store.Update(ctx, "a", siteapps.PolicyChange{
		Settings: map[string]*string{"APPS": nil},
	}); err != nil {
		t.Fatal(err)
	}
	u, _, _ = store.Get(ctx, "a")
	if !maps.Equal(u.Settings, map[string]string{"JUPYTER_IMAGE": "img"}) {
		t.Errorf("settings after unsetting APPS = %v", u.Settings)
	}
	if found, err := store.Update(ctx, "missing", siteapps.PolicyChange{Name: &image}); err != nil || found {
		t.Errorf("update of a missing app: found=%v err=%v", found, err)
	}
}

// A setting whose parameter is also another app's is shown with its
// value and marked as not reaching the app.
func TestSiteAppConfigMarksAWithheldSetting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for id, manifest := range map[string]string{
		"lab":         "name: Lab\nsettings:\n  - name: PRIVATE_TOKEN\n",
		"lab-private": "name: Lab Private\nsettings:\n  - name: TOKEN\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, id+".zip"), manifestBundleZip(t, manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	publishSiteApp(t, dir, "lab", "*")
	publishSiteApp(t, dir, "lab-private", "pi_only")
	//nolint:gosec // G304: the test's own temporary directory
	f, err := os.OpenFile(filepath.Join(dir, policyFile), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("HTTP_API_SITE_APP_LAB_PRIVATE_TOKEN = abc\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	h := siteAppServer(t, dir)

	_, got := getSiteAppConfig(t, h, "lab")
	row := settingByName(t, got, "PRIVATE_TOKEN")
	if row.Value != "abc" || !row.Withheld {
		t.Errorf("PRIVATE_TOKEN = %+v, want its value marked withheld", row)
	}
	if e, _ := h.siteApps.Get("lab"); len(e.App.Settings) != 0 {
		t.Errorf("lab's page gets %v", e.App.Settings)
	}
}

// A stored value the bundle no longer declares is never read, so it
// does not count against the total.
func TestSiteAppPutTotalCountsOnlyDeclaredSettings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := uploadingServer(t, dir)
	n := siteapps.MaxSettingsBytes / siteapps.MaxSettingValueBytes
	manifest := "name: Big\nsettings:\n"
	for i := range n {
		manifest += fmt.Sprintf("  - name: S%d\n", i)
	}
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, uploadRequest(t, "big", "lab", manifestBundleZip(t, manifest)))
	if w.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	gone := strings.Repeat("g", siteapps.MaxSettingValueBytes)
	if _, err := h.siteAppUploads.Update(t.Context(), "big", siteapps.PolicyChange{
		Settings: map[string]*string{"GONE": &gone},
	}); err != nil {
		t.Fatal(err)
	}
	at := strings.Repeat("y", siteapps.MaxSettingValueBytes)
	fill := map[string]string{}
	for i := range n {
		fill[fmt.Sprintf("HTTP_API_SITE_APP_BIG_S%d", i)] = at
	}
	if w := putSiteAppConfig(t, h, "big", fill); w.Code != http.StatusOK {
		t.Errorf("declared settings at the limit, plus an undeclared stored one: %d %s",
			w.Code, w.Body.String())
	}
}
