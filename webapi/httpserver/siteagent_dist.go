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
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Agent builds are handed out as dist.go describes: from
// HTTP_API_SITE_AGENT_DIR, then the embed_site_agent builds, then this
// server's own binary run as `htcondor-api site-agent`.

const (
	siteAgentBuildPrefix = "htcondor-site-agent-"

	// Anonymous callers: the install scripts, the manifests and the
	// builds, the client's (client_dist.go) included. Per address,
	// generous for a person and their colleagues, small for a crawler.
	siteAgentDistPerMinute = 30
	siteAgentDistBurst     = 30
)

// siteAgentDistribution is where the agent's builds come from.
func (h *Handler) siteAgentDistribution() distribution {
	d := distribution{
		what:     "agent",
		prefix:   siteAgentBuildPrefix,
		dir:      h.siteAgent.Dir,
		embedded: embeddedSiteAgentBuilds(),
		command:  []string{"htcondor-site-agent"},
	}
	if h.siteAgent.SelfBuild {
		d.self = []string{"htcondor-api", "site-agent"}
	}
	return d
}

// siteAgentServerURL is the URL agents reach this server at: the OAuth2
// issuer, since the agent's sign-in uses it anyway.
func (h *Handler) siteAgentServerURL() string {
	if h.oauth2Provider == nil {
		return ""
	}
	return strings.TrimRight(h.oauth2Provider.config.AccessTokenIssuer, "/")
}

// handleSiteAgentManifest serves GET /agent/manifest.
func (h *Handler) handleSiteAgentManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowDistRequest(w, r) {
		return
	}
	h.serveDistManifest(w, r, h.siteAgentDistribution())
}

// handleSiteAgentDownload serves GET /agent/download?platform=<os>-<arch>.
func (h *Handler) handleSiteAgentDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowDistRequest(w, r) {
		return
	}
	h.serveDistDownload(w, r, h.siteAgentDistribution())
}

// handleSiteAgentInstallScript serves GET /agent/install.sh.
func (h *Handler) handleSiteAgentInstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowDistRequest(w, r) {
		return
	}
	server := h.siteAgentServerURL()
	if !scriptSafeURL(server) {
		h.writeError(w, http.StatusServiceUnavailable, "This server does not know the URL agents reach it at")
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(installScript(installScriptParams{
		server:   server,
		what:     "Installs the HTCondor site agent from @SERVER@ and enrolls it there.",
		manifest: siteagent.PathManifest,
		download: siteagent.PathDownload,
		names:    "htcondor-site-agent|htcondor-api",
		dirEnv:   "HTCONDOR_SITE_AGENT_DIR",
		usage: `# An agent already running on this host keeps running, and serves
# @SERVER@ as well as the servers it served.
# Usage: curl -fsSL @SERVER@` + siteagent.PathInstallScript + ` | sh
#    or: curl -fsSL @SERVER@` + siteagent.PathInstallScript + ` | sh -s -- [enroll options]
#        (--batch-system local runs jobs on this host directly)`,
		run: `    # shellcheck disable=SC2086 # $args is the manifest's words, split on purpose
    exec "$dir/$name" $args enroll --server "$server" "$@"`,
	})))
}

// scriptSafeURL reports whether a URL can go into an install script
// between single quotes.
func scriptSafeURL(u string) bool {
	return u != "" && !strings.ContainsAny(u, "'\\\n")
}
