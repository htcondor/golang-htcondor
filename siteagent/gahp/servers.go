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

package gahp

// The API servers a GAHP may submit to: the list the administrator
// allows (SITE_GAHP_SERVERS), each job naming one in SiteServer.

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

var defaultPorts = map[string]string{"http": "80", "https": "443"}

// NormalizeServerURL checks a server URL and returns it normalized: http
// or https with a host and an optional path, no user, query or
// fragment; the scheme and host lowercase, no default port, no trailing
// slash.
func NormalizeServerURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch {
	case scheme != "http" && scheme != "https":
		return "", fmt.Errorf("%q is not an http or https URL", raw)
	case u.Opaque != "" || u.Hostname() == "":
		return "", fmt.Errorf("%q has no host", raw)
	case u.User != nil:
		return "", fmt.Errorf("%q has a user name; the URL must not", raw)
	case u.RawQuery != "" || u.ForceQuery:
		return "", fmt.Errorf("%q has a query; the URL must not", raw)
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", fmt.Errorf("%q has a fragment; the URL must not", raw)
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == defaultPorts[scheme] {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if !siteagent.ValidServerHost(host) {
		return "", fmt.Errorf("%q: the host %q is not a host name or address", raw, host)
	}
	return scheme + "://" + host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

// ServerHost is the host[:port] of a normalized server URL, which job
// ids carry.
func ServerHost(normalized string) string {
	u, err := url.Parse(normalized)
	if err != nil {
		return ""
	}
	return u.Host
}

// ParseServers reads a list of server URLs separated by commas or white
// space, normalized, in order. Two with the same host[:port] are an
// error: job ids tell servers apart by it.
func ParseServers(raw string) ([]string, error) {
	var out []string
	hosts := map[string]string{}
	for _, f := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		u, err := NormalizeServerURL(f)
		if err != nil {
			return nil, err
		}
		h := ServerHost(u)
		if prev, dup := hosts[h]; dup {
			return nil, fmt.Errorf("%s and %s have the same host %s; each server needs its own", prev, u, h)
		}
		hosts[h] = u
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, errors.New("no server URLs")
	}
	return out, nil
}

// server is one API server the backend submits to.
type server struct {
	url  string // normalized
	host string // host[:port], as in job ids
	c    *siteagent.UserClient

	// The server's transfers/wanted loop; under Backend.mu.
	wantedRuns  bool
	wantedNudge chan struct{}
}
