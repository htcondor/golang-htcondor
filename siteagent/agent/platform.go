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

package agent

import (
	"context"
	"net"
	"regexp"
	"runtime"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Version is the agent's version, set at build time with
// -ldflags "-X github.com/htcondor/golang-htcondor/siteagent/agent.Version=...".
var Version = "dev"

// ReportedVersion is Version in the shape the server accepts: letters,
// digits and ._+- only, at most 64 characters.
func ReportedVersion() string { return sanitizeVersion(Version) }

var versionBad = regexp.MustCompile(`[^A-Za-z0-9._+-]`)

func sanitizeVersion(v string) string {
	v = versionBad.ReplaceAllString(strings.TrimSpace(v), "-")
	v = strings.Trim(v, "-")
	if len(v) > 64 {
		v = v[:64]
	}
	if v == "" {
		return "dev"
	}
	return v
}

// Platform reports where the agent runs.
func (p *Prober) Platform(ctx context.Context) siteagent.Platform {
	return (&probeRun{Prober: p}).platform(ctx)
}

func (r *probeRun) platform(ctx context.Context) siteagent.Platform {
	pl := siteagent.Platform{
		Host:         r.fqdn(ctx),
		User:         sanitizeUser(r.UserName()),
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		AgentVersion: sanitizeVersion(r.Version),
		BatchSystem:  r.detect(ctx).Detected,
	}
	if b, err := r.ReadFile("/etc/os-release"); err == nil {
		osr := parseOSRelease(string(b))
		pl.Distro = sanitizeText(strings.TrimSpace(strings.ToLower(osr["ID"])+" "+osr["VERSION_ID"]), 128)
	}
	if out, _, err := r.run(ctx, "uname", "-r"); err == nil {
		pl.Kernel = sanitizeText(strings.TrimSpace(out), 128)
	}
	return pl
}

// fqdn is the host's fully qualified name: `hostname -f` when it gives
// one, else the kernel's host name.
func (p *Prober) fqdn(ctx context.Context) string {
	if out, _, err := p.run(ctx, "hostname", "-f"); err == nil {
		if h := cleanHost(out); strings.Contains(h, ".") {
			return h
		}
	}
	h, _ := p.Hostname()
	if h = cleanHost(h); h != "" {
		return h
	}
	return "localhost"
}

var hostBad = regexp.MustCompile(`[^A-Za-z0-9.-]`)

// cleanHost makes s a host name the server accepts, or empty.
func cleanHost(s string) string {
	s = strings.TrimSuffix(strings.TrimSpace(firstLine(strings.TrimSpace(s))), ".")
	s = hostBad.ReplaceAllString(s, "-")
	s = strings.Trim(s, ".-")
	if len(s) > 253 {
		return ""
	}
	return s
}

var userBad = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitizeUser(u string) string {
	u = userBad.ReplaceAllString(u, "_")
	u = strings.TrimLeft(u, "-")
	if len(u) > 64 {
		u = u[:64]
	}
	if u == "" {
		return "unknown"
	}
	return u
}

// sanitizeText keeps printable ASCII, at most n bytes.
func sanitizeText(s string, n int) string {
	b := []byte(s)
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c < ' ' || c > '~' {
			c = '?'
		}
		out = append(out, c)
		if len(out) == n {
			break
		}
	}
	return string(out)
}

// SuggestClusterName proposes a cluster name from the login node's
// FQDN: its second label, when it has at least three
// (login03.anvil.rcac.purdue.edu gives anvil). Empty when there is no
// good guess.
func SuggestClusterName(host string) string {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if net.ParseIP(host) != nil {
		return ""
	}
	labels := strings.Split(host, ".")
	if len(labels) < 3 {
		return ""
	}
	name := strings.ToLower(labels[1])
	if !siteagent.ValidClusterName(name) {
		return ""
	}
	return name
}
