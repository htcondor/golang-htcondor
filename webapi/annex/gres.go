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
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxGPUs is the most GPUs a glidein may ask for on one node.
const MaxGPUs = 64

// GresGPUs reads the GPUs of a node from Slurm's GRES as sinfo prints it
// (%G): "gpu:4", "gpu:a100:4", "gpu:a100:4(S:0-1)",
// "gpu:a100:2(S:0),gpu:v100:2(S:1)", "gpu:a100:4,shard:8". It is the sum
// of the node's gpu entries, and their types in the order given without
// repeats. An entry with no count is one GPU, as Slurm counts it; an
// entry whose count cannot be read is left out. Other GRES (shard, mps,
// anything not named gpu) are not GPUs.
func GresGPUs(gres string) (count int, types []string) {
	for _, entry := range splitGres(gres) {
		// A type Slurm does not know ("gpu:(null):2"), then the socket or
		// index list ("(S:0-1)", "(IDX:0,2)").
		entry = strings.TrimSpace(strings.ReplaceAll(entry, "(null)", ""))
		if i := strings.IndexByte(entry, '('); i >= 0 {
			entry = entry[:i]
		}
		entry = strings.TrimPrefix(entry, "gres/")
		fields := strings.Split(entry, ":")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gpu") {
			continue
		}
		// Slurm reads a field that is a number, perhaps with a K, M, G, T
		// or P suffix, as the count; anything else is the type.
		n, kind := 1, ""
		switch len(fields) {
		case 1: // gpu
		case 2: // gpu:4, or gpu:a100 with a count of one
			if gresCountLike(fields[1]) {
				c, ok := gresCount(fields[1])
				if !ok {
					continue
				}
				n = c
			} else {
				kind = fields[1]
			}
		case 3: // gpu:a100:4
			c, ok := gresCount(fields[2])
			if !ok {
				continue
			}
			n, kind = c, fields[1]
		default:
			continue
		}
		kind = strings.TrimSpace(kind)
		if n <= 0 {
			continue
		}
		count += n
		if kind != "" && !slices.Contains(types, kind) {
			types = append(types, kind)
		}
	}
	return count, types
}

// splitGres splits GRES at the commas between entries, not those inside
// an entry's parentheses ("gpu:4(S:0,2)").
func splitGres(gres string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range gres {
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				out = append(out, gres[start:i])
				start = i + 1
			}
		}
	}
	return append(out, gres[start:])
}

var gresCountPattern = regexp.MustCompile(`^[0-9]+[KMGTP]?$`)

// gresCountLike is a field Slurm reads as a count.
func gresCountLike(s string) bool { return gresCountPattern.MatchString(strings.TrimSpace(s)) }

// gresCount reads a GPU count: a whole number no larger than any node
// has. A suffixed count (4K) is far more than that.
func gresCount(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 0 || n > 1<<12 {
		return 0, false
	}
	return n, true
}
