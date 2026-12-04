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

//go:build embed_site_agent

package httpserver

import (
	"net/http"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Built with the builds `make embed-site-agent` stages, the server
// lists and serves them with no directory configured.
func TestSiteAgentEmbeddedBuilds(t *testing.T) {
	builds := embeddedSiteAgentBuilds()
	for _, p := range []string{"linux-amd64", "linux-arm64"} {
		if len(builds[p]) < 1<<20 {
			t.Errorf("no embedded build for %s (%d bytes); run make embed-site-agent", p, len(builds[p]))
		}
	}
	f := newSiteAgentFixture(t, nil)
	status, body := f.asUser(t, "alice", http.MethodGet, siteagent.PathManifest+"?format=text", nil)
	if status != http.StatusOK || !strings.Contains(string(body), "linux-amd64 ") || !strings.Contains(string(body), "linux-arm64 ") {
		t.Fatalf("manifest: %d %s", status, body)
	}
}
