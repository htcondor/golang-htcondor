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
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// ParseServers reads a list of server URLs separated by commas or white
// space, normalized, in order. Two with the same host[:port] are an
// error: job ids tell servers apart by it.
func ParseServers(raw string) ([]string, error) {
	var out []string
	hosts := map[string]string{}
	for _, f := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		u, err := siteagent.NormalizeServerURL(f)
		if err != nil {
			return nil, err
		}
		h := siteagent.ServerHost(u)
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

	// The server's transfers/wanted loop; under Backend.mu. wantedLoops
	// counts the loops running, which is at most one.
	wantedRuns  bool
	wantedLoops int
	wantedNudge chan struct{}
}
