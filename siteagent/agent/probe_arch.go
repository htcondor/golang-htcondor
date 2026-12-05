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

package agent

import (
	"context"
	"slices"
	"strings"
)

// SlurmPartitionArch is the CPU architectures of a partition's compute
// nodes, as slurmd reports them (uname -m: x86_64, aarch64).
type SlurmPartitionArch struct {
	Name  string   `json:"name"`
	Archs []string `json:"archs"`
}

// maxArchSamples bounds the nodes one probe asks scontrol about: about
// a kilobyte of output each, well inside siteagent.MaxProbeRawBytes.
const maxArchSamples = 32

// probeSlurmArch reports each partition's compute-node architectures.
// sinfo cannot print a node's architecture, so it lists each
// partition's nodes, and scontrol reports the Arch of the first node of
// each range in those lists: a range is one kind of node far more often
// than not.
func probeSlurmArch(ctx context.Context, r *probeRun) (any, string, error) {
	if _, ok := r.has("sinfo"); !ok {
		return map[string]any{"present": false}, "", nil
	}
	if _, ok := r.has("scontrol"); !ok {
		return map[string]any{"present": true}, "", nil
	}
	list, _, err := r.run(ctx, "sinfo", "-a", "-h", "-o", "%P|%N")
	if err != nil {
		return map[string]any{"present": true}, list, err
	}
	samples := map[string][]string{} // partition -> its sampled nodes
	var order, nodes []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(list), "\n") {
		part, hosts, ok := strings.Cut(strings.TrimSpace(line), "|")
		part = strings.TrimSuffix(part, "*")
		if !ok || part == "" {
			continue
		}
		if _, known := samples[part]; !known {
			order = append(order, part)
			samples[part] = nil
		}
		for _, n := range hostlistFirsts(hosts) {
			samples[part] = append(samples[part], n)
			if !seen[n] && len(nodes) < maxArchSamples {
				seen[n] = true
				nodes = append(nodes, n)
			}
		}
	}
	if len(nodes) == 0 {
		return map[string]any{"present": true, "partitions": []SlurmPartitionArch{}}, list, nil
	}
	show, _, err := r.run(ctx, "scontrol", "show", "node", "-o", strings.Join(nodes, ","))
	raw := list + show
	if err != nil {
		return map[string]any{"present": true}, raw, err
	}
	archOf := parseScontrolArch(show)
	out := make([]SlurmPartitionArch, 0, len(order))
	for _, part := range order {
		pa := SlurmPartitionArch{Name: part, Archs: []string{}}
		for _, n := range samples[part] {
			if a := archOf[n]; a != "" && !slices.Contains(pa.Archs, a) {
				pa.Archs = append(pa.Archs, a)
			}
		}
		slices.Sort(pa.Archs)
		out = append(out, pa)
	}
	return map[string]any{"present": true, "partitions": out}, raw, nil
}

// parseScontrolArch reads NodeName and Arch from scontrol show node -o:
// one node per line, as space-separated Key=Value pairs.
func parseScontrolArch(out string) map[string]string {
	archs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		var name, arch string
		for _, f := range strings.Fields(line) {
			k, v, _ := strings.Cut(f, "=")
			switch k {
			case "NodeName":
				name = v
			case "Arch":
				arch = v
			}
		}
		if name != "" && arch != "" && arch != "(null)" {
			archs[name] = arch
		}
	}
	return archs
}

// hostlistFirsts is the first host of each range of a Slurm hostlist:
// "c[001-100,200],gpu[1-4],login1" is c001, gpu1 and login1, and
// "r[1-2]-n[01-04]" is r1-n01.
func hostlistFirsts(list string) []string {
	var out []string
	depth, start := 0, 0
	emit := func(elem string) {
		if h := firstHost(strings.TrimSpace(elem)); h != "" {
			out = append(out, h)
		}
	}
	for i, c := range list {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		case ',':
			if depth == 0 {
				emit(list[start:i])
				start = i + 1
			}
		}
	}
	emit(list[start:])
	return out
}

// firstHost replaces each bracketed range of one hostlist element with
// its first value.
func firstHost(elem string) string {
	if elem == "" || elem == "(null)" {
		return ""
	}
	var b strings.Builder
	for {
		open := strings.IndexByte(elem, '[')
		if open < 0 {
			b.WriteString(elem)
			return b.String()
		}
		closeAt := strings.IndexByte(elem[open:], ']')
		if closeAt < 0 {
			return "" // not a hostlist
		}
		b.WriteString(elem[:open])
		inner := elem[open+1 : open+closeAt]
		first, _, _ := strings.Cut(inner, ",")
		first, _, _ = strings.Cut(first, "-")
		b.WriteString(first)
		elem = elem[open+closeAt+1:]
	}
}
