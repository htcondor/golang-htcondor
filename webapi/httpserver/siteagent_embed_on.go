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
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"io/fs"
	"strings"
	"sync"
)

// siteAgentEmbedded holds htcondor-site-agent-<os>-<arch>.gz files,
// gzipped to halve what each platform costs. `make embed-site-agent`
// puts them there before a build with -tags embed_site_agent.
//
//go:embed siteagent_builds
var siteAgentEmbedded embed.FS

var (
	siteAgentEmbeddedOnce   sync.Once
	siteAgentEmbeddedBuilds map[string][]byte
)

// embeddedSiteAgentBuilds decompresses the compiled-in builds once.
func embeddedSiteAgentBuilds() map[string][]byte {
	siteAgentEmbeddedOnce.Do(func() {
		out := map[string][]byte{}
		_ = fs.WalkDir(siteAgentEmbedded, "siteagent_builds", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := strings.TrimSuffix(d.Name(), ".gz")
			platform, ok := strings.CutPrefix(name, siteAgentBuildPrefix)
			if !ok || name == d.Name() || !sitePlatformPattern.MatchString(platform) {
				return nil
			}
			raw, err := siteAgentEmbedded.ReadFile(path)
			if err != nil {
				return nil
			}
			zr, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				return nil
			}
			body, err := io.ReadAll(zr)
			if err != nil {
				return nil
			}
			out[platform] = body
			return nil
		})
		siteAgentEmbeddedBuilds = out
	})
	return siteAgentEmbeddedBuilds
}
