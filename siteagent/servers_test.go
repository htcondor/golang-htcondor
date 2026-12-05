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

package siteagent

import "testing"

func TestNormalizeServerURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://ap.example.org":            "https://ap.example.org",
		"HTTPS://AP.Example.ORG/":           "https://ap.example.org",
		"https://ap.example.org:443/api//":  "https://ap.example.org/api",
		"http://ap.example.org:80":          "http://ap.example.org",
		"http://ap.example.org:8080/":       "http://ap.example.org:8080",
		"https://ap.example.org:80":         "https://ap.example.org:80",
		"  https://ap.example.org/htc  ":    "https://ap.example.org/htc",
		"http://[::1]:8080":                 "http://[::1]:8080",
		"https://[2001:DB8::1]/":            "https://[2001:db8::1]",
		"https://ap.example.org/a%20b/":     "https://ap.example.org/a%20b",
		"https://ap.example.org:8443/x/y/z": "https://ap.example.org:8443/x/y/z",
	} {
		got, err := NormalizeServerURL(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeServerURL(%q) = %q %v, want %q", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://ap.example.org", "ap.example.org", "https://", "https:///path",
		"https://user@ap.example.org", "https://user:pw@ap.example.org", "https://ap.example.org/?x=1",
		"https://ap.example.org/?", "https://ap.example.org/#top", "https://ap.example.org#", "mailto:x@example.org",
		"https://ap example.org", "http://..", "http://.", "http://...:8080", "https://-.-", "http://[]"} {
		if got, err := NormalizeServerURL(bad); err == nil {
			t.Errorf("NormalizeServerURL(%q) accepted: %q", bad, got)
		}
	}
	if h := ServerHost("https://ap.example.org:8443/api"); h != "ap.example.org:8443" {
		t.Errorf("ServerHost = %q", h)
	}
}
