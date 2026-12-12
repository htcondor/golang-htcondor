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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/siteagent/agent"
	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

// procAds parses a submit file with golang-htcondor's submit parser, as
// the server's submit does, and returns its proc ads.
func procAds(t *testing.T, submit string) []*classad.ClassAd {
	t.Helper()
	sf, err := htcondor.ParseSubmitFile(strings.NewReader(submit))
	if err != nil {
		t.Fatalf("ParseSubmitFile: %v\n%s", err, submit)
	}
	res, err := sf.Submit(77)
	if err != nil {
		t.Fatalf("Submit: %v\n%s", err, submit)
	}
	return res.ProcAds
}

func str(t *testing.T, ad *classad.ClassAd, name string) string {
	t.Helper()
	v, ok := ad.EvaluateAttrString(name)
	if !ok {
		t.Errorf("%s is not a string in the job ad", name)
	}
	return v
}

func num(t *testing.T, ad *classad.ClassAd, name string) int64 {
	t.Helper()
	v, ok := ad.EvaluateAttrInt(name)
	if !ok {
		t.Errorf("%s is not an integer in the job ad", name)
	}
	return v
}

// argMap reads the glidein's arguments (new syntax, single-quoted
// values without spaces) as option -> value; a flag maps to "".
func argMap(t *testing.T, args string) map[string]string {
	t.Helper()
	out := map[string]string{}
	words := strings.Fields(args)
	for i := 0; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "--") {
			t.Fatalf("argument %q is not an option, in %q", w, args)
		}
		if i+1 < len(words) && !strings.HasPrefix(words[i+1], "--") {
			out[w] = strings.Trim(words[i+1], "'")
			i++
			continue
		}
		out[w] = ""
	}
	return out
}

func agentLaunch() Launch {
	return Launch{
		Kind: KindAgent, Cluster: "anvil", ClusterID: ClusterID(KindAgent, "anvil"), Title: "anvil",
		Queue: "shared", Project: "abc123", Nodes: 2, Hours: 6, IdleMinutes: 15,
		Cores: 64, MemoryMB: 256000, GlideinCPUs: 64, GlideinMemoryMB: 230400,
		AnnexName: "anvil-alice", RequestID: "annex-1x2y", TarballURL: "https://example.org/condor.tar.gz",
		Schedd: "ap.example.edu", Owner: "alice", SiteServer: "https://ap.example.edu",
		CollectorHost: "cm.example.edu:9618, ap.example.edu:9618?sock=ap_collector",
	}
}

func tapisLaunch() Launch {
	return Launch{ //nolint:gosec // G101: a credd service name, not a credential
		Kind: KindTapis, Cluster: "vista", ClusterID: ClusterID(KindTapis, "vista"), Title: "Vista",
		Queue: "gh", Nodes: 1, Hours: 4, IdleMinutes: 10, Cores: 72, RequireTarget: true,
		AnnexName: "vista-alice", RequestID: "annex-abc",
		Schedd: "ap.example.edu", Owner: "alice", CollectorHost: "cm1.example.edu cm2.example.edu",
		TapisTenant: "https://tacc.tapis.io", CreddService: "webapi-site-tacc", TapisFrom: "vista-tapis",
	}
}

// The agent glidein's submit file makes the grid job the site GAHP
// runs: batch site on the named cluster, the batch directives, the
// remote cores and memory, the marker, and the glidein's arguments with
// the annex collector as both pool and CCB.
func TestAgentGlideinJobAd(t *testing.T) {
	l := agentLaunch()
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ads := procAds(t, submit)
	if len(ads) != 2 {
		t.Fatalf("%d procs, want one per node (2)", len(ads))
	}
	ad := ads[1]
	for name, want := range map[string]string{
		"GridResource": "batch site", "remote_SiteCluster": "anvil", "remote_SiteServer": "https://ap.example.edu", "BatchQueue": "shared",
		"BatchProject": "abc123", "TransferInput": "idtoken",
		"TransferOutput": "glidein-logs.tar.gz", "Out": "glidein.out", "Err": "glidein.err",
		"JobBatchName": "anvil-alice", "SiteAnnexName": "anvil-alice", "SiteAnnexCluster": "agent:anvil",
		"SiteAnnexKind": "agent", MarkerRequestID: "annex-1x2y",
	} {
		if got := str(t, ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]int64{
		"BatchRuntime": 6 * 3600, "remote_RequestCpus": 64, "remote_RequestMemory": 256000, "JobUniverse": 9,
	} {
		if got := num(t, ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if cmd := str(t, ad, "Cmd"); filepath.Base(cmd) != ExecutableName {
		t.Errorf("Cmd = %q, want %s", cmd, ExecutableName)
	}
	if b, ok := ad.EvaluateAttrBool(Marker); !ok || !b {
		t.Errorf("%s is not true", Marker)
	}
	for _, name := range []string{"remote_TapisBaseUrl", "remote_TapisCreddService", "remote_TapisSetupFrom"} {
		if _, ok := ad.Lookup(name); ok {
			t.Errorf("an agent glidein has %s", name)
		}
	}
	args := argMap(t, str(t, ad, "Arguments"))
	for opt, want := range map[string]string{
		"--schedd": "ap.example.edu", "--pool": "ap.example.edu:9618?sock=ap_collector",
		"--ccb": "ap.example.edu:9618?sock=ap_collector", "--owner": "alice", "--token": "idtoken",
		"--annex-name": "anvil-alice", "--request-id": NodeRequestID("annex-1x2y", num(t, ad, "ProcId")), "--idle": "900", "--lifetime": "21600",
		"--cpus": "64", "--memory": "230400", "--tarball-url": "https://example.org/condor.tar.gz",
	} {
		if got, ok := args[opt]; !ok || got != want {
			t.Errorf("glidein %s = %q (given %v), want %q", opt, got, ok, want)
		}
	}
	if _, ok := args["--require-target"]; ok {
		t.Error("--require-target without being asked")
	}
	l.SiteServer = ""
	if submit, err := l.SubmitFile(); err != nil || strings.Contains(submit, "SiteServer") {
		t.Errorf("no server URL: %v\n%s", err, submit)
	}
	l.SiteServer = "https://ap_1.example.edu:8443/htc"
	if submit, err := l.SubmitFile(); err != nil || !strings.Contains(submit, `+remote_SiteServer = "https://ap_1.example.edu:8443/htc"`) {
		t.Errorf("a host with _: %v\n%s", err, submit)
	}
}

// The Tapis glidein is the TACC Annex site app's: batch tapis with the
// Tapis setup attributes, 1 MB of memory for Slurm, and without an
// annex collector, every collector of the schedd as the pool and no
// --ccb.
func TestTapisGlideinJobAd(t *testing.T) {
	l := tapisLaunch()
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ads := procAds(t, submit)
	if len(ads) != 1 {
		t.Fatalf("%d procs, want 1", len(ads))
	}
	ad := ads[0]
	for name, want := range map[string]string{ //nolint:gosec // G101: names of attributes, not credentials
		"GridResource": "batch tapis", "BatchQueue": "gh", "remote_TapisBaseUrl": "https://tacc.tapis.io",
		"remote_TapisCreddService": "webapi-site-tacc", "remote_TapisSetupFrom": "vista-tapis",
		"SiteAnnexCluster": "tapis:vista", "SiteAnnexKind": "tapis", "SiteAnnexName": "vista-alice",
	} {
		if got := str(t, ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]int64{"remote_RequestCpus": 72, "remote_RequestMemory": 1, "BatchRuntime": 4 * 3600} {
		if got := num(t, ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	for _, name := range []string{"remote_SiteCluster", "remote_SiteServer", "BatchProject"} {
		if _, ok := ad.Lookup(name); ok {
			t.Errorf("a Tapis glidein without a project has %s", name)
		}
	}
	args := argMap(t, str(t, ad, "Arguments"))
	if args["--pool"] != "cm1.example.edu,cm2.example.edu" {
		t.Errorf("--pool = %q, want every collector", args["--pool"])
	}
	for _, opt := range []string{"--ccb", "--cpus", "--memory", "--tarball-url"} {
		if _, ok := args[opt]; ok {
			t.Errorf("glidein has %s", opt)
		}
	}
	if _, ok := args["--require-target"]; !ok {
		t.Error("no --require-target")
	}
}

// Nothing that could break out of a value reaches a submit file.
func TestLaunchRefusesBadValues(t *testing.T) {
	for name, mutate := range map[string]func(*Launch){
		"quote in annex":     func(l *Launch) { l.AnnexName = `a"b` },
		"newline in project": func(l *Launch) { l.Project = "abc\nqueue 100" },
		"macro in queue":     func(l *Launch) { l.Queue = "$(Foo)" },
		"space in schedd":    func(l *Launch) { l.Schedd = "ap example" },
		"quote in pool":      func(l *Launch) { l.CollectorHost = "cm'x" },
		"too many nodes":     func(l *Launch) { l.Nodes = MaxNodes + 1 },
		"no hours":           func(l *Launch) { l.Hours = 0 },
		"bad tarball":        func(l *Launch) { l.TarballURL = "file:///etc/passwd" },
		"bad owner":          func(l *Launch) { l.Owner = "al ice" },
		"quote in server":    func(l *Launch) { l.SiteServer = `https://ap.example.edu/"x` },
		"space in server":    func(l *Launch) { l.SiteServer = "https://ap.example.edu/a b" },
		"macro in server":    func(l *Launch) { l.SiteServer = "https://$(Foo)" },
		"server not a URL":   func(l *Launch) { l.SiteServer = "ap.example.edu" },
		"bad tenant":         func(l *Launch) { *l = tapisLaunch(); l.TapisTenant = "http://tacc.tapis.io" },
		"bad service":        func(l *Launch) { *l = tapisLaunch(); l.CreddService = `x"` },
	} {
		l := agentLaunch()
		mutate(&l)
		if s, err := l.SubmitFile(); err == nil {
			t.Errorf("%s: accepted:\n%s", name, s)
		}
	}
}

func slot(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	// A Linux slot with room for the test job; text adds or overrides.
	ad, err := classad.Parse(`[OpSys = "LINUX"; Memory = 1000; Disk = 1000000; HasFileTransfer = true;
		CondorVersion = "$CondorVersion: 25.15.0 2026-11-01 $"; ` + text + "]")
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// The test job runs only on a slot of the named annex with the
// cluster's Arch, for each of TACC's Arches.
func TestTestJobRequirements(t *testing.T) {
	slots := map[string]*classad.ClassAd{
		"x86 annex":  slot(t, `AnnexName = "c-alice"; Arch = "X86_64"`),
		"arm annex":  slot(t, `AnnexName = "c-alice"; Arch = "aarch64"`),
		"other x86":  slot(t, `AnnexName = "c-bob"; Arch = "X86_64"`),
		"other arm":  slot(t, `AnnexName = "c-bob"; Arch = "aarch64"`),
		"pool slot":  slot(t, `Arch = "X86_64"`),
		"no arch":    slot(t, `AnnexName = "c-alice"`),
		"pool arm":   slot(t, `Arch = "aarch64"`),
		"other name": slot(t, `AnnexName = "C-ALICE-2"; Arch = "aarch64"`),
		"not linux":  slot(t, `AnnexName = "c-alice"; Arch = "X86_64"; OpSys = "WINDOWS"`),
	}
	for _, c := range []struct {
		arch string
		want []string
	}{
		{TapisClusterByName("stampede3").Arch, []string{"x86 annex"}},
		{TapisClusterByName("vista").Arch, []string{"arm annex"}},
		{"", []string{"arm annex", "x86 annex"}},
	} {
		submit, err := TestSubmitFile("c-alice", "tapis:x", c.arch)
		if err != nil {
			t.Fatal(err)
		}
		ads := procAds(t, submit)
		job := ads[0]
		if b, ok := job.EvaluateAttrBool(TestMarker); !ok || !b {
			t.Errorf("no %s", TestMarker)
		}
		if got := str(t, job, "TargetAnnexName"); got != "c-alice" {
			t.Errorf("TargetAnnexName = %q", got)
		}
		if got := num(t, job, "RequestCpus"); got != 1 {
			t.Errorf("RequestCpus = %d", got)
		}
		var matched []string
		for name, s := range slots {
			m := classad.NewMatchClassAd(job, s)
			if v := m.EvaluateAttrLeft("Requirements"); v.IsBool() {
				if b, _ := v.BoolValue(); b {
					matched = append(matched, name)
				}
			}
		}
		slices.Sort(matched)
		if !slices.Equal(matched, c.want) {
			req, _ := job.Lookup("Requirements")
			t.Errorf("arch %q: the test job matches %v, want %v (Requirements = %v)", c.arch, matched, c.want, req)
		}
	}
}

func TestAnnexCollector(t *testing.T) {
	for _, c := range []struct{ host, annex, pool, ccb string }{
		{"cm.example.edu", "", "cm.example.edu", ""},
		{"cm1, cm2", "", "cm1,cm2", ""},
		{"cm1 ap:9618?sock=ap_collector", "ap:9618?sock=ap_collector", "ap:9618?sock=ap_collector", "ap:9618?sock=ap_collector"},
		{"<1.2.3.4:9618?addrs=x&sock=ap_collector>", "<1.2.3.4:9618?addrs=x&sock=ap_collector>", "<1.2.3.4:9618?addrs=x&sock=ap_collector>", "<1.2.3.4:9618?addrs=x&sock=ap_collector>"},
		{"cm:9618?sock=ap_collector2", "", "cm:9618?sock=ap_collector2", ""},
	} {
		if got := CollectorOf(c.host); got != c.annex {
			t.Errorf("CollectorOf(%q) = %q, want %q", c.host, got, c.annex)
		}
		pool, ccb := GlideinCollectors(c.host)
		if pool != c.pool || ccb != c.ccb {
			t.Errorf("GlideinCollectors(%q) = %q, %q; want %q, %q", c.host, pool, ccb, c.pool, c.ccb)
		}
	}
}

func TestGlideinError(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "",
		"just one line\n\n": "just one line",
		"2026-01-01T00:00:00Z n1 ERROR: first\nsome noise\n2026-01-01T00:00:01Z n1 ERROR: could not download x\ntrailer\n": "could not download x",
		strings.Repeat("é", 400): strings.Repeat("é", 300) + "…",
	} {
		if got := GlideinError(in); got != want {
			t.Errorf("GlideinError(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStatus(t *testing.T) {
	for _, c := range []struct {
		j    Job
		want string
	}{
		{Job{Kind: KindTapis, ClusterTitle: "Vista", JobStatus: 1}, "Setting up TACC and submitting"},
		{Job{Kind: KindAgent, ClusterTitle: "anvil", JobStatus: 1}, "Submitting to anvil"},
		{Job{Kind: KindAgent, ClusterTitle: "anvil", JobStatus: 1, GridJobID: "batch site x"}, "In anvil’s queue"},
		{Job{ClusterTitle: "anvil", JobStatus: 2}, "Running on anvil"},
		{Job{JobStatus: 4, HasExitCode: true}, "Finished"},
		{Job{JobStatus: 4, HasExitCode: true, ExitCode: 1, Error: "boom"}, "Glidein failed (exit 1): boom"},
		{Job{JobStatus: 5, HoldReasonCode: 16}, "Uploading the glidein"},
		{Job{JobStatus: 5, HoldReason: "Tapis job failed: x"}, "Stopped: Tapis job failed: x"},
		{Job{ClusterTitle: "Vista", JobStatus: 5, HoldReason: "setting up Tapis: log in once over SSH"},
			"Stopped: log in to Vista over SSH once, then remove this and launch again. (setting up Tapis: log in once over SSH)"},
	} {
		if got := Status(c.j); got != c.want {
			t.Errorf("Status(%+v) = %q, want %q", c.j, got, c.want)
		}
	}
}

func TestSlurmMinutes(t *testing.T) {
	for in, want := range map[string]struct {
		m         int
		unlimited bool
		ok        bool
	}{
		"2-00:00:00": {2880, false, true}, "48:00:00": {2880, false, true}, "30": {30, false, true},
		"1-12": {2160, false, true}, "1-12:30": {2190, false, true}, "45:10": {45, false, true},
		"infinite": {0, true, true}, "UNLIMITED": {0, true, true}, "": {0, false, false}, "x": {0, false, false},
	} {
		m, u, ok := SlurmMinutes(in)
		if m != want.m || u != want.unlimited || ok != want.ok {
			t.Errorf("SlurmMinutes(%q) = %d %v %v, want %+v", in, m, u, ok, want)
		}
	}
}

func TestTapisTenantOf(t *testing.T) {
	for in, want := range map[string]string{ //nolint:gosec // G101: token URLs, not tokens
		"https://tacc.tapis.io/v3/oauth2/tokens":   "https://tacc.tapis.io",
		"https://dev.develop.tapis.io:8443/v3/x":   "https://dev.develop.tapis.io:8443",
		"http://insecure.example/v3/oauth2/tokens": DefaultTapisTenant,
		"": DefaultTapisTenant,
	} {
		if got := TapisTenantOf(in); got != want {
			t.Errorf("TapisTenantOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// An agent glidein that asks for GPUs carries the count to the site
// GAHP as remote_RequestGPUs, and tells the glidein to offer those GPUs
// and no others; one that asks for none says so.
func TestAgentGlideinGPUs(t *testing.T) {
	l := agentLaunch()
	l.GPUs = 2
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ad := procAds(t, submit)[0]
	if got := num(t, ad, "remote_RequestGPUs"); got != 2 {
		t.Errorf("remote_RequestGPUs = %d, want 2", got)
	}
	if got := argMap(t, str(t, ad, "Arguments"))["--gpus"]; got != "2" {
		t.Errorf("glidein --gpus = %q, want 2", got)
	}

	l.GPUs = 0
	submit, err = l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ad = procAds(t, submit)[0]
	if _, ok := ad.Lookup("remote_RequestGPUs"); ok {
		t.Error("remote_RequestGPUs without GPUs")
	}
	if got, ok := argMap(t, str(t, ad, "Arguments"))["--gpus"]; !ok || got != "0" {
		t.Errorf("glidein --gpus = %q (given %v), want 0", got, ok)
	}

	// A Tapis glidein has the whole node and finds its own.
	tl := tapisLaunch()
	submit, err = tl.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ad = procAds(t, submit)[0]
	if _, ok := argMap(t, str(t, ad, "Arguments"))["--gpus"]; ok {
		t.Error("a Tapis glidein has --gpus")
	}

	l.GPUs = MaxGPUs + 1
	if _, err := l.SubmitFile(); err == nil {
		t.Errorf("%d GPUs accepted", l.GPUs)
	}
}

// gridmanagerSubmitAd is the submit ad HTCondor's gridmanager hands a
// batch GAHP for job ad (INFNBatchJob::buildSubmitAd), as far as the
// site GAHP reads it: the attributes it copies, Queue from BatchQueue,
// and every remote_X as X.
func gridmanagerSubmitAd(t *testing.T, job *classad.ClassAd, iwd string) *classad.ClassAd {
	t.Helper()
	out := classad.New()
	for _, name := range []string{"RequestMemory", "BatchProject", "BatchRuntime", "BatchExtraSubmitArgs", "TransferInput",
		"Arguments", "Out", "Err"} {
		if e, ok := job.Lookup(name); ok {
			out.InsertExpr(name, e)
		}
	}
	if gpus, ok := job.EvaluateAttrInt("RequestGPUs"); ok && gpus > 0 {
		out.InsertAttr("GPUNumber", gpus)
	}
	if q, ok := job.EvaluateAttrString("BatchQueue"); ok {
		out.InsertAttrString("Queue", q)
	}
	out.InsertAttrString("Iwd", iwd)
	out.InsertAttrString("Cmd", filepath.Join(iwd, ExecutableName))
	out.InsertAttrString("gridtype", "site")
	for _, name := range job.GetAttributes() {
		if len(name) > 7 && strings.EqualFold(name[:7], "remote_") {
			e, _ := job.Lookup(name)
			out.InsertExpr(name[7:], e)
		}
	}
	return out
}

// The GPUs a glidein asks for reach sbatch as --gpus, beside its cores,
// by the path its cores take.
func TestAgentGlideinGPUsReachSbatch(t *testing.T) {
	iwd := t.TempDir()
	for _, f := range []string{ExecutableName, TokenFile} {
		if err := os.WriteFile(filepath.Join(iwd, f), []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := agentLaunch()
	l.Cores, l.GlideinCPUs, l.GPUs, l.MemoryMB = 32, 32, 2, 128000
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := gahp.Parse(gridmanagerSubmitAd(t, procAds(t, submit)[0], iwd))
	if err != nil {
		t.Fatal(err)
	}
	b := spec.Description.Batch
	if b.GPUs != 2 || b.CPUsPerNode != 32 || b.Nodes != 0 || b.Queue != "shared" {
		t.Fatalf("batch directives %+v", b)
	}
	args := agent.SubmitArgs("/d", "key-0001", b, false)
	for _, want := range []string{"--gpus=2", "--ntasks=1", "--cpus-per-task=32", "--mem=128000", "--partition=shared"} {
		if !slices.Contains(args, want) {
			t.Errorf("sbatch args lack %s: %q", want, args)
		}
	}
	if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--nodes") }) {
		t.Errorf("sbatch args name nodes for a one-node glidein: %q", args)
	}
}

// A renewed launch asks for its token file as the job's credential, and
// tells the glidein; only an agent cluster that is not an HTCondor pool
// can renew it.
func TestLaunchRenewedToken(t *testing.T) {
	l := agentLaunch()
	l.RenewedLevels = []string{"READ", "ADVERTISE_STARTD"}
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`+remote_SiteCredential = "` + RenewedTokenFile + `"`, `+remote_SiteCredentialLevels = "READ ADVERTISE_STARTD"`,
		"+remote_SiteCredentialOptional = true", "--renewed-token " + RenewedTokenFile} {
		if !strings.Contains(submit, want) {
			t.Errorf("submit file lacks %s:\n%s", want, submit)
		}
	}
	for _, c := range []struct {
		name string
		edit func(*Launch)
	}{
		{"an HTCondor pool", func(l *Launch) { l.BatchSystem = "htcondor" }},
		{"Tapis", func(l *Launch) { *l = tapisLaunch(); l.RenewedLevels = []string{"READ"} }},
		{"not a level", func(l *Launch) { l.RenewedLevels = []string{"READ\n+X = 1"} }},
	} {
		bad := agentLaunch()
		bad.RenewedLevels = []string{"READ"}
		c.edit(&bad)
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: a renewed token passed", c.name)
		}
	}
	pl := agentLaunch()
	plain, err := pl.SubmitFile()
	if err != nil || strings.Contains(plain, "SiteCredential") || strings.Contains(plain, "--renewed-token") {
		t.Errorf("a launch not renewed: %v\n%s", err, plain)
	}
}
