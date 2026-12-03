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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/siteapps"
)

// Upgrading an app installed from a GitHub release to another release.
//
// Only the bundle changes. The repository and the asset name are the
// ones recorded when the app was installed; the caller names the tag
// and nothing else. The app's id, groups, home flag and labels stay as
// they are. The bundle is fetched and checked exactly as a fresh
// install is: the .sha256 beside the asset, when the release has one,
// must match before the file replaces the one being served.

// AdminSiteAppUpgradeRequest is POST /api/v1/admin/site-apps/{id}/upgrade.
type AdminSiteAppUpgradeRequest struct {
	// Ref is the release tag to install. Required: "latest" is
	// refused, so what is installed is the release the administrator
	// was shown and confirmed, not one published in the meantime.
	Ref string `json:"ref"`
}

// adminUpgradeSiteApp installs another release of an app that was
// installed from one, keeping its settings.
func (s *Handler) adminUpgradeSiteApp(w http.ResponseWriter, r *http.Request, id string) {
	if err := siteapps.ValidateID(id); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.siteApps == nil {
		s.writeError(w, http.StatusServiceUnavailable,
			"Site apps are not configured; set HTTP_API_SITE_APPS_DIR")
		return
	}
	// The same grant as installing from a release, which includes the
	// upload grant: an upgrade publishes new code to the app's groups.
	if !s.siteAppGitHubAllowed() {
		msg := "This server does not fetch bundles from GitHub. Download the release asset and " +
			"publish it with Replace an app instead."
		if !s.siteAppUploadAllowed() {
			msg = "This server does not manage site apps through the web interface"
		}
		s.writeError(w, http.StatusForbidden, msg)
		return
	}
	if _, declared := s.siteAppConfigPolicy().Policy(id); declared {
		s.writeError(w, http.StatusConflict, fmt.Sprintf(
			"%q is published by this access point's configuration (%s); replace its bundle there",
			id, siteapps.ConfigKey(id, "GROUPS")))
		return
	}

	var req AdminSiteAppUpgradeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	ref := strings.TrimSpace(req.Ref)
	if ref == "" || strings.EqualFold(ref, "latest") {
		s.writeError(w, http.StatusBadRequest, "Name the release tag to install")
		return
	}

	cur, found, err := s.siteAppUploads.Get(r.Context(), id)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "site app upgrade", "app", id, "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not read this app's record")
		return
	}
	if !found {
		s.writeError(w, http.StatusNotFound, fmt.Sprintf(
			"%q was not published through this page", id))
		return
	}
	if cur.SourceRepo == "" {
		s.writeError(w, http.StatusConflict, fmt.Sprintf(
			"%q was published from a file, not a GitHub release, so there is no release to "+
				"upgrade it from. Publish the new bundle with Replace an app.", id))
		return
	}

	src, err := parseGitHubSource(cur.SourceRepo, ref, cur.SourceAsset)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	bundle, status, err := fetchGitHubBundle(r.Context(), src)
	if err != nil {
		s.writeError(w, status, err.Error())
		return
	}
	defer func() { _ = bundle.Body.Close() }()

	digest, size, err := s.writeUploadedBundle(id, bundle.Body, bundle.Expect)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "site app upgrade", "app", id, "error", err)
		// Both are news about the release rather than faults here, and
		// in both cases the bundle that was being served still is.
		if errors.Is(err, errBundleDigestMismatch) || errors.Is(err, errBundleUnloadable) {
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf(
				"%s %s was not installed: %v", src.Slug(), bundle.Ref, err))
			return
		}
		s.writeError(w, http.StatusInternalServerError, "Could not store the bundle")
		return
	}

	by := sessionUsername(s, r)
	next := siteapps.Upload{
		AppID: id, UploadedBy: by, UploadedAt: time.Now(),
		Digest: digest, SizeBytes: size,
		SourceRepo: bundle.Repo, SourceRef: bundle.Ref, SourceAsset: bundle.Asset,
	}
	ok, err := s.siteAppUploads.SetBundle(r.Context(), next)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "site app upgrade", "app", id, "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not record the upgrade")
		return
	}
	if !ok {
		// Withdrawn while the release was downloading. The bundle just
		// written has no policy, so nothing serves it.
		s.logger.Warn(logging.DestinationHTTP, "site app withdrawn during upgrade", "app", id)
		s.writeError(w, http.StatusConflict, fmt.Sprintf(
			"%q was withdrawn while the release was downloading", id))
		return
	}
	s.logger.Info(logging.DestinationHTTP, "Site app upgraded",
		"app", id, "by", by, "from", cur.SourceRef, "source", bundle.Describe(),
		"digest", digest, "bytes", size)

	s.logSiteAppReload(s.siteApps.Reload())
	s.adminListSiteApps(w, r)
}
