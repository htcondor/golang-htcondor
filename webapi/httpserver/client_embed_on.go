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
	"bytes"
	"compress/gzip"
	"embed"
	"io"
	"io/fs"
	"strings"
	"sync"
)

// clientEmbedded holds htcondor-api-client-<os>-<arch>.gz files,
// gzipped to halve what each platform costs. `make embed-client`
// puts them there before a build with -tags embed_client.
//
//go:embed client_builds
var clientEmbedded embed.FS

var (
	clientEmbeddedOnce   sync.Once
	clientEmbeddedBuilds map[string][]byte
)

// embeddedClientBuilds decompresses the compiled-in builds once.
func embeddedClientBuilds() map[string][]byte {
	clientEmbeddedOnce.Do(func() {
		out := map[string][]byte{}
		_ = fs.WalkDir(clientEmbedded, "client_builds", func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			name := strings.TrimSuffix(d.Name(), ".gz")
			platform, ok := strings.CutPrefix(name, clientBuildPrefix)
			if !ok || name == d.Name() || !sitePlatformPattern.MatchString(platform) {
				return nil
			}
			raw, err := clientEmbedded.ReadFile(path)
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
		clientEmbeddedBuilds = out
	})
	return clientEmbeddedBuilds
}
