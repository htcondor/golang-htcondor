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
//go:build embed_client

package httpserver

import (
	"net/http"
	"strings"
	"testing"
)

// Built with the builds `make embed-client` stages, the server lists and
// serves them with no directory configured: every platform a person's
// own machine may be.
func TestClientEmbeddedBuilds(t *testing.T) {
	builds := embeddedClientBuilds()
	platforms := []string{"darwin-amd64", "darwin-arm64", "linux-amd64", "linux-arm64"}
	for _, p := range platforms {
		if len(builds[p]) < 1<<20 {
			t.Errorf("no embedded build for %s (%d bytes); run make embed-client", p, len(builds[p]))
		}
	}
	f := newSiteAgentFixture(t, nil)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, f.ts.URL+PathClientManifest+"?format=text", nil)
	status, body := f.do(t, req)
	if status != http.StatusOK {
		t.Fatalf("manifest: %d %s", status, body)
	}
	for _, p := range platforms {
		if !strings.Contains(string(body), p+" ") {
			t.Errorf("manifest lacks %s: %s", p, body)
		}
	}
}
