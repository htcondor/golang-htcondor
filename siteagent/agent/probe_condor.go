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

// batch.htcondor: whether the agent can use the login node's schedd, and
// the pool's slots, as the server offers them as queues. An HTCondor
// pool has no partitions and no time limit; what a glidein may ask for
// is bounded by the slots there are.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/siteagent"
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

// condorSlotConstraint leaves out dynamic slots: the partitionable
// slot's total stands for them.
const condorSlotConstraint = "DynamicSlot =!= true"

// condorSlotAttrs are what the probe reads of a slot: a partitionable
// slot's TotalSlot* size, else a static slot's own.
var condorSlotAttrs = []string{"Arch", "OpSys", "Cpus", "Memory", "Disk", "GPUs", "TotalSlotCpus",
	"TotalSlotMemory", "TotalSlotDisk", "TotalSlotGPUs", "GPUs_DeviceName", "CUDADeviceName"}

// maxSlotShapes bounds the shapes reported: the most common.
const maxSlotShapes = 64

// condor is the prober's HTCondor client: the shared one unless a test
// gave its own.
func (p *Prober) condor() condorClient {
	if p.Condor != nil {
		return p.Condor
	}
	return defaultCondor()
}

func probeHTCondor(ctx context.Context, r *probeRun) (any, string, error) {
	if det := r.detect(ctx); !det.Systems["htcondor"].Present && det.Detected != siteagent.BatchSystemHTCondor {
		return map[string]any{"present": false}, "", nil
	}
	client := r.condor()
	data := map[string]any{"present": true}
	// The agent submits as its own user through the library: whether
	// the schedd lets it is what decides if the cluster can take jobs.
	check, err := client.ping(ctx)
	if check != (scheddCheck{}) {
		data["schedd"] = check
	}
	if err != nil {
		data["not_ready"] = err.Error()
	}
	var g slotGroups
	if err := client.slots(ctx, condorSlotConstraint, condorSlotAttrs, g.add); err != nil {
		return data, g.raw.String(), fmt.Errorf("reading the pool's slots from the collector: %w", err)
	}
	shapes, slots := g.shapes()
	data["slots"] = slots
	data["slot_shapes"] = shapes
	return data, g.raw.String(), nil
}

// slotGroups groups slot ads into shapes, keeping the start of a
// listing of them as the probe's raw output.
type slotGroups struct {
	groups map[slotKey]*CondorSlotShape
	slots  int
	raw    strings.Builder
}

type slotKey struct {
	arch, opsys, gpuType string
	cpus, gpus           int
	mem                  int64
}

// slotSize is a slot's size: a partitionable slot's TotalSlot<name>, a
// static slot's own <name>.
func slotSize(ad *classad.ClassAd, name string) int64 {
	if v, ok := ad.EvaluateAttrInt("TotalSlot" + name); ok {
		return v
	}
	v, _ := ad.EvaluateAttrInt(name)
	return v
}

func (g *slotGroups) add(ad *classad.ClassAd) {
	arch, _ := ad.EvaluateAttrString("Arch")
	opsys, _ := ad.EvaluateAttrString("OpSys")
	cpus, mem, disk := int(slotSize(ad, "Cpus")), slotSize(ad, "Memory"), slotSize(ad, "Disk")
	gpus := max(int(slotSize(ad, "GPUs")), 0)
	gpuType := ""
	if gpus > 0 {
		if gpuType, _ = ad.EvaluateAttrString("GPUs_DeviceName"); gpuType == "" {
			gpuType, _ = ad.EvaluateAttrString("CUDADeviceName")
		}
	}
	if arch == "" || cpus <= 0 {
		return
	}
	if g.raw.Len() < siteagent.MaxProbeRawBytes {
		fmt.Fprintf(&g.raw, "%s\t%s\t%d\t%d\t%d\t%d\t%s\n", arch, opsys, cpus, mem, disk, gpus, gpuType)
	}
	g.slots++
	if g.groups == nil {
		g.groups = map[slotKey]*CondorSlotShape{}
	}
	k := slotKey{arch: arch, opsys: opsys, gpuType: gpuType, cpus: cpus, gpus: gpus, mem: mem}
	s := g.groups[k]
	if s == nil {
		s = &CondorSlotShape{Arch: arch, OpSys: opsys, CPUs: cpus, MemoryMB: mem, DiskKB: disk, GPUs: gpus, GPUType: gpuType}
		g.groups[k] = s
	}
	s.Count++
	if disk > 0 && (s.DiskKB <= 0 || disk < s.DiskKB) {
		s.DiskKB = disk
	}
}

// shapes are the groups, the most common first, and the slots counted.
func (g *slotGroups) shapes() ([]CondorSlotShape, int) {
	shapes := make([]CondorSlotShape, 0, len(g.groups))
	for _, s := range g.groups {
		shapes = append(shapes, *s)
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
	return shapes, g.slots
}
