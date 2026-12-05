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
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestHostlistFirsts(t *testing.T) {
	for list, want := range map[string][]string{
		"c[001-100,200],gpu[1-4],login1": {"c001", "gpu1", "login1"},
		"r[1-2]-n[01-04]":                {"r1-n01"},
		"c[005,001-003]":                 {"c005"},
		"node7":                          {"node7"},
		"(null)":                         nil,
		"":                               nil,
		"bad[1-2":                        nil,
		"a[1-2],b[3,5-6],c":              {"a1", "b3", "c"},
	} {
		if got := hostlistFirsts(list); !slices.Equal(got, want) {
			t.Errorf("hostlistFirsts(%q) = %q, want %q", list, got, want)
		}
	}
}

// archHost is a login node over x86 partitions and an Arm one, with a
// partition of both, and the login node itself x86.
func archHost() *fakeRunner {
	r := newFakeRunner("sinfo", "scontrol")
	r.set("sinfo -a -h -o %P|%N", strings.Join([]string{
		"shared*|c[001-750]",
		"gh|g[001-552]",
		"mixed|c[001-010],g[001-004]",
		"empty|(null)",
	}, "\n")+"\n")
	r.set("scontrol show node -o c001,g001", strings.Join([]string{
		"NodeName=c001 Arch=x86_64 CoresPerSocket=64 CPUAlloc=0 Partitions=shared,mixed",
		"NodeName=g001 Arch=aarch64 CoresPerSocket=72 CPUAlloc=0 Partitions=gh,mixed",
	}, "\n")+"\n")
	return r
}

func TestSlurmArchProbe(t *testing.T) {
	rep := testProber(archHost(), nil).Run(context.Background(), []string{"batch.slurm.arch"})
	res := rep.Probes["batch.slurm.arch"]
	if !res.OK {
		t.Fatalf("batch.slurm.arch = %+v", res)
	}
	got := map[string][]string{}
	for _, p := range decode[struct {
		Partitions []SlurmPartitionArch `json:"partitions"`
	}](t, res).Partitions {
		got[p.Name] = p.Archs
	}
	for part, want := range map[string][]string{
		"shared": {"x86_64"}, "gh": {"aarch64"}, "mixed": {"aarch64", "x86_64"}, "empty": {},
	} {
		if !slices.Equal(got[part], want) {
			t.Errorf("%s: archs %q, want %q", part, got[part], want)
		}
	}
}

// A cluster of many kinds of node asks scontrol about a bounded number.
func TestSlurmArchProbeSamplesABoundedNumberOfNodes(t *testing.T) {
	r := newFakeRunner("sinfo", "scontrol")
	var ranges, want, show []string
	for i := range maxArchSamples + 10 {
		ranges = append(ranges, fmt.Sprintf("k%d[1-9]", i))
		if i < maxArchSamples {
			want = append(want, fmt.Sprintf("k%d1", i))
			show = append(show, fmt.Sprintf("NodeName=k%d1 Arch=x86_64", i))
		}
	}
	r.set("sinfo -a -h -o %P|%N", "big|"+strings.Join(ranges, ",")+"\n")
	r.set("scontrol show node -o "+strings.Join(want, ","), strings.Join(show, "\n")+"\n")
	rep := testProber(r, nil).Run(context.Background(), []string{"batch.slurm.arch"})
	if res := rep.Probes["batch.slurm.arch"]; !res.OK || !strings.Contains(string(res.Data), `"archs":["x86_64"]`) {
		t.Fatalf("batch.slurm.arch = %+v", res)
	}
}

func TestSlurmArchProbeWithoutSlurm(t *testing.T) {
	rep := testProber(newFakeRunner(), nil).Run(context.Background(), []string{"batch.slurm.arch"})
	if res := rep.Probes["batch.slurm.arch"]; !res.OK || string(res.Data) != `{"present":false}` {
		t.Fatalf("batch.slurm.arch = %+v", res)
	}
}
