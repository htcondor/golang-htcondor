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

// Programs this server hands out, one build per platform, to an install
// script run as `curl ... | sh`: the site agent (siteagent_dist.go) and
// the command-line client (client_dist.go).
//
// A build for a platform is found the way golang-ccb finds the builds it
// stages, best first:
//
//  1. a directory holding <prefix><os>-<arch> files as the release ships
//     them -- what a package install gives for free, and what an operator
//     controls;
//  2. builds compiled into this server with a build tag, for a server
//     shipped as a single file;
//  3. this server's own binary, for its own platform. It is several times
//     the size of a dedicated build, which is why it comes last: it makes
//     the feature always work, not something to rely on.

var sitePlatformPattern = regexp.MustCompile(`^[a-z0-9]+-[a-z0-9]+$`)

// distribution is one program handed out per platform.
type distribution struct {
	// what names it in messages: "agent", "client".
	what string
	// prefix is a build's file name before <os>-<arch>.
	prefix   string
	dir      string
	embedded map[string][]byte
	// command runs a dedicated build; self runs this server's binary as
	// the program, or is nil when it cannot.
	command []string
	self    []string
}

// distBuild is one platform's build and where its bytes are.
type distBuild struct {
	siteagent.Build
	path string // a file on disk, or "" for an embedded build
	body []byte // an embedded build, decompressed
}

// distDigestCache remembers each file's digest by path, size and
// modification time, so a build is hashed once rather than per request.
type distDigestCache struct {
	mu      sync.Mutex
	digests map[string]distDigest
}

type distDigest struct {
	size    int64
	modTime time.Time
	sum     string
}

func (c *distDigestCache) digest(path string, info os.FileInfo) (string, error) {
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
		c.digests = map[string]distDigest{}
	}
	c.digests[path] = distDigest{size: info.Size(), modTime: info.ModTime(), sum: sum}
	c.mu.Unlock()
	return sum, nil
}

// distBuilds lists every platform there is a build of d for, best
// source first per platform.
func (h *Handler) distBuilds(d distribution) []distBuild {
	found := map[string]distBuild{}
	add := func(b distBuild) {
		if _, ok := found[b.Platform]; !ok {
			found[b.Platform] = b
		}
	}
	if d.dir != "" {
		entries, err := os.ReadDir(d.dir)
		if err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Cannot read a build directory",
				"what", d.what, "dir", d.dir, "error", err)
		}
		for _, e := range entries {
			platform, ok := strings.CutPrefix(e.Name(), d.prefix)
			if !ok || e.IsDir() || !sitePlatformPattern.MatchString(platform) {
				continue
			}
			path := filepath.Join(d.dir, e.Name())
			info, err := os.Stat(path)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			sum, err := h.distDigests.digest(path, info)
			if err != nil {
				h.logger.Warn(logging.DestinationHTTP, "Cannot read a build", "what", d.what, "path", path, "error", err)
				continue
			}
			add(distBuild{
				Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
					Size: info.Size(), SHA256: sum, Command: d.command},
				path: path,
			})
		}
	}
	for platform, body := range d.embedded {
		sum := sha256.Sum256(body)
		add(distBuild{
			Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
				Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Command: d.command},
			body: body,
		})
	}
	if d.self != nil {
		platform := runtime.GOOS + "-" + runtime.GOARCH
		if _, ok := found[platform]; !ok {
			if path, err := os.Executable(); err == nil {
				if info, err := os.Stat(path); err == nil {
					if sum, err := h.distDigests.digest(path, info); err == nil {
						add(distBuild{
							Build: siteagent.Build{Platform: platform, Version: version.Get().Version,
								Size: info.Size(), SHA256: sum, Command: d.self},
							path: path,
						})
					}
				}
			}
		}
	}
	out := make([]distBuild, 0, len(found))
	for _, b := range found {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Platform < out[j].Platform })
	return out
}

// allowDistRequest spends one anonymous request from the caller's
// address. Install scripts, manifests and builds share one budget.
func (h *Handler) allowDistRequest(w http.ResponseWriter, r *http.Request) bool {
	h.siteAgentLimiter()
	if h.siteAgentDistLimiter.Allow(actorResolveSource(r, h.trustedProxies)) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	h.writeError(w, http.StatusTooManyRequests, "Too many requests from this address; try again in a minute")
	return false
}

// serveDistManifest answers a manifest request: the builds, as JSON, or
// with ?format=text one per line for an install script, which has no
// JSON parser to rely on:
//
//	<platform> <sha256> <size> <command> [<argument>...]
func (h *Handler) serveDistManifest(w http.ResponseWriter, r *http.Request, d distribution) {
	builds := h.distBuilds(d)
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

// serveDistDownload answers a download request,
// ?platform=<os>-<arch>.
func (h *Handler) serveDistDownload(w http.ResponseWriter, r *http.Request, d distribution) {
	platform := r.URL.Query().Get("platform")
	if !sitePlatformPattern.MatchString(platform) {
		h.writeError(w, http.StatusBadRequest, "platform must be <os>-<arch>, as in linux-amd64")
		return
	}
	builds := h.distBuilds(d)
	var build *distBuild
	var have []string
	for i := range builds {
		have = append(have, builds[i].Platform)
		if builds[i].Platform == platform {
			build = &builds[i]
		}
	}
	if build == nil {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf(
			"This server has no %s build for %s; it has: %s", d.what, platform, strings.Join(have, ", ")))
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
		h.logger.Error(logging.DestinationHTTP, "Cannot open a build", "what", d.what, "path", build.path, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the build")
		return
	}
	defer func() { _ = f.Close() }()
	http.ServeContent(w, r, build.Command[0], time.Time{}, f)
}

// installScriptParams fill installScriptTemplate.
type installScriptParams struct {
	// server is this server's URL; it may not contain a single quote,
	// a backslash or a newline.
	server string
	// what is one line saying what the script installs.
	what string
	// manifest and download are this program's paths.
	manifest, download string
	// names are the command names a manifest may give, as a sh case
	// pattern: "htcondor-site-agent|htcondor-api".
	names string
	// dirEnv names the variable that overrides ~/.local/bin.
	dirEnv string
	// usage is the comment lines saying how to run it.
	usage string
	// run is the shell that runs the installed program, as "$dir/$name"
	// $args, after installing it.
	run string
	// keep is shell run before the download, once $dir, $name and $args
	// are known, which may run an installed program rather than replace
	// it. Optional.
	keep string
}

// installScript is POSIX sh, for any login node or laptop: no bash, no
// JSON parser, curl or wget. Everything is inside main, called on the
// last line, so a download cut short runs nothing.
func installScript(p installScriptParams) string {
	// Two passes: the parameters may name @SERVER@ themselves.
	script := strings.NewReplacer(
		"@WHAT@", p.what,
		"@MANIFEST@", p.manifest,
		"@DOWNLOAD@", p.download,
		"@NAMES@", p.names,
		"@DIRENV@", p.dirEnv,
		"@USAGE@", p.usage,
		"@RUN@", p.run,
		"@KEEP@", p.keep,
	).Replace(installScriptTemplate)
	return strings.ReplaceAll(script, "@SERVER@", p.server)
}

const installScriptTemplate = `#!/bin/sh
# @WHAT@
@USAGE@
# Installs into $@DIRENV@, or ~/.local/bin.
set -eu

server='@SERVER@'

say() { printf '%s\n' "$*" >&2; }
die() { say "$*"; exit 1; }

main() {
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

    dir=${@DIRENV@:-$HOME/.local/bin}
    mkdir -p "$dir"
    tmp=$(mktemp "$dir/.htcondor-install.XXXXXX")
    trap 'rm -f "$tmp" "$tmp.manifest"' EXIT INT TERM

    fetch "$server@MANIFEST@?format=text" "$tmp.manifest" || die "could not read $server@MANIFEST@"
    line=$(awk -v p="$platform" '$1 == p { print; exit }' "$tmp.manifest")
    if [ -z "$line" ]; then
        die "$server has no build for $platform (it has: $(awk '{printf "%s ", $1}' "$tmp.manifest"))"
    fi
    want=$(printf '%s\n' "$line" | awk '{print $2}')
    name=$(printf '%s\n' "$line" | awk '{print $4}')
    args=$(printf '%s\n' "$line" | awk '{for (i = 5; i <= NF; i++) printf "%s ", $i}')
    case "$name" in
        @NAMES@) ;;
        *) die "the manifest names an unexpected program ($name)" ;;
    esac
@KEEP@
    say "downloading the $platform build of $name"
    fetch "$server@DOWNLOAD@?platform=$platform" "$tmp" || die "could not download the $platform build"
    got=$(digest "$tmp")
    [ "$got" = "$want" ] || die "the download does not match the manifest (sha256 $got, expected $want)"
    chmod 0755 "$tmp"
    mv -f "$tmp" "$dir/$name"
    say "installed $dir/$name"
    case ":$PATH:" in
        *":$dir:"*) ;;
        *) say "$dir is not on your PATH; add it to run $name by name" ;;
    esac
    # exec replaces this shell, so its EXIT trap would never run.
    rm -f "$tmp.manifest"
    trap - EXIT INT TERM

@RUN@
}

main "$@"
`
