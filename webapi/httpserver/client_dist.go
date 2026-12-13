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
)

// The command-line client: htcondor-api's token and ssh commands without
// the server (cmd/htcondor-api-client), handed out as dist.go describes
// for
//
//	curl -fsSL https://ap.example.edu/install.sh | sh
//	curl -fsSL https://ap.example.edu/install-ssh.sh | sh
//
// Both install it as htcondor-api and sign the person in; install-ssh.sh
// then sets up this access point's SSH gateway too. What a script does is
// in its name, so the command a person is shown says it, and nobody has
// to read an option list to know what they are running.
//
// Anonymous, as the site agent's are: the person has no token yet, and
// getting one is the point. Nothing served here is secret.

// Paths the client's installers and builds are served at.
const (
	PathClientInstall    = "/install.sh"
	PathClientInstallSSH = "/install-ssh.sh"
	PathClientManifest   = "/client/manifest"
	PathClientDownload   = "/client/download"

	clientBuildPrefix = "htcondor-api-client-"
)

// ClientDistConfig says where the client's builds come from.
type ClientDistConfig struct {
	// Dir is HTTP_API_CLIENT_DIR, or the package's default.
	Dir string
	// SelfBuild says this server's binary runs the client's commands, so
	// it can be served as the client for its own platform.
	SelfBuild bool
}

func (h *Handler) clientDistribution() distribution {
	d := distribution{
		what:     "client",
		prefix:   clientBuildPrefix,
		dir:      h.client.Dir,
		embedded: embeddedClientBuilds(),
		command:  []string{"htcondor-api"},
	}
	if h.client.SelfBuild {
		d.self = []string{"htcondor-api"}
	}
	return d
}

// requireClientDist answers 503 when this server cannot sign a client
// in: the client's first act is the OAuth2 device flow.
func (h *Handler) requireClientDist(w http.ResponseWriter) bool {
	if h.oauth2Provider == nil {
		h.writeError(w, http.StatusServiceUnavailable,
			"This server does not run OAuth2, which the command-line client signs in with")
		return false
	}
	return true
}

func (h *Handler) handleClientManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireClientDist(w) || !h.allowDistRequest(w, r) {
		return
	}
	h.serveDistManifest(w, r, h.clientDistribution())
}

func (h *Handler) handleClientDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireClientDist(w) || !h.allowDistRequest(w, r) {
		return
	}
	h.serveDistDownload(w, r, h.clientDistribution())
}

// handleClientInstall serves GET /install.sh.
func (h *Handler) handleClientInstall(w http.ResponseWriter, r *http.Request) {
	h.serveClientInstall(w, r, false)
}

// handleClientInstallSSH serves GET /install-ssh.sh.
func (h *Handler) handleClientInstallSSH(w http.ResponseWriter, r *http.Request) {
	h.serveClientInstall(w, r, true)
}

func (h *Handler) serveClientInstall(w http.ResponseWriter, r *http.Request, withSSH bool) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireClientDist(w) || !h.allowDistRequest(w, r) {
		return
	}
	if withSSH {
		if !h.requireSSHToJob(w) {
			return
		}
		if h.sshCASigner == nil {
			h.writeError(w, http.StatusServiceUnavailable, "This access point does not issue SSH certificates")
			return
		}
	}
	server := h.clientServerURL()
	if server == "" {
		h.writeError(w, http.StatusServiceUnavailable, "This server does not know the URL clients reach it at")
		return
	}

	p := installScriptParams{
		server:   server,
		manifest: PathClientManifest,
		download: PathClientDownload,
		names:    "htcondor-api",
		dirEnv:   "HTCONDOR_API_DIR",
	}
	// The program is run with the terminal as its input: under
	// `curl | sh` standard input is this script, and signing in may need
	// to ask for the passphrase that protects the token store.
	if withSSH {
		p.what = "Installs htcondor-api from @SERVER@, signs you in, and sets up its SSH gateway."
		p.usage = "# Usage: curl -fsSL @SERVER@" + PathClientInstallSSH + " | sh"
		p.run = clientRun(`ssh add "$server"`)
	} else {
		p.what = "Installs htcondor-api from @SERVER@ and signs you in."
		p.usage = "# Usage: curl -fsSL @SERVER@" + PathClientInstall + " | sh"
		// An IDTOKEN wherever this server mints them: it serves the
		// HTCondor tools as well as the API.
		fetch := `token fetch "$server"`
		if h.grantIDTokensAvailable() {
			fetch += " --idtoken"
		}
		p.run = clientRun(fetch)
	}
	p.keep = clientKeep(p.run)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(installScript(p)))
}

// clientServerURL is the URL the client signs in to: the OAuth2 issuer,
// as for the site agent. Empty when this server has none a script can
// carry.
func (h *Handler) clientServerURL() string {
	server := h.siteAgentServerURL()
	if !scriptSafeURL(server) {
		return ""
	}
	return server
}

// clientInstallURL is the URL of the client's install script, or of the
// one that also sets up the SSH gateway: empty when this server would
// refuse to serve it.
func (h *Handler) clientInstallURL(withSSH bool) string {
	server := h.clientServerURL()
	if h.oauth2Provider == nil || server == "" {
		return ""
	}
	if !withSSH {
		return server + PathClientInstall
	}
	if !h.sshToJobEnabled() || h.sshCASigner == nil {
		return ""
	}
	return server + PathClientInstallSSH
}

// clientKeep keeps an htcondor-api that runs the site agent: it is the
// server's own build, which a site agent installed from a server with no
// agent build of its own runs as, and replacing it with the client would
// stop the agent. It has the client's commands too, unless it is too old.
func clientKeep(run string) string {
	return `    if [ -x "$dir/$name" ] && "$dir/$name" site-agent version >/dev/null 2>&1; then
        if "$dir/$name" ssh --help >/dev/null 2>&1; then
            say "keeping $dir/$name, which also runs the site agent"
            rm -f "$tmp" "$tmp.manifest"
            trap - EXIT INT TERM
` + run + `
        fi
        die "$dir/$name runs the site agent, and is too old to replace the client; set HTCONDOR_API_DIR to install the client somewhere else"
    fi`
}

// clientRun runs the installed client with command, reading the terminal
// when there is one.
func clientRun(command string) string {
	return `    if (exec </dev/tty) 2>/dev/null; then
        # shellcheck disable=SC2086 # $args is the manifest's words, split on purpose
        exec "$dir/$name" $args ` + command + ` </dev/tty
    fi
    # shellcheck disable=SC2086
    exec "$dir/$name" $args ` + command
}
