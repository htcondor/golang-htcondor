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
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/version"
)

// Agent builds: where they come from, and how they are handed out.
//
// A build for a platform is found the way golang-ccb finds the builds it
// stages, best first:
//
//  1. HTTP_API_SITE_AGENT_DIR, holding htcondor-site-agent-<os>-<arch>
//     files as the release ships them -- what a package install gives
//     for free, and what an operator controls;
//  2. builds compiled into this server with the embed_site_agent build tag,
//     for a server shipped as a single file;
//  3. this server's own binary, for its own platform, run as
//     `htcondor-api site-agent`. It is several times the size of the
//     dedicated build, which is why it comes last: it makes the feature
//     always work, not something to rely on.

const (
	siteAgentBuildPrefix = "htcondor-site-agent-"

	// Anonymous callers: the install script, the manifest and the
	// builds. Per address, generous for a person and their colleagues,
	// small for a crawler.
	siteAgentDistPerMinute = 30
	siteAgentDistBurst     = 30
)

var sitePlatformPattern = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)

// siteAgentBuild is one platform's build and where its bytes are.
type siteAgentBuild struct {
	siteagent.Build
	path string // a file on disk, or "" for an embedded build
	body []byte // an embedded build, decompressed
}

// siteAgentBuildCache remembers each file's digest by path, size and
// modification time, so a build is hashed once rather than per request.
type siteAgentBuildCache struct {
	mu      sync.Mutex
	digests map[string]siteAgentDigest
}

type siteAgentDigest struct {
	size    int64
	modTime time.Time
	sum     string
}

func (c *siteAgentBuildCache) digest(path string, info os.FileInfo) (string, error) {
	c.mu.Lock()
	if d, ok := c.digests[path]; ok && d.size == info.Size() && d.modTime.Equal(info.ModTime()) {
		c.mu.Unlock()
		return d.sum, nil
	}
	c.mu.Unlock()
	f, err := os.Open(path) //nolint:gosec // a build in the operator's directory, or this binary
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(hash.Sum(nil))
	c.mu.Lock()
	if c.digests == nil {
		c.digests = map[string]siteAgentDigest{}
	}
	c.digests[path] = siteAgentDigest{size: info.Size(), modTime: info.ModTime(), sum: sum}
	c.mu.Unlock()
	return sum, nil
}

// siteAgentBuilds lists every platform there is a build for, best source
// first per platform.
func (h *Handler) siteAgentBuilds() []siteAgentBuild {
	found := map[string]siteAgentBuild{}
	add := func(b siteAgentBuild) {
		if _, ok := found[b.Platform]; !ok {
			found[b.Platform] = b
		}
	}
	if dir := h.siteAgent.Dir; dir != "" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Cannot read the site agent build directory",
				"dir", dir, "error", err)
		}
		for _, e := range entries {
			platform, ok := strings.CutPrefix(e.Name(), siteAgentBuildPrefix)
			if !ok || e.IsDir() || !sitePlatformPattern.MatchString(platform) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			sum, err := h.siteAgentDigests.digest(path, info)
			if err != nil {
				h.logger.Warn(logging.DestinationHTTP, "Cannot read a site agent build", "path", path, "error", err)
				continue
			}
			add(siteAgentBuild{
				Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
					Size: info.Size(), SHA256: sum, Command: []string{"htcondor-site-agent"}},
				path: path,
			})
		}
	}
	for platform, body := range embeddedSiteAgentBuilds() {
		sum := sha256.Sum256(body)
		add(siteAgentBuild{
			Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
				Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Command: []string{"htcondor-site-agent"}},
			body: body,
		})
	}
	if h.siteAgent.SelfBuild {
		platform := runtime.GOOS + "-" + runtime.GOARCH
		if _, ok := found[platform]; !ok {
			if path, err := os.Executable(); err == nil {
				if info, err := os.Stat(path); err == nil {
					if sum, err := h.siteAgentDigests.digest(path, info); err == nil {
						add(siteAgentBuild{
							Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
								Size: info.Size(), SHA256: sum, Command: []string{"htcondor-api", "site-agent"}},
							path: path,
						})
					}
				}
			}
		}
	}
	out := make([]siteAgentBuild, 0, len(found))
	for _, b := range found {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Platform < out[j].Platform })
	return out
}

// allowSiteAgentDist spends one anonymous request from the caller's
// address.
func (h *Handler) allowSiteAgentDist(w http.ResponseWriter, r *http.Request) bool {
	h.siteAgentLimiter()
	if h.siteAgentDistLimiter.Allow(actorResolveSource(r, h.trustedProxies)) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	h.writeError(w, http.StatusTooManyRequests, "Too many requests from this address; try again in a minute")
	return false
}

// siteAgentServerURL is the URL agents reach this server at: the OAuth2
// issuer, since the agent's sign-in uses it anyway.
func (h *Handler) siteAgentServerURL() string {
	if h.oauth2Provider == nil {
		return ""
	}
	return strings.TrimRight(h.oauth2Provider.config.AccessTokenIssuer, "/")
}

// handleSiteAgentManifest serves GET /agent/manifest: the builds, as
// JSON, or with ?format=text one per line for the install script, which
// has no JSON parser to rely on:
//
//	<platform> <sha256> <size> <command> [<argument>...]
func (h *Handler) handleSiteAgentManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowSiteAgentDist(w, r) {
		return
	}
	builds := h.siteAgentBuilds()
	if r.URL.Query().Get("format") == "text" {
		var b strings.Builder
		for _, build := range builds {
			fmt.Fprintf(&b, "%s %s %d %s\n", build.Platform, build.SHA256, build.Size, strings.Join(build.Command, " "))
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = io.WriteString(w, b.String())
		return
	}
	m := siteagent.Manifest{Builds: make([]siteagent.Build, 0, len(builds))}
	for _, b := range builds {
		m.Builds = append(m.Builds, b.Build)
	}
	w.Header().Set("Cache-Control", "no-cache")
	h.writeJSON(w, http.StatusOK, m)
}

// handleSiteAgentDownload serves GET /agent/download?platform=<os>-<arch>.
func (h *Handler) handleSiteAgentDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowSiteAgentDist(w, r) {
		return
	}
	platform := r.URL.Query().Get("platform")
	if !sitePlatformPattern.MatchString(platform) {
		h.writeError(w, http.StatusBadRequest, "platform must be <os>-<arch>, as in linux-amd64")
		return
	}
	builds := h.siteAgentBuilds()
	var build *siteAgentBuild
	var have []string
	for i := range builds {
		have = append(have, builds[i].Platform)
		if builds[i].Platform == platform {
			build = &builds[i]
		}
	}
	if build == nil {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf(
			"This server has no agent build for %s; it has: %s", platform, strings.Join(have, ", ")))
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, build.Command[0]))
	w.Header().Set("ETag", `"`+build.SHA256+`"`)
	w.Header().Set("X-Content-SHA256", build.SHA256)
	if build.path == "" {
		http.ServeContent(w, r, build.Command[0], time.Time{}, bytes.NewReader(build.body))
		return
	}
	f, err := os.Open(build.path)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Cannot open a site agent build", "path", build.path, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the build")
		return
	}
	defer func() { _ = f.Close() }()
	http.ServeContent(w, r, build.Command[0], time.Time{}, f)
}

// handleSiteAgentInstallScript serves GET /agent/install.sh.
func (h *Handler) handleSiteAgentInstallScript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !h.requireSiteAgents(w) || !h.allowSiteAgentDist(w, r) {
		return
	}
	server := h.siteAgentServerURL()
	if server == "" || strings.ContainsAny(server, "'\\\n") {
		h.writeError(w, http.StatusServiceUnavailable, "This server does not know the URL agents reach it at")
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, strings.ReplaceAll(siteAgentInstallScript, "@SERVER@", server))
}

// siteAgentInstallScript is POSIX sh, for any login node: no bash, no
// JSON parser, curl or wget. @SERVER@ is replaced with this server's
// URL, which may not contain a single quote (checked above).
const siteAgentInstallScript = `#!/bin/sh
# Installs the HTCondor site agent from @SERVER@ and enrolls it there.
# An agent already running on this host keeps running, and serves
# @SERVER@ as well as the servers it served.
# Usage: curl -fsSL @SERVER@/agent/install.sh | sh
#    or: curl -fsSL @SERVER@/agent/install.sh | sh -s -- [enroll options]
#        (--batch-system local runs jobs on this host directly)
# Installs into $HTCONDOR_SITE_AGENT_DIR, or ~/.local/bin.
set -eu

server='@SERVER@'

say() { printf 'htcondor-site-agent: %s\n' "$*" >&2; }
die() { say "$*"; exit 1; }

os=$(uname -s)
arch=$(uname -m)
case "$os" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) die "no build for this operating system ($os)" ;;
esac
case "$arch" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) die "no build for this processor ($arch)" ;;
esac
platform="$os-$arch"

if command -v curl >/dev/null 2>&1; then
    fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
elif command -v wget >/dev/null 2>&1; then
    fetch() { wget -q -O "$2" "$1"; }
else
    die "needs curl or wget"
fi
if command -v sha256sum >/dev/null 2>&1; then
    digest() { sha256sum "$1" | awk '{print $1}'; }
elif command -v shasum >/dev/null 2>&1; then
    digest() { shasum -a 256 "$1" | awk '{print $1}'; }
else
    die "needs sha256sum or shasum to check the download"
fi

dir=${HTCONDOR_SITE_AGENT_DIR:-$HOME/.local/bin}
mkdir -p "$dir"
tmp=$(mktemp "$dir/.htcondor-site-agent.XXXXXX")
trap 'rm -f "$tmp" "$tmp.manifest"' EXIT INT TERM

fetch "$server/agent/manifest?format=text" "$tmp.manifest" || die "could not read $server/agent/manifest"
line=$(awk -v p="$platform" '$1 == p { print; exit }' "$tmp.manifest")
if [ -z "$line" ]; then
    die "$server has no agent build for $platform (it has: $(awk '{printf "%s ", $1}' "$tmp.manifest"))"
fi
want=$(printf '%s\n' "$line" | awk '{print $2}')
name=$(printf '%s\n' "$line" | awk '{print $4}')
args=$(printf '%s\n' "$line" | awk '{for (i = 5; i <= NF; i++) printf "%s ", $i}')
case "$name" in
    htcondor-site-agent|htcondor-api) ;;
    *) die "the manifest names an unexpected program ($name)" ;;
esac

say "downloading the $platform build"
fetch "$server/agent/download?platform=$platform" "$tmp" || die "could not download the $platform build"
got=$(digest "$tmp")
[ "$got" = "$want" ] || die "the download does not match the manifest (sha256 $got, expected $want)"
chmod 0755 "$tmp"
mv -f "$tmp" "$dir/$name"
say "installed $dir/$name"
# exec replaces this shell, so its EXIT trap would never run.
rm -f "$tmp.manifest"
trap - EXIT INT TERM

# shellcheck disable=SC2086 # $args is the manifest's words, split on purpose
exec "$dir/$name" $args enroll --server "$server" "$@"
`
