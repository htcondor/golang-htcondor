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

package httpserver

// An agent cluster with no batch system, whose agent runs jobs on its
// own host (siteagent.BatchSystemLocal): one queue, the host, from the
// agent's cpu, memory and gpu.nvidia probes. Nothing there limits a
// glidein's time, so a launch may keep one running until it is removed.

import (
	"encoding/json"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

// annexLocalQueue is the name of a local host's one queue.
const annexLocalQueue = "local"

// applyLocalProbes sets the host's queue from its probes, when they
// say how many cores it has.
func applyLocalProbes(t *annexTarget, v *AnnexCluster, report siteagent.ProbeReport, host string) {
	var cpu struct {
		NCPU int `json:"ncpu"`
	}
	if p, ok := report.Probes["cpu"]; !ok || !p.OK || json.Unmarshal(p.Data, &cpu) != nil || cpu.NCPU < 1 {
		return
	}
	var mem struct {
		TotalKB int64 `json:"total_kb"`
	}
	if p, ok := report.Probes["memory"]; ok && p.OK {
		_ = json.Unmarshal(p.Data, &mem)
	}
	var gpu struct {
		Devices []json.RawMessage `json:"devices"`
	}
	if p, ok := report.Probes["gpu.nvidia"]; ok && p.OK {
		_ = json.Unmarshal(p.Data, &gpu)
	}
	node := annex.NodeSize{Count: 1, CPUs: cpu.NCPU, MemoryMB: max(mem.TotalKB/1024, 0), GPUs: len(gpu.Devices)}
	label := "This host"
	if host != "" {
		label = host + ", directly"
	}
	q := annex.Queue{
		Name: annexLocalQueue, Label: label, Default: true, Available: "up",
		MaxHours: annex.MaxHours, MaxNodes: 1,
		Cores: node.CPUs, MaxCores: node.CPUs, MemoryMB: node.MemoryMB,
		GPUs: node.GPUs, MaxGPUs: node.GPUs,
		Nodes: []annex.NodeSize{node}, Arch: v.Arch, Indefinite: true,
	}
	v.Queues = append(v.Queues, q)
	v.DefaultQueue = q.Name
	t.nodes[q.Name] = q.Nodes
}
