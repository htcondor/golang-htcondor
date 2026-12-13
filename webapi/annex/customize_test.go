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

// checkRefused checks that c is refused for kind, naming field, with a
// message containing want.
func checkRefused(t *testing.T, kind string, c Customization, field, want string) {
	t.Helper()
	_, err := c.Check(kind)
	var ce *CustomizeError
	if !errors.As(err, &ce) {
		t.Errorf("%+v: want a refusal of %s, got %v", c, field, err)
		return
	}
	if ce.Field != field || !strings.Contains(ce.Msg, want) {
		t.Errorf("%+v: refused %s %q, want %s with %q", c, ce.Field, ce.Msg, field, want)
	}
}

func TestCustomizeJobAttributes(t *testing.T) {
	got, err := (&Customization{JobAttributes: map[string]string{
		" ProjectName ": ` "PATh-Thing" `, "_Pri": "a&&b", "WantFoo": "true", "Big": "{1,2}", //nolint:gocritic // the name's spaces are trimmed
	}}).Check(KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ProjectName": `"PATh-Thing"`, "_Pri": "(a && b)", "WantFoo": "true", "Big": "{1, 2}"}
	if len(got.JobAttributes) != len(want) {
		t.Fatalf("got %v, want %v", got.JobAttributes, want)
	}
	for k, v := range want {
		if got.JobAttributes[k] != v {
			t.Errorf("%s = %q, want %q", k, got.JobAttributes[k], v)
		}
	}

	for name, tc := range map[string]struct {
		attrs map[string]string
		want  string
	}{
		"starts with a digit": {map[string]string{"1abc": "1"}, `"1abc" is not an attribute name`},
		"a dot":               {map[string]string{"MY.Foo": "1"}, "is not an attribute name"},
		"a dash":              {map[string]string{"Project-Name": "1"}, "is not an attribute name"},
		"empty name":          {map[string]string{" ": "1"}, "has no name"},
		"too long":            {map[string]string{strings.Repeat("a", 129): "1"}, "is not an attribute name"},
		"keyword":             {map[string]string{"TRUE": "1"}, "ClassAd keyword"},
		"twice":               {map[string]string{"projectname": `"a"`, "ProjectName": `"b"`}, "are the same attribute"},
		"no value":            {map[string]string{"ProjectName": " "}, "has no value"},
		"bad expression":      {map[string]string{"ProjectName": `"unclosed`}, "is not a ClassAd expression"},
		"two expressions":     {map[string]string{"ProjectName": `1 2`}, "is not a ClassAd expression"},
		"a macro":             {map[string]string{"ProjectName": `"$(Cluster)"`}, "macro"},
		"a newline":           {map[string]string{"ProjectName": "1 +\n2"}, "line break"},
		"a backslash":         {map[string]string{"ProjectName": `"a\qb"`}, "backslash"},
		"value too long":      {map[string]string{"ProjectName": `"` + strings.Repeat("x", 1024) + `"`}, "at most 1024"},
	} {
		t.Run(name, func(t *testing.T) {
			checkRefused(t, KindAgent, Customization{JobAttributes: tc.attrs}, FieldJobAttributes, tc.want)
		})
	}

	many := map[string]string{}
	for i := range MaxJobAttributes + 1 {
		many["A"+strings.Repeat("x", i)] = "1"
	}
	checkRefused(t, KindAgent, Customization{JobAttributes: many}, FieldJobAttributes, "at most 32")
}

// Every attribute the server sets on a glidein is refused, by name and
// in any case, and so are those the batch GAHPs read.
func TestCustomizeRefusesReservedAttributes(t *testing.T) {
	for _, name := range []string{
		"TargetAnnexName", "SiteAnnex", "siteannexname", "SiteAnnexCluster", "SiteAnnexKind", "SiteAnnexRequestId",
		"SiteAnnexTest", "TapisAnnex", "TapisAnnexName", "remote_SiteCluster", "REMOTE_RequestCpus", "remote_Anything",
		"Requirements", "GridResource", "BatchQueue", "BatchProject", "BatchRuntime", "BatchExtraSubmitArgs",
		"TransferInput", "Arguments", "Cmd", "Queue", "RequestMemory", "TapisBaseUrl", "Owner", "ClusterId",
		"JobStatus", "AccountingGroup", "JobPrio",
	} {
		checkRefused(t, KindAgent, Customization{JobAttributes: map[string]string{name: "1"}}, FieldJobAttributes, name+" cannot be set")
	}
	checkRefused(t, KindAgent, Customization{JobAttributes: map[string]string{"BatchExtraSubmitArgs": `"-q x"`}},
		FieldJobAttributes, "the extra batch options")
}

// What each glidein's submit file makes, apart from what submit makes of
// any grid job, is reserved: a user's attribute cannot replace it.
func TestReservedCoversTheSubmitFile(t *testing.T) {
	baseline := map[string]string{}
	for _, ad := range procAds(t, "universe = grid\ngrid_resource = batch site\nexecutable = "+ExecutableName+"\nqueue\n") {
		for _, n := range ad.GetAttributes() {
			e, _ := ad.Lookup(n)
			baseline[strings.ToLower(n)] = e.String()
		}
	}
	full := []Launch{agentLaunch(), tapisLaunch(), ceLaunch()}
	full[2].Customize = Customization{ExecuteConfig: "X = 1\n"}
	full[0].GPUs = 2
	full[0].RequireTarget = true
	full[0].RenewedLevels = []string{"READ", "ADVERTISE_STARTD"}
	full[1].TapisSetupRoot = "/scratch/alice"
	full[0].Customize = Customization{BatchArgs: "--qos=high", ExecuteConfig: "X = 1\n"}
	for _, l := range full {
		submit, err := l.SubmitFile()
		if err != nil {
			t.Fatal(err)
		}
		for _, ad := range procAds(t, submit) {
			for _, n := range ad.GetAttributes() {
				e, _ := ad.Lookup(n)
				if was, ok := baseline[strings.ToLower(n)]; ok && was == e.String() {
					continue
				}
				switch strings.ToLower(n) {
				case "clusterid", "procid", "qdate", "globaljobid":
					continue
				}
				for _, spelled := range []string{n, strings.ToLower(n), strings.ToUpper(n)} {
					if reservedWhy(spelled) == "" {
						t.Errorf("%s glidein: %s = %s is the server's, but a customization may set it as %s", l.Kind, n, e, spelled)
					}
				}
			}
		}
	}
}

func TestCustomizeBatchArgs(t *testing.T) {
	for _, ok := range []string{
		"--qos=high", "--qos high", "-q debug", "-qdebug", "--constraint='a&b' --exclusive",
		"--gres=nvme:1", "--gres-flags=enforce-binding", "--time-min=60", "--mem-bind=local",
		"--cpu-freq=high", "--wait-all-nodes=1", "--reservation=r1 --comment='a b'", "-I", "--cluster-constraint=x",
	} {
		got, err := (&Customization{BatchArgs: " " + ok + " "}).Check(KindAgent)
		if err != nil {
			t.Errorf("%q: %v", ok, err)
		} else if got.BatchArgs != ok {
			t.Errorf("%q came back %q", ok, got.BatchArgs)
		}
	}

	// Each refused family, in each spelling sbatch takes.
	for _, tc := range []struct {
		args, want string
	}{
		{"--partition=debug", "--partition"}, {"--partition debug", "--partition"}, {"-p debug", "-p"}, {"-pdebug", "-p"},
		{"--part=debug", "--partition"},
		{"--account=x", "--account"}, {"--account x", "--account"}, {"-A x", "-A"}, {"-Ax", "-A"},
		{"--time=60", "--time"}, {"--time 60", "--time"}, {"-t 60", "-t"}, {"-t60", "-t"},
		{"--nodes=2", "--nodes"}, {"--nodes 2", "--nodes"}, {"-N 2", "-N"}, {"-N2", "-N"},
		{"--ntasks=4", "--ntasks"}, {"-n 4", "-n"}, {"--cpus-per-task=4", "--cpus-per-task"}, {"--cpus-per-task 4", "--cpus-per-task"},
		{"-c 4", "-c"}, {"-c4", "-c"}, {"--cpus-per-gpu=8", "--cpus-per-gpu"}, {"--ntasks-per-node=1", "--ntasks-per-node"},
		{"--mem=4G", "--mem"}, {"--mem 4G", "--mem"}, {"--mem-per-cpu=2G", "--mem-per-cpu"}, {"--mem-per-gpu 8G", "--mem-per-gpu"},
		{"--gpus=2", "--gpus"}, {"--gpus 2", "--gpus"}, {"-G 2", "-G"}, {"-G2", "-G"}, {"--gres=gpu:a100:2", "--gres"},
		{"--gres gpu:1", "--gres"}, {"--gres=nvme:1,gpu:1", "--gres"}, {"--gpus-per-node=1", "--gpus-per-node"},
		{"--gpus-per-task 1", "--gpus-per-task"}, {"--tres-per-task=gres/gpu:1", "--tres-per-task"},
		{"--job-name=x", "--job-name"}, {"--job-name x", "--job-name"}, {"-J x", "-J"}, {"-Jx", "-J"},
		{"--output=o", "--output"}, {"--output o", "--output"}, {"-o o", "-o"}, {"-oo", "-o"},
		{"--error=e", "--error"}, {"-e e", "-e"}, {"--chdir=/tmp", "--chdir"}, {"--chdir /tmp", "--chdir"}, {"-D /tmp", "-D"},
		{"--array=1-3", "--array"}, {"--array 1-3", "--array"}, {"-a 1-3", "-a"}, {"-a1-3", "-a"},
		{"--wait", "--wait"}, {"-W", "-W"}, {"--clusters=c2", "--clusters"}, {"--clusters c2", "--clusters"}, {"-M c2", "-M"},
		{"--wrap=hostname", "--wrap"}, {"--wrap hostname", "--wrap"}, {"--test-only", "--test-only"},
		{"--quiet", "--quiet"}, {"-Q", "-Q"}, {"--qui", "--quiet"}, {"--hold", "--hold"}, {"-H", "-H"},
		{"--help", "--help"}, {"-h", "-h"}, {"--usage", "--usage"}, {"-u", "-u"}, {"--version", "--version"}, {"-V", "-V"},
		{"-vQ", "-Q"},
		{"--qos=high -vpdebug", "-p"}, {"-kpdebug", "-p"},
	} {
		checkRefused(t, KindAgent, Customization{BatchArgs: tc.args}, FieldBatchArgs, tc.want+" is not allowed")
	}

	for _, tc := range []struct{ args, want string }{
		{"qos=high", "is not an option"},
		{"--qos=$(x)", "macro"},
		{"--comment=\"a b\"", "single quotes"},
		{`--comment=a\`, `have a \`},
		{`--comment='a\b'`, `have a \`},
		{"--qos=high\n--exclusive", "line break"},
		{"--comment=" + strings.Repeat("x", MaxBatchArgs), "at most 1024"},
		{strings.Repeat("--exclusive ", 33), "at most 32"},
	} {
		checkRefused(t, KindAgent, Customization{BatchArgs: tc.args}, FieldBatchArgs, tc.want)
	}
	checkRefused(t, KindTapis, Customization{BatchArgs: "--qos=high"}, FieldBatchArgs, "not supported on TACC's clusters")
	if _, err := (&Customization{BatchArgs: "  "}).Check(KindTapis); err != nil {
		t.Errorf("blank batch options on TACC: %v", err)
	}
}

func TestCustomizeExecuteConfig(t *testing.T) {
	got, err := (&Customization{ExecuteConfig: "STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\r\nProjectName = \"x\"\n\n\n"}).Check(KindTapis)
	if err != nil {
		t.Fatal(err)
	}
	if want := "STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\nProjectName = \"x\"\n"; got.ExecuteConfig != want {
		t.Errorf("config %q, want %q", got.ExecuteConfig, want)
	}
	if got, _ := (&Customization{ExecuteConfig: " \n\t"}).Check(KindAgent); got.ExecuteConfig != "" {
		t.Errorf("blank config kept: %q", got.ExecuteConfig)
	}
	checkRefused(t, KindAgent, Customization{ExecuteConfig: strings.Repeat("# x\n", MaxExecuteConfig/4+1)}, FieldExecuteConfig, "at most 16384")
	checkRefused(t, KindAgent, Customization{ExecuteConfig: "A = 1\x00"}, FieldExecuteConfig, "control character")
}

// A launch's customization reaches its submit file: the attributes as
// +lines, the batch options as BatchExtraSubmitArgs, and the
// configuration as an input file the glidein is told to read.
func TestCustomizedGlideinJobAd(t *testing.T) {
	l := agentLaunch()
	c, err := (&Customization{
		JobAttributes: map[string]string{"ProjectName": `"PATh-Thing"`, "Weight": "2 * 3"},
		BatchArgs:     "--qos=high --constraint='a b'",
		ExecuteConfig: "START = $(START) && ProjectName =?= \"x\"\n",
	}).Check(l.Kind)
	if err != nil {
		t.Fatal(err)
	}
	l.Customize = c
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	ad := procAds(t, submit)[0]
	for name, want := range map[string]string{
		"ProjectName": "PATh-Thing", "BatchExtraSubmitArgs": "--qos=high --constraint='a b'",
		"TransferInput": "idtoken,annex-config", "SiteAnnexName": "anvil-alice",
	} {
		if got := str(t, ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got := num(t, ad, "Weight"); got != 6 {
		t.Errorf("Weight = %d", got)
	}
	if args := argMap(t, str(t, ad, "Arguments")); args["--config"] != ConfigFile {
		t.Errorf("--config = %q, want %s", args["--config"], ConfigFile)
	}
	if !slices.Contains(htcondor.SpoolInputAllowSet(ad), ConfigFile) {
		t.Errorf("%s is not among the inputs the schedd keeps: %v", ConfigFile, htcondor.SpoolInputAllowSet(ad))
	}

	// Without one: nothing of it.
	pl := agentLaunch()
	plain, err := pl.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"batch_extra_submit_args", ConfigFile, "--config"} {
		if strings.Contains(plain, absent) {
			t.Errorf("an uncustomized submit file has %s:\n%s", absent, plain)
		}
	}

	// A customization not as Check leaves it is refused.
	l.Customize = Customization{JobAttributes: map[string]string{"ProjectName": `"$(x)"`}}
	if _, err := l.SubmitFile(); err == nil {
		t.Error("an unchecked customization was written")
	}
	l.Customize = Customization{JobAttributes: map[string]string{"Weight": "2*3"}}
	if _, err := l.SubmitFile(); err == nil {
		t.Error("a customization not in its checked form was written")
	}
	tl := tapisLaunch()
	tl.Customize = Customization{BatchArgs: "--qos=high"}
	if _, err := tl.SubmitFile(); err == nil {
		t.Error("batch options were written for TACC")
	}
}

// The batch options reach sbatch, after the server's own, through the
// site GAHP.
func TestCustomizedBatchArgsReachSbatch(t *testing.T) {
	iwd := t.TempDir()
	for _, f := range []string{ExecutableName, TokenFile, ConfigFile} {
		if err := os.WriteFile(filepath.Join(iwd, f), []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := agentLaunch()
	l.Customize = Customization{BatchArgs: "--qos high --constraint='a b' -q debug"}
	submit, err := l.SubmitFile()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := gahp.Parse(gridmanagerSubmitAd(t, procAds(t, submit)[0], iwd))
	if err != nil {
		t.Fatal(err)
	}
	args := agent.SubmitArgs("/d", "key-0001", spec.Description.Batch, false)
	want := []string{"--qos=high", "--constraint=a b", "-qdebug"}
	i := slices.Index(args, want[0])
	if i < 0 || !slices.Equal(args[i:i+3], want) || slices.Index(args, "--partition=shared") > i {
		t.Errorf("sbatch args %q, want %q after the server's", args, want)
	}
}

// The ClassAd library's form of a value parses back to the same.
func TestCheckedValuesRoundTrip(t *testing.T) {
	for _, v := range []string{`"PATh-Thing"`, `a && b || !c`, `ifThenElse(x > 1, "a", "b")`, `{ "a", 1 }`} {
		got, err := checkAttributeValue("A", v)
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		e, err := classad.ParseExpr(got)
		if err != nil || e.String() != got {
			t.Errorf("%s -> %s does not parse back: %v", v, got, err)
		}
	}
}

// A line ending with a backslash would take the next line with it, so
// no submit file has one.
func TestSubmitFileRefusesATrailingBackslash(t *testing.T) {
	if _, err := joinSubmit([]string{"batch_extra_submit_args = --comment=a\\", "+remote_RequestCpus = 64", ""}); err == nil ||
		!strings.Contains(err.Error(), "ends with a backslash") {
		t.Errorf("a trailing backslash was written: %v", err)
	}
	if out, err := joinSubmit([]string{"a = b\\c", "queue", ""}); err != nil || out != "a = b\\c\nqueue\n" {
		t.Errorf("%q %v", out, err)
	}
	// Check refuses it first; were it not, SubmitFile would.
	l := agentLaunch()
	l.Customize = Customization{BatchArgs: `--comment=a\`}
	if _, err := l.SubmitFile(); err == nil {
		t.Error("a launch with a trailing backslash was written")
	}
}

// Reserved names are reserved however they are spelled.
func TestCustomizeRefusesReservedAttributesInAnyCase(t *testing.T) {
	for _, name := range []string{
		"owner", "OWNER", "clusterid", "CLUSTERID", "jobstatus", "accountinggroup", "jobprio", "qdate", "user",
		"concurrencylimits", "targetannexname", "TARGETANNEXNAME", "requirements", "REQUIREMENTS", "gridresource",
		"batchextrasubmitargs", "siteannexname", "SITEANNEX", "Remote_queue", "tapisbaseurl", "transferinput",
	} {
		checkRefused(t, KindAgent, Customization{JobAttributes: map[string]string{name: "1"}}, FieldJobAttributes, name+" cannot be set")
	}
}
