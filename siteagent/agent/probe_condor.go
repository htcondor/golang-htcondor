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

// batch.htcondor: the pool's slots, as the server offers them as
// queues. An HTCondor pool has no partitions and no time limit; what a
// glidein may ask for is bounded by the slots there are.

import (
	"context"
	"sort"
	"strconv"
	"strings"
)

// CondorSlotShape is a kind of slot in the pool: partitionable slots
// (their whole size) and static ones alike in architecture, cores,
// memory and GPUs.
type CondorSlotShape struct {
	Arch     string `json:"arch"`
	OpSys    string `json:"opsys,omitempty"`
	CPUs     int    `json:"cpus"`
	MemoryMB int64  `json:"memory_mb"`
	// DiskKB is the least disk of the shape's slots.
	DiskKB  int64  `json:"disk_kb,omitempty"`
	GPUs    int    `json:"gpus,omitempty"`
	GPUType string `json:"gpu_type,omitempty"`
	Count   int    `json:"count"`
}

// condorStatusArgs list the pool's slots, leaving out dynamic slots
// (the partitionable slot's total stands for them): arch, OS, cores,
// memory (MB), disk (KB), GPUs and GPU model, a tab before each.
var condorStatusArgs = []string{"-constraint", "DynamicSlot =!= true", "-af:t", "Arch", "OpSys",
	"TotalSlotCpus ?: Cpus", "TotalSlotMemory ?: Memory", "TotalSlotDisk ?: Disk", "TotalSlotGPUs ?: GPUs ?: 0",
	"GPUs_DeviceName ?: CUDADeviceName"}

// maxSlotShapes bounds the shapes reported: the most common.
const maxSlotShapes = 64

// maxCondorStatusOutput bounds what condor_status may write for the
// probe: a slot is under 100 bytes, so this holds over 150,000 of them.
// The report keeps only the start of it as raw text.
const maxCondorStatusOutput = maxSlurmOutput

// outputBounder is a Runner that can keep more of a command's output.
type outputBounder interface {
	withMaxOutput(n int) Runner
}

func (r ExecRunner) withMaxOutput(n int) Runner {
	r.MaxOutput = n
	return r
}

func probeHTCondor(ctx context.Context, r *probeRun) (any, string, error) {
	if _, ok := r.has("condor_status"); !ok {
		return map[string]any{"present": false}, "", nil
	}
	data := map[string]any{"present": true}
	if out, _, err := r.run(ctx, "condor_version"); err == nil {
		data["version"] = strings.TrimSpace(firstLine(out))
	}
	// A pool's slots outgrow the probes' bound on output: this command
	// alone gets a larger one.
	large := *r.Prober
	if b, ok := large.Runner.(outputBounder); ok {
		large.Runner = b.withMaxOutput(maxCondorStatusOutput)
	}
	out, _, err := large.run(ctx, "condor_status", condorStatusArgs...)
	if err != nil {
		return data, out, err
	}
	shapes, slots, cut := parseCondorSlots(out)
	data["slots"] = slots
	data["slot_shapes"] = shapes
	if cut {
		data["truncated"] = true
	}
	return data, out, nil
}

// parseCondorSlots groups condor_status's slots into shapes, the most
// common first, and counts the slots. An unterminated last line is
// output cut at its bound, and is left out: cut says so.
func parseCondorSlots(out string) (shapes []CondorSlotShape, slots int, cut bool) {
	if i := strings.LastIndexByte(out, '\n'); i < len(out)-1 {
		out, cut = out[:i+1], true
	}
	type key struct {
		arch, opsys, gpuType string
		cpus, gpus           int
		mem                  int64
	}
	groups := map[key]*CondorSlotShape{}
	for _, line := range strings.Split(out, "\n") {
		c := strings.Split(strings.TrimPrefix(strings.TrimRight(line, "\r"), "\t"), "\t")
		if len(c) < 6 {
			continue
		}
		for i := range c {
			c[i] = strings.TrimSpace(c[i])
			if c[i] == "undefined" {
				c[i] = ""
			}
		}
		cpus, err1 := strconv.Atoi(c[2])
		mem, err2 := strconv.ParseInt(c[3], 10, 64)
		if err1 != nil || err2 != nil || cpus <= 0 || c[0] == "" {
			continue
		}
		disk, _ := strconv.ParseInt(c[4], 10, 64)
		gpus, _ := strconv.Atoi(c[5])
		gpuType := ""
		if len(c) > 6 && gpus > 0 {
			gpuType = strings.Join(c[6:], " ")
		}
		slots++
		k := key{arch: c[0], opsys: c[1], gpuType: gpuType, cpus: cpus, gpus: max(gpus, 0), mem: mem}
		g := groups[k]
		if g == nil {
			g = &CondorSlotShape{Arch: k.arch, OpSys: k.opsys, CPUs: cpus, MemoryMB: mem, DiskKB: disk, GPUs: k.gpus, GPUType: gpuType}
			groups[k] = g
		}
		g.Count++
		if disk > 0 && (g.DiskKB <= 0 || disk < g.DiskKB) {
			g.DiskKB = disk
		}
	}
	shapes = make([]CondorSlotShape, 0, len(groups))
	for _, g := range groups {
		shapes = append(shapes, *g)
	}
	sort.Slice(shapes, func(i, j int) bool {
		a, b := shapes[i], shapes[j]
		switch {
		case a.Count != b.Count:
			return a.Count > b.Count
		case a.CPUs != b.CPUs:
			return a.CPUs > b.CPUs
		case a.MemoryMB != b.MemoryMB:
			return a.MemoryMB > b.MemoryMB
		case a.GPUs != b.GPUs:
			return a.GPUs > b.GPUs
		case a.Arch != b.Arch:
			return a.Arch < b.Arch
		}
		return a.GPUType < b.GPUType
	})
	if len(shapes) > maxSlotShapes {
		shapes = shapes[:maxSlotShapes]
	}
	return shapes, slots, cut
}
