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

package annex

import (
	"slices"
	"testing"
)

func TestGresGPUs(t *testing.T) {
	for _, c := range []struct {
		gres  string
		count int
		types []string
	}{
		{"", 0, nil},
		{"(null)", 0, nil},
		{"gpu:4", 4, nil},
		{"gpu:a100:4", 4, []string{"a100"}},
		{"gpu:4(S:0-1)", 4, nil},
		{"gpu:a100:4(S:0-1)", 4, []string{"a100"}},
		{"gpu:a100:4,shard:8", 4, []string{"a100"}},
		{"shard:8,gpu:a100:4", 4, []string{"a100"}},
		// Commas inside the socket list are not between entries.
		{"gpu:a100:2(S:0,2),gpu:a100:2(S:1,3)", 4, []string{"a100"}},
		{"gpu:a100:2(S:0),gpu:v100:2(S:1)", 4, []string{"a100", "v100"}},
		{"gpu:tesla:4(S:0-3),mps:400", 4, []string{"tesla"}},
		{"gpu:nvidia_h100_80gb_hbm3:8(S:0-1)", 8, []string{"nvidia_h100_80gb_hbm3"}},
		// MIG slices are GPUs to Slurm, and their types start with digits.
		{"gpu:1g.10gb:7", 7, []string{"1g.10gb"}},
		{"gpu:2080ti:8", 8, []string{"2080ti"}},
		// A type with no count is one GPU; so is a bare gpu.
		{"gpu:a100", 1, []string{"a100"}},
		{"gpu", 1, nil},
		{"gres/gpu:a100:2", 2, []string{"a100"}},
		{" gpu:a100:2 , shard:4 ", 2, []string{"a100"}},
		{"GPU:2", 2, nil},
		{"gpu:(null):2", 2, nil},
		{"gpu:0", 0, nil},
		{"gpu:a100:0", 0, nil},
		// Not GPUs.
		{"shard:8", 0, nil},
		{"mps:400", 0, nil},
		{"gpu_mem:40", 0, nil},
		{"bandwidth:lustre:4G", 0, nil},
		{"fpga:2", 0, nil},
		// Counts that cannot be read are left out, not guessed.
		{"gpu:4K", 0, nil},
		{"gpu:a100:x", 0, nil},
		{"gpu:a100:-1", 0, nil},
		{"gpu:a:b:4", 0, nil},
		{"gpu:a100:99999", 0, nil},
		{"gpu:a100:4K,gpu:v100:2", 2, []string{"v100"}},
		// An unclosed parenthesis swallows the rest, as one entry.
		{"gpu:a100:2(S:0,gpu:v100:2", 2, []string{"a100"}},
	} {
		count, types := GresGPUs(c.gres)
		if count != c.count || !slices.Equal(types, c.types) {
			t.Errorf("GresGPUs(%q) = %d %q, want %d %q", c.gres, count, types, c.count, c.types)
		}
	}
}
