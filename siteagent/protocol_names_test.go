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

// A cluster cannot take a name the paths under PathClusters already use.
func TestValidClusterName(t *testing.T) {
	for name, want := range map[string]bool{
		"anvil": true, "vista-2": true, "a": true,
		"": false, "-anvil": false, "anvil-": false, "Anvil": false, "an_vil": false,
		"jobs": false, "transfers": false, "enrollments": false,
		"thirty-three-characters-long-xxxx": false, "thirty-two-characters-long-xxxxx": true,
	} {
		if got := ValidClusterName(name); got != want {
			t.Errorf("ValidClusterName(%q) = %v, want %v", name, got, want)
		}
	}
}
