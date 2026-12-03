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
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/siteapps"
)

// releaseAsset is one file a stub release carries.
type releaseAsset struct {
	name string
	body []byte
}

// releaseStub serves several tagged releases of acme/demos, each with
// its own assets, and counts downloads.
type releaseStub struct {
	server *httptest.Server
	hits   int
}

func newReleaseStub(t *testing.T, releases map[string][]releaseAsset) *releaseStub {
	t.Helper()
	s := &releaseStub{}
	mux := http.NewServeMux()
	s.server = httptest.NewServer(mux)
	for tag, assets := range releases {
		rel := githubRelease{TagName: tag}
		for _, a := range assets {
			rel.Assets = append(rel.Assets, githubAsset{
				Name: a.name, Size: int64(len(a.body)),
				DownloadURL: s.server.URL + "/dl/" + tag + "/" + a.name,
			})
			mux.HandleFunc("/dl/"+tag+"/"+a.name, func(w http.ResponseWriter, _ *http.Request) {
				s.hits++
				_, _ = w.Write(a.body)
			})
		}
		mux.HandleFunc("/repos/acme/demos/releases/tags/"+tag, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(rel)
		})
	}
	u, err := url.Parse(s.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	oldBase, oldAddr := githubAPIBase, githubStubAddr
	githubAPIBase, githubStubAddr = s.server.URL, u.Host
	t.Cleanup(func() {
		githubAPIBase, githubStubAddr = oldBase, oldAddr
		s.server.Close()
	})
	return s
}

// versionedBundle is a bundle whose app.yaml carries version, so a
// listing says which one is being served. Without index it is a zip
// the loader refuses.
func versionedBundle(t *testing.T, version string, index bool) []byte {
	t.Helper()
	entries := map[string]string{"app.yaml": "name: Demos\nversion: " + version + "\n"}
	if index {
		entries["web/index.html"] = "<html><body>demos " + version + "</body></html>"
	} else {
		entries["web/readme.txt"] = "no entry point"
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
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

// checksummed is a bundle asset with its .sha256 beside it.
func checksummed(name string, body []byte) []releaseAsset {
	return []releaseAsset{
		{name: name, body: body},
		{name: name + ".sha256", body: []byte(sha256Hex(body) + "  " + name + "\n")},
	}
}

// installDemos installs acme/demos at v1.0 under the id demos, with
// settings an upgrade must keep.
func installDemos(t *testing.T, h *Handler) {
	t.Helper()
	var body bytes.Buffer
	mw := newMultipart(t, &body, map[string]string{
		"id": "demos", "groups": "jones_lab, smith_lab", "home": "true",
		"name": "Lab demos", "description": "The lab's own demos", "icon": "flask",
		"source": "github", "repo": "acme/demos", "ref": "v1.0",
	})
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/v1/admin/site-apps", &body)
	req.Header.Set("Content-Type", mw)
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("install status = %d: %s", w.Code, w.Body.String())
	}
}

// newMultipart writes fields as a multipart form into body and
// returns its content type.
func newMultipart(t *testing.T, body *bytes.Buffer, fields map[string]string) string {
	t.Helper()
	mw := multipart.NewWriter(body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return mw.FormDataContentType()
}

// upgradeRequest is the POST the page sends.
func upgradeRequest(t *testing.T, h *Handler, id, ref string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(AdminSiteAppUpgradeRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		"/api/v1/admin/site-apps/"+id+"/upgrade", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.adminUpgradeSiteApp(w, req, id)
	return w
}

// listedDemos is the demos app from the admin listing.
func listedDemos(t *testing.T, h *Handler) AdminSiteApp {
	t.Helper()
	w := httptest.NewRecorder()
	h.adminListSiteApps(w, httptest.NewRequestWithContext(context.Background(),
		http.MethodGet, "/api/v1/admin/site-apps", nil))
	var resp AdminSiteAppsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	for _, a := range resp.Apps {
		if a.ID == "demos" {
			return a
		}
	}
	t.Fatalf("demos is not in the listing: %s", w.Body.String())
	return AdminSiteApp{}
}

// An upgrade replaces the bundle with the same asset from the named
// release, verified against its checksum, and keeps everything an
// administrator set.
func TestSiteAppUpgradeReplacesOnlyTheBundle(t *testing.T) {
	v1, v2 := versionedBundle(t, "1.0.0", true), versionedBundle(t, "2.0.0", true)
	stub := newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", v1),
		// A second .zip, so picking "the only one" would fail: the
		// upgrade has to ask for the asset it installed.
		"v2.0": append(checksummed("demos.zip", v2), releaseAsset{name: "docs.zip", body: []byte("x")}),
	})
	dir := t.TempDir()
	h := githubServer(t, dir)
	installDemos(t, h)
	before, _, err := h.siteAppUploads.Get(context.Background(), "demos")
	if err != nil {
		t.Fatal(err)
	}

	w := upgradeRequest(t, h, "demos", "v2.0")
	if w.Code != http.StatusOK {
		t.Fatalf("upgrade status = %d: %s", w.Code, w.Body.String())
	}
	// The response is the listing after the upgrade took effect.
	var resp AdminSiteAppsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Apps) != 1 || resp.Apps[0].Version != "2.0.0" {
		t.Fatalf("response listing = %+v, want demos at 2.0.0", resp.Apps)
	}
	if stub.hits != 4 { // two assets per install
		t.Errorf("downloads = %d, want 4", stub.hits)
	}

	got := listedDemos(t, h)
	if got.Version != "2.0.0" {
		t.Errorf("version = %q, want 2.0.0", got.Version)
	}
	if got.Digest != sha256Hex(v2) {
		t.Errorf("digest = %q, want the new bundle's", got.Digest)
	}
	if !got.Attested {
		t.Error("the upgraded bundle is served unattested although its checksum was verified")
	}
	if got.Source == nil || got.Source.Repo != "acme/demos" || got.Source.Ref != "v2.0" || got.Source.Asset != "demos.zip" {
		t.Errorf("source = %+v, want acme/demos v2.0 demos.zip", got.Source)
	}
	if strings.Join(got.Groups, ",") != "jones_lab,smith_lab" || !got.Home {
		t.Errorf("groups = %v home = %v; the upgrade changed who sees the app", got.Groups, got.Home)
	}
	if got.Name != "Lab demos" || got.Description != "The lab's own demos" || got.Icon != "flask" {
		t.Errorf("labels = %q %q %q; the upgrade dropped the administrator's", got.Name, got.Description, got.Icon)
	}

	after, _, err := h.siteAppUploads.Get(context.Background(), "demos")
	if err != nil {
		t.Fatal(err)
	}
	if after.Name != before.Name || after.Description != before.Description || after.Icon != before.Icon ||
		after.Home != before.Home || after.Enabled != before.Enabled ||
		strings.Join(after.Groups, ",") != strings.Join(before.Groups, ",") {
		t.Errorf("policy changed: before %+v after %+v", before, after)
	}

	//nolint:gosec // G304: dir is this test's own t.TempDir().
	side, err := os.ReadFile(filepath.Join(dir, "demos.zip.sha256"))
	if err != nil || !strings.HasPrefix(string(side), sha256Hex(v2)) {
		t.Errorf("sidecar = %q (%v), want the new bundle's checksum", side, err)
	}
}

// A settings change made after the install survives the upgrade.
func TestSiteAppUpgradeKeepsLaterSettings(t *testing.T) {
	newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", versionedBundle(t, "1.0.0", true)),
		"v2.0": checksummed("demos.zip", versionedBundle(t, "2.0.0", true)),
	})
	h := githubServer(t, t.TempDir())
	installDemos(t, h)
	if w := putSiteAppConfig(t, h, "demos", map[string]string{
		siteapps.ConfigKey("demos", "GROUPS"): "physics",
		siteapps.ConfigKey("demos", "HOME"):   "false",
	}); w.Code != http.StatusOK {
		t.Fatalf("config status = %d: %s", w.Code, w.Body.String())
	}
	if w := upgradeRequest(t, h, "demos", "v2.0"); w.Code != http.StatusOK {
		t.Fatalf("upgrade status = %d: %s", w.Code, w.Body.String())
	}
	got := listedDemos(t, h)
	if strings.Join(got.Groups, ",") != "physics" || got.Home {
		t.Errorf("groups = %v home = %v, want the settings changed after install", got.Groups, got.Home)
	}
}

// Bytes that fail their checksum, or that are not a bundle the loader
// can serve, leave the installed release serving and recorded.
func TestSiteAppUpgradeKeepsTheOldBundleOnFailure(t *testing.T) {
	v1 := versionedBundle(t, "1.0.0", true)
	v2 := versionedBundle(t, "2.0.0", true)
	broken := versionedBundle(t, "3.0.0", false)
	newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", v1),
		"v2.0": {
			{name: "demos.zip", body: v2},
			{name: "demos.zip.sha256", body: []byte(sha256Hex([]byte("other")) + "  demos.zip\n")},
		},
		"v3.0": checksummed("demos.zip", broken),
	})
	dir := t.TempDir()
	h := githubServer(t, dir)
	installDemos(t, h)

	for _, tc := range []struct{ ref, says string }{
		{"v2.0", "hashes to"},
		{"v3.0", "index.html"},
	} {
		w := upgradeRequest(t, h, "demos", tc.ref)
		if w.Code != http.StatusBadGateway {
			t.Errorf("%s: status = %d, want 502: %s", tc.ref, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%s: the refusal does not say why: %s", tc.ref, w.Body.String())
		}
		got := listedDemos(t, h)
		if got.Version != "1.0.0" || got.Digest != sha256Hex(v1) || got.Source == nil || got.Source.Ref != "v1.0" {
			t.Errorf("%s: after a refused upgrade the app is %+v, want v1.0 still served", tc.ref, got)
		}
		//nolint:gosec // G304: dir is this test's own t.TempDir().
		on, err := os.ReadFile(filepath.Join(dir, "demos.zip"))
		if err != nil || !bytes.Equal(on, v1) {
			t.Errorf("%s: the bundle on disk is no longer v1.0 (%v)", tc.ref, err)
		}
	}
}

// The release must carry the asset that was installed; another one is
// not guessed at.
func TestSiteAppUpgradeWantsTheInstalledAsset(t *testing.T) {
	newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", versionedBundle(t, "1.0.0", true)),
		"v2.0": checksummed("demos-2.0.zip", versionedBundle(t, "2.0.0", true)),
	})
	h := githubServer(t, t.TempDir())
	installDemos(t, h)
	w := upgradeRequest(t, h, "demos", "v2.0")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "demos-2.0.zip") {
		t.Errorf("the refusal does not say what the release carries: %s", w.Body.String())
	}
	if got := listedDemos(t, h); got.Version != "1.0.0" {
		t.Errorf("version = %q, want 1.0.0 still served", got.Version)
	}
}

// Upgrading publishes code, so it needs what installing from a release
// needs, and nothing is fetched when that is missing.
func TestSiteAppUpgradeNeedsTheInstallGrant(t *testing.T) {
	stub := newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", versionedBundle(t, "1.0.0", true)),
		"v2.0": checksummed("demos.zip", versionedBundle(t, "2.0.0", true)),
	})
	for _, tc := range []struct {
		name string
		off  func(h *Handler)
	}{
		{"upload off", func(h *Handler) { h.siteAppUpload = false }},
		{"github off", func(h *Handler) { h.siteAppGitHub = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := githubServer(t, t.TempDir())
			installDemos(t, h)
			stub.hits = 0
			tc.off(h)
			w := upgradeRequest(t, h, "demos", "v2.0")
			if w.Code != http.StatusForbidden {
				t.Errorf("status = %d, want 403: %s", w.Code, w.Body.String())
			}
			if stub.hits != 0 {
				t.Errorf("%d downloads were made without the grant", stub.hits)
			}
		})
	}
}

// The route sits behind the admin check like the rest of the page.
func TestSiteAppUpgradeRouteRequiresAdmin(t *testing.T) {
	stub := newReleaseStub(t, map[string][]releaseAsset{
		"v2.0": checksummed("demos.zip", versionedBundle(t, "2.0.0", true)),
	})
	h := githubServer(t, t.TempDir())
	body, _ := json.Marshal(AdminSiteAppUpgradeRequest{Ref: "v2.0"})
	w := httptest.NewRecorder()
	h.handleAdminSiteApps(w, httptest.NewRequestWithContext(context.Background(), http.MethodPost,
		"/api/v1/admin/site-apps/demos/upgrade", bytes.NewReader(body)))
	if w.Code == http.StatusOK || w.Code == http.StatusNotFound || w.Code == http.StatusMethodNotAllowed {
		t.Errorf("status = %d without an admin session: %s", w.Code, w.Body.String())
	}
	if stub.hits != 0 {
		t.Errorf("%d downloads were made for an unauthenticated caller", stub.hits)
	}
}

// What cannot be upgraded says so, before anything is fetched.
func TestSiteAppUpgradeRefusals(t *testing.T) {
	stub := newReleaseStub(t, map[string][]releaseAsset{
		"v1.0": checksummed("demos.zip", versionedBundle(t, "1.0.0", true)),
		"v2.0": checksummed("demos.zip", versionedBundle(t, "2.0.0", true)),
	})
	dir := t.TempDir()
	publishSiteApp(t, dir, "cryoem", "jones_lab")
	h := githubServer(t, dir)
	installDemos(t, h)
	if w := httptestUpload(t, h, "byhand"); w.Code != http.StatusOK {
		t.Fatalf("upload status = %d: %s", w.Code, w.Body.String())
	}
	stub.hits = 0

	for _, tc := range []struct {
		id, ref string
		status  int
		says    string
	}{
		{"demos", "", http.StatusBadRequest, "tag"},
		{"demos", "latest", http.StatusBadRequest, "tag"},
		{"demos", "../v2", http.StatusBadRequest, "not a tag"},
		{"byhand", "v2.0", http.StatusConflict, "from a file"},
		{"nosuch", "v2.0", http.StatusNotFound, "not published"},
		{"cryoem", "v2.0", http.StatusConflict, "configuration"},
	} {
		w := upgradeRequest(t, h, tc.id, tc.ref)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.says) {
			t.Errorf("%s@%q: %d %s, want %d mentioning %q", tc.id, tc.ref, w.Code, w.Body.String(), tc.status, tc.says)
		}
	}
	if stub.hits != 0 {
		t.Errorf("%d downloads were made for requests that were refused", stub.hits)
	}
}

// httptestUpload uploads a file bundle under id.
func httptestUpload(t *testing.T, h *Handler, id string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, uploadRequest(t, id, "jones_lab", uploadBundleZip(t, "ByHand")))
	return w
}

// A bundle the loader cannot serve is refused before it is written,
// rather than recorded and then silently not published.
func TestSiteAppUploadRefusesABundleThatCannotLoad(t *testing.T) {
	dir := t.TempDir()
	h := githubServer(t, dir)
	w := httptest.NewRecorder()
	h.adminUploadSiteApp(w, uploadRequest(t, "broken", "jones_lab", versionedBundle(t, "1.0.0", false)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "index.html") {
		t.Fatalf("status = %d, want 400 naming what is missing: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "broken.zip")); !os.IsNotExist(err) {
		t.Error("the refused bundle was written to the apps directory")
	}
	if _, found, _ := h.siteAppUploads.Get(context.Background(), "broken"); found {
		t.Error("the refused bundle was recorded")
	}
}
