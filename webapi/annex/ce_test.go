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
	"errors"
	"slices"
	"strings"
	"testing"
)

func ceLaunch() Launch {
	return Launch{
		Kind: KindCE, Cluster: "osg", ClusterID: ClusterID(KindCE, "osg"), Title: "OSG CE",
		Queue: CEQueue, Nodes: 2, Hours: 6, IdleMinutes: 10,
		Cores: 8, MemoryMB: 8 * CEMemoryPerCoreMB, GlideinCPUs: 8, GlideinMemoryMB: 8 * CEMemoryPerCoreMB * 9 / 10,
		AnnexName: "osg-alice", RequestID: "annex-ce1",
		Schedd: "ap.example.edu", Owner: "alice", CollectorHost: "cm.example.edu:9618, ap.example.edu:9618?sock=ap_collector",
		CESchedd: "ce.example.org", CECollector: "ce.example.org:9619",
	}
}

// The CE glidein is a Condor-C job to the CE's schedd. Its SciToken is
// in its spool (Iwd, once spooled), named by ScitokensFile, and is not
// sent on to the CE; the CE is asked for cores, memory and walltime in
// the attributes HTCondor-CE's router reads.
func TestCEGlideinJobAd(t *testing.T) {
	l := ceLaunch()
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"batch_queue", "batch_runtime", "batch_project", "remote_RequestCpus"} {
		if strings.Contains(submit, line) {
			t.Errorf("a CE glidein has %s:\n%s", line, submit)
		}
	}
	ads := procAds(t, submit)
	if len(ads) != 2 {
		t.Fatalf("%d procs, want one per node (2)", len(ads))
	}
	ad := ads[1]
	for name, want := range map[string]string{
		"GridResource": "condor ce.example.org ce.example.org:9619", "SiteAnnexKind": "ce",
		"SiteAnnexCluster": "ce:osg", "SiteAnnexName": "osg-alice", "TransferInput": "idtoken,ce.scitoken",
		"remote_TransferInput": "idtoken",
	} {
		if got := str(t, ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]int64{"xcount": 8, "maxMemory": 8 * CEMemoryPerCoreMB, "maxWallTime": 6 * 60} {
		if got := num(t, ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	// The schedd sets Iwd to the job's spool directory when it is
	// submitted for spooling; ScitokensFile follows it.
	if err := ad.Set("Iwd", "/var/lib/condor/spool/7/1/cluster7.proc1.subproc0"); err != nil {
		t.Fatal(err)
	}
	if got := str(t, ad, "ScitokensFile"); got != "/var/lib/condor/spool/7/1/cluster7.proc1.subproc0/"+CETokenFile {
		t.Errorf("ScitokensFile = %q", got)
	}
	if _, ok := ad.Lookup("remote_ScitokensFile"); !ok {
		t.Error("no remote_ScitokensFile: the CE would be given the token's path")
	} else if v := ad.EvaluateAttr("remote_ScitokensFile"); !v.IsUndefined() {
		t.Errorf("remote_ScitokensFile = %v, want undefined so the CE gets no path", v)
	}
	args := argMap(t, str(t, ad, "Arguments"))
	for opt, want := range map[string]string{
		"--cpus": "8", "--memory": "14745", "--gpus": "0", "--lifetime": "21600", "--token": TokenFile,
		"--pool": "ap.example.edu:9618?sock=ap_collector",
	} {
		if got, ok := args[opt]; !ok || got != want {
			t.Errorf("glidein %s = %q, want %q", opt, got, want)
		}
	}

	// Execute-point configuration goes to the CE; the SciToken still does
	// not.
	l.Customize = Customization{ExecuteConfig: "X = 1\n"}
	submit, err = l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ad = procAds(t, submit)[0]
	if got := str(t, ad, "remote_TransferInput"); got != "idtoken,"+ConfigFile {
		t.Errorf("remote_TransferInput = %q", got)
	}
	if got := str(t, ad, "TransferInput"); got != "idtoken,"+ConfigFile+","+CETokenFile {
		t.Errorf("TransferInput = %q", got)
	}
}

// What a CE cannot be asked for, and a CE's values in any other kind's
// launch, are refused before they reach a submit file.
func TestCELaunchRefusals(t *testing.T) {
	for name, mutate := range map[string]func(*Launch){
		"renewed token":       func(l *Launch) { l.RenewedLevels = []string{"READ"} },
		"until removed":       func(l *Launch) { l.Indefinite, l.Hours, l.IdleMinutes = true, 0, 0 },
		"allocation":          func(l *Launch) { l.Project = "abc123" },
		"GPUs":                func(l *Launch) { l.GPUs = 1 },
		"no CE schedd":        func(l *Launch) { l.CESchedd = "" },
		"space in CE schedd":  func(l *Launch) { l.CESchedd = "ce example" },
		"collector no port":   func(l *Launch) { l.CECollector = "ce.example.org" },
		"collector with sock": func(l *Launch) { l.CECollector = "ce.example.org:9619?sock=x" },
		"batch system":        func(l *Launch) { l.BatchSystem = "slurm" },
		"agent with a CE":     func(l *Launch) { *l = agentLaunch(); l.CESchedd = "ce.example.org" },
		"Tapis with a CE":     func(l *Launch) { *l = tapisLaunch(); l.CECollector = "ce.example.org:9619" },
	} {
		l := ceLaunch()
		mutate(&l)
		if s, err := l.SubmitFile(); err == nil {
			t.Errorf("%s: accepted:\n%s", name, s)
		}
	}
}

// A CE takes no extra batch options, and the attributes a CE glidein's
// submit file sets cannot be customized.
func TestCECustomization(t *testing.T) {
	_, err := (&Customization{BatchArgs: "--qos=high"}).CheckFor(KindCE, "")
	var ce *CustomizeError
	if !errors.As(err, &ce) || ce.Field != FieldBatchArgs {
		t.Errorf("batch options on a CE: %v", err)
	}
	for _, name := range []string{"ScitokensFile", "xcount", "MAXMEMORY", "maxWallTime", "remote_TransferInput"} {
		if _, err := (&Customization{JobAttributes: map[string]string{name: "1"}}).CheckFor(KindCE, ""); err == nil {
			t.Errorf("%s may be customized", name)
		}
	}
	got, err := (&Customization{JobAttributes: map[string]string{"queue_hint": `"gpu"`}, ExecuteConfig: "X = 1"}).CheckFor(KindCE, "")
	if err != nil || got.JobAttributes["queue_hint"] != `"gpu"` {
		t.Errorf("a CE customization: %+v %v", got, err)
	}
}

func TestNewCE(t *testing.T) {
	ce, err := NewCE(CEConfig{Name: "osg", Collector: "ce.example.org", Groups: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	want := CE{Name: "osg", Label: "osg", Schedd: "ce.example.org", Collector: "ce.example.org:9619",
		Audience: "ce.example.org:9619", Groups: []string{"*"}}
	if ce.Name != want.Name || ce.Label != want.Label || ce.Schedd != want.Schedd || ce.Collector != want.Collector ||
		ce.Audience != want.Audience || !slices.Equal(ce.Groups, want.Groups) {
		t.Errorf("defaults: %+v, want %+v", ce, want)
	}
	ce, err = NewCE(CEConfig{Name: "k8s-ce", Label: " Nautilus CE ", Schedd: "ce1.example.org@pool",
		Collector: " ce.example.org:9620 ", Audience: "https://wlcg.cern.ch/jwt/v1/any"})
	if err != nil {
		t.Fatal(err)
	}
	if ce.Label != "Nautilus CE" || ce.Schedd != "ce1.example.org@pool" || ce.Collector != "ce.example.org:9620" ||
		ce.Audience != "https://wlcg.cern.ch/jwt/v1/any" {
		t.Errorf("explicit: %+v", ce)
	}
	for name, c := range map[string]CEConfig{
		"upper-case name":  {Name: "OSG", Collector: "ce.example.org"},
		"underscore name":  {Name: "o_sg", Collector: "ce.example.org"},
		"no collector":     {Name: "osg"},
		"collector URL":    {Name: "osg", Collector: "https://ce.example.org"},
		"collector sinful": {Name: "osg", Collector: "<1.2.3.4:9619>"},
		"bad port":         {Name: "osg", Collector: "ce.example.org:99999"},
		"space in host":    {Name: "osg", Collector: "ce example.org", Schedd: "ce.example.org", Audience: "ce"},
		"query in host":    {Name: "osg", Collector: "ce.example.org?sock=collector", Schedd: "ce.example.org", Audience: "ce"},
		"word port":        {Name: "osg", Collector: "ce.example.org:http"},
		"space in schedd":  {Name: "osg", Collector: "ce.example.org", Schedd: "ce example"},
		"quote in schedd":  {Name: "osg", Collector: "ce.example.org", Schedd: `ce"x`},
		"space in aud":     {Name: "osg", Collector: "ce.example.org", Audience: "a b"},
		"quote in aud":     {Name: "osg", Collector: "ce.example.org", Audience: `a"b`},
		"long label":       {Name: "osg", Collector: "ce.example.org", Label: strings.Repeat("x", 65)},
		"newline in label": {Name: "osg", Collector: "ce.example.org", Label: "a\nb"},
	} {
		if ce, err := NewCE(c); err == nil {
			t.Errorf("%s: accepted as %+v", name, ce)
		}
	}
}

// A CE's one queue holds a launch to the annex's own limits.
func TestCEQueues(t *testing.T) {
	q := CEQueues()
	if len(q) != 1 || q[0].Name != CEQueue || !q[0].Default || q[0].MaxHours != MaxHours || q[0].MaxNodes != MaxNodes ||
		q[0].Indefinite || q[0].MaxGPUs != 0 {
		t.Errorf("%+v", q)
	}
}
