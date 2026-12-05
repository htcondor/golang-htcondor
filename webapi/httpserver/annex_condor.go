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

// An agent cluster whose login node is an HTCondor access point: its
// queues are the pool's architectures, from the agent's batch.htcondor
// probe.

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

// condorDefaultCores is what a glidein on an HTCondor pool asks for
// when the launch names no cores: a shared pool rarely has a whole
// machine free.
const condorDefaultCores = 8

// annexCondorProbe is batch.htcondor, as siteagent/agent writes it.
type annexCondorProbe struct {
	// NotReady says why the agent cannot use the login node's schedd.
	NotReady string `json:"not_ready"`
	Slots    int    `json:"slots"`
	Shapes   []struct {
		Arch     string `json:"arch"`
		OpSys    string `json:"opsys"`
		CPUs     int    `json:"cpus"`
		MemoryMB int64  `json:"memory_mb"`
		GPUs     int    `json:"gpus"`
		GPUType  string `json:"gpu_type"`
		Count    int    `json:"count"`
	} `json:"slot_shapes"`
}

// applyCondorProbe sets the cluster's queues from batch.htcondor: one
// per architecture of the pool's Linux slots, the most common the
// default, and the cluster's Arch when there is one. It returns why the
// agent cannot use the schedd, when the probe says.
func applyCondorProbe(t *annexTarget, v *AnnexCluster, report siteagent.ProbeReport) (notReady string) {
	p, ok := report.Probes["batch.htcondor"]
	if !ok || len(p.Data) == 0 {
		return ""
	}
	var data annexCondorProbe
	if json.Unmarshal(p.Data, &data) != nil {
		return ""
	}
	if !p.OK {
		return data.NotReady
	}
	queues, nodes := condorQueues(data)
	v.Queues = append(v.Queues, queues...)
	for _, q := range queues {
		t.nodes[q.Name] = nodes[q.Name]
		if q.Default {
			v.DefaultQueue = q.Name
		}
	}
	switch len(queues) {
	case 0:
	case 1:
		v.Arch = queues[0].Arch
	default:
		v.Arch = ""
	}
	return data.NotReady
}

// condorQueues are the queues of a pool: one per Arch of its Linux
// slots, named for it in lower case (x86_64), each slot shape a kind of
// node. A glidein asks for condorDefaultCores cores, or fewer where the
// typical slot is smaller, and may ask for up to the largest slot. The
// pool sets no time limit: the annex's own applies.
func condorQueues(data annexCondorProbe) ([]annex.Queue, map[string][]annex.NodeSize) {
	nodes := map[string][]annex.NodeSize{}
	arch := map[string]string{}
	slots := map[string]int{}
	var order []string
	for _, s := range data.Shapes {
		if s.CPUs <= 0 || s.Count <= 0 || annex.HTCondorArch(strings.ToLower(s.Arch)) == "" ||
			(s.OpSys != "" && !strings.EqualFold(s.OpSys, "LINUX")) {
			continue
		}
		name := strings.ToLower(s.Arch)
		if _, seen := arch[name]; !seen {
			arch[name] = annex.HTCondorArch(name)
			order = append(order, name)
		}
		nodes[name] = append(nodes[name], annex.NodeSize{Count: s.Count, CPUs: s.CPUs, MemoryMB: s.MemoryMB,
			GPUs: max(s.GPUs, 0), GPUType: s.GPUType})
		slots[name] += s.Count
	}
	sort.SliceStable(order, func(i, j int) bool { return slots[order[i]] > slots[order[j]] })
	queues := make([]annex.Queue, 0, len(order))
	for i, name := range order {
		q := annex.Queue{Name: name, Arch: arch[name], Default: i == 0, MaxHours: annex.MaxHours,
			MaxNodes: min(annex.MaxNodes, slots[name])}
		var typical annex.NodeSize
		var gpuTypes []string
		for _, n := range nodes[name] {
			if n.Count > typical.Count || (n.Count == typical.Count && n.CPUs > typical.CPUs) {
				typical = n
			}
			q.MaxCores = max(q.MaxCores, n.CPUs)
			q.MaxGPUs = max(q.MaxGPUs, n.GPUs)
			if n.GPUs > 0 && n.GPUType != "" && !slices.Contains(gpuTypes, n.GPUType) {
				gpuTypes = append(gpuTypes, n.GPUType)
			}
		}
		q.Cores = min(typical.CPUs, condorDefaultCores)
		if typical.MemoryMB > 1 {
			q.MemoryMB = typical.MemoryMB * int64(q.Cores) / int64(typical.CPUs)
		}
		q.GPUType = strings.Join(gpuTypes, ",")
		q.Nodes = nodes[name]
		q.Label = fmt.Sprintf("%s: %d slots, up to %d cores", name, slots[name], q.MaxCores)
		if mem := maxMemory(nodes[name]); mem > 0 {
			q.Label += fmt.Sprintf(" and %d GB", mem/1024)
		}
		if q.MaxGPUs > 0 {
			q.Label += gpuLabel(nodes[name], q.MaxGPUs, q.GPUType)
		}
		queues = append(queues, q)
	}
	return queues, nodes
}

func maxMemory(nodes []annex.NodeSize) int64 {
	var m int64
	for _, n := range nodes {
		m = max(m, n.MemoryMB)
	}
	return m
}
