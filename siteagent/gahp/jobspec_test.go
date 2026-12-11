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

package gahp

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/bbockelm/golang-gahp/blah"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func parseAd(t *testing.T, s string) *classad.ClassAd {
	t.Helper()
	ad, err := classad.Parse(s)
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return ad
}

func writeFile(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// gridmanagerAd is a submit ad as INFNBatchJob::buildSubmitAd writes
// it for the design's example job, in iwd.
func gridmanagerAd(t *testing.T, iwd string, extra string) *classad.ClassAd {
	t.Helper()
	writeFile(t, filepath.Join(iwd, "analyze.sh"), "#!/bin/sh\necho hi\n", 0o755)
	writeFile(t, filepath.Join(iwd, "data.csv"), "a,b\n1,2\n", 0o644)
	return parseAd(t, fmt.Sprintf(`[
		Arguments = "one 'two words' three";
		Environment = "FOO=bar BAZ='x y'";
		Out = "out.txt"; Err = "err.txt";
		TransferInput = "data.csv,https://example.org/ref.fa";
		Iwd = %q; GridResource = "batch site";
		RequestMemory = 2048; BatchProject = "abc123"; BatchRuntime = 3601;
		Queue = "shared"; Cmd = %q; JobDirectory = "home_bl_cm.example.org_9618_ap.example.org_123.4_1764800000";
		gridtype = "site"; SiteCluster = "anvil"; RequestCpus = 4%s
	]`, iwd, filepath.Join(iwd, "analyze.sh"), extra))
}

func TestParseTheDesignsJob(t *testing.T) {
	iwd := t.TempDir()
	s, err := Parse(gridmanagerAd(t, iwd, ""))
	if err != nil {
		t.Fatal(err)
	}
	d := s.Description
	if s.Cluster != "anvil" || s.Iwd != iwd || !s.HaveProcID || s.ClusterID != 123 || s.ProcID != 4 {
		t.Fatalf("spec: %+v", s)
	}
	names := []string{}
	for _, in := range d.Inputs {
		names = append(names, in.Name)
	}
	if !slices.Equal(names, []string{"analyze.sh", "data.csv", "ref.fa"}) {
		t.Fatalf("inputs %v", names)
	}
	if d.Inputs[0].Mode != 0o755 || d.Inputs[2].URL != "https://example.org/ref.fa" || s.InputPaths[2] != "" ||
		s.InputPaths[1] != filepath.Join(iwd, "data.csv") || s.Executable != filepath.Join(iwd, "analyze.sh") {
		t.Fatalf("inputs %+v, paths %v", d.Inputs, s.InputPaths)
	}
	if d.Outputs.Stdout != StdoutName || d.Outputs.Stderr != StderrName || !d.Outputs.NewFiles || len(d.Outputs.Files) != 0 {
		t.Fatalf("outputs %+v", d.Outputs)
	}
	if s.Outputs[StdoutName] != filepath.Join(iwd, "out.txt") || s.Outputs[StderrName] != filepath.Join(iwd, "err.txt") {
		t.Fatalf("output paths %v", s.Outputs)
	}
	want := siteagent.BatchDirectives{Queue: "shared", Project: "abc123", CPUsPerNode: 4, MemoryMB: 2048, WalltimeMinutes: 61}
	if !reflect.DeepEqual(d.Batch, want) {
		t.Fatalf("batch %+v, want %+v", d.Batch, want)
	}
	for _, frag := range []string{`env FOO=bar 'BAZ=x y' ./analyze.sh one 'two words' three </dev/null >_condor_stdout 2>_condor_stderr`,
		"echo \"$rc\" > .htcondor_exit_status", "exit 0\n"} {
		if !strings.Contains(d.Wrapper, frag) {
			t.Fatalf("wrapper lacks %q:\n%s", frag, d.Wrapper)
		}
	}
}

// Every attribute the translation reads, each changing what is sent.
func TestParseAttributes(t *testing.T) { //nolint:gocyclo // one case per attribute
	cases := []struct {
		name  string
		extra string
		check func(t *testing.T, s *Spec)
	}{
		{"nodes and cores", `; HostNumber = 2; NodeNumber = 16`, func(t *testing.T, s *Spec) {
			if s.Description.Batch.Nodes != 2 || s.Description.Batch.CPUsPerNode != 8 {
				t.Fatalf("%+v", s.Description.Batch)
			}
		}},
		{"cores in all, one node", `; NodeNumber = 6; SMPGranularity = 6`, func(t *testing.T, s *Spec) {
			if s.Description.Batch.Nodes != 1 || s.Description.Batch.CPUsPerNode != 6 {
				t.Fatalf("%+v", s.Description.Batch)
			}
		}},
		{"host smp size", `; HostSMPSize = 12`, func(t *testing.T, s *Spec) {
			if s.Description.Batch.CPUsPerNode != 12 {
				t.Fatalf("%+v", s.Description.Batch)
			}
		}},
		{"gpus", `; GPUNumber = 2`, func(t *testing.T, s *Spec) {
			if s.Description.Batch.GPUs != 2 {
				t.Fatalf("%+v", s.Description.Batch)
			}
		}},
		{"gpu model", `; GPUNumber = 2; GPUModel = "a100"`, func(t *testing.T, s *Spec) {
			if b := s.Description.Batch; b.GPUs != 2 || b.GPUType != "a100" {
				t.Fatalf("%+v", b)
			}
		}},
		{"gpu model alone", `; GPUModel = "h100"`, func(t *testing.T, s *Spec) {
			if b := s.Description.Batch; b.GPUs != 1 || b.GPUType != "h100" {
				t.Fatalf("%+v", b)
			}
		}},
		{"whole nodes", `; WholeNodes = true; HostNumber = 2`, func(t *testing.T, s *Spec) {
			if b := s.Description.Batch; !b.WholeNode || b.Nodes != 2 {
				t.Fatalf("%+v", b)
			}
		}},
		{"request gpus", `; RequestGPUs = 3`, func(t *testing.T, s *Spec) {
			if s.Description.Batch.GPUs != 3 {
				t.Fatalf("%+v", s.Description.Batch)
			}
		}},
		{"extra args", `; BatchExtraSubmitArgs = "--qos debug -C gpu --exclusive"`, func(t *testing.T, s *Spec) {
			if !slices.Equal(s.Description.Batch.ExtraArgs, []string{"--qos=debug", "-Cgpu", "--exclusive"}) {
				t.Fatalf("%q", s.Description.Batch.ExtraArgs)
			}
		}},
		{"stdin", `; In = "data.csv"`, func(t *testing.T, s *Spec) {
			i := slices.IndexFunc(s.Description.Inputs, func(in siteagent.InputFile) bool { return in.Name == StdinName })
			if i < 0 || s.InputPaths[i] != filepath.Join(s.Iwd, "data.csv") || !strings.Contains(s.Description.Wrapper, "<_condor_stdin") {
				t.Fatalf("%+v", s.Description.Inputs)
			}
		}},
		{"merged stdout and stderr", `; Err = "out.txt"`, func(t *testing.T, s *Spec) {
			if s.Description.Outputs.Stderr != "" || !strings.Contains(s.Description.Wrapper, ">_condor_stdout 2>&1") {
				t.Fatalf("%+v\n%s", s.Description.Outputs, s.Description.Wrapper)
			}
		}},
		{"executable on the cluster", `; StageCmd = false; Cmd = "/usr/bin/env"`, func(t *testing.T, s *Spec) {
			if s.Executable != "" || s.Description.Inputs[0].Name == "analyze.sh" || !strings.Contains(s.Description.Wrapper, " /usr/bin/env one") {
				t.Fatalf("%+v\n%s", s.Description.Inputs, s.Description.Wrapper)
			}
		}},
		{"V1 arguments and environment", `; Arguments = undefined; Args = "a b"; Environment = undefined; Env = "X=1;Y=2"`, func(t *testing.T, s *Spec) {
			if !strings.Contains(s.Description.Wrapper, "env X=1 Y=2 ./analyze.sh a b <") {
				t.Fatalf("%s", s.Description.Wrapper)
			}
		}},
		{"transfer output with remaps", `; TransferOutput = "res/a.dat,b.dat"; TransferOutputRemaps = "a.dat = results/A.dat; b.dat=B.dat"`,
			func(t *testing.T, s *Spec) {
				d := s.Description.Outputs
				if d.NewFiles || !slices.Equal(d.Files, []string{"res/a.dat", "b.dat"}) ||
					s.Outputs["res/a.dat"] != filepath.Join(s.Iwd, "results/A.dat") || s.Outputs["b.dat"] != filepath.Join(s.Iwd, "B.dat") {
					t.Fatalf("%+v %v", d, s.Outputs)
				}
			}},
		{"transfer output, basename only", `; TransferOutput = "deep/dir/c.dat"`, func(t *testing.T, s *Spec) {
			if s.Outputs["deep/dir/c.dat"] != filepath.Join(s.Iwd, "c.dat") {
				t.Fatalf("%v", s.Outputs)
			}
		}},
		{"empty transfer output", `; TransferOutput = ""`, func(t *testing.T, s *Spec) {
			if s.Description.Outputs.NewFiles || len(s.Description.Outputs.Files) != 0 {
				t.Fatalf("%+v", s.Description.Outputs)
			}
		}},
		{"no queue or project", `; Queue = undefined; BatchProject = undefined; BatchRuntime = undefined; RequestMemory = undefined`,
			func(t *testing.T, s *Spec) {
				b := s.Description.Batch
				if b.Queue != "" || b.Project != "" || b.WalltimeMinutes != 0 || b.MemoryMB != 0 {
					t.Fatalf("%+v", b)
				}
			}},
		{"no job directory", `; JobDirectory = undefined`, func(t *testing.T, s *Spec) {
			if s.HaveProcID {
				t.Fatalf("%+v", s)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			iwd := t.TempDir()
			s, err := Parse(gridmanagerAd(t, iwd, c.extra))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Description.Batch.Validate(); err != nil {
				t.Fatal(err)
			}
			c.check(t, s)
		})
	}
}

// RequestCpus, the cluster and the queue reach the GAHP through
// CERequirements when a CE route sets them there.
func TestParseCERequirementsFallback(t *testing.T) {
	iwd := t.TempDir()
	writeFile(t, filepath.Join(iwd, "x.sh"), "#!/bin/sh\n", 0o755)
	ad := parseAd(t, fmt.Sprintf(`[Cmd = %q; Iwd = %q; gridtype = "site";
		CERequirements = RequestCpus == 8 && SiteCluster == "bridges" && Queue == "RM-shared" && RequestMemory == 4000 && BatchRuntime == 120]`,
		filepath.Join(iwd, "x.sh"), iwd))
	s, err := Parse(ad)
	if err != nil {
		t.Fatal(err)
	}
	b := s.Description.Batch
	if s.Cluster != "bridges" || b.CPUsPerNode != 8 || b.Queue != "RM-shared" || b.MemoryMB != 4000 || b.WalltimeMinutes != 2 {
		t.Fatalf("%s %+v", s.Cluster, b)
	}
	// The submit ad's own attribute wins.
	ad.InsertAttrString("SiteCluster", "anvil")
	if s, err = Parse(ad); err != nil || s.Cluster != "anvil" {
		t.Fatalf("%v %+v", err, s)
	}
}

func TestParseRefuses(t *testing.T) {
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "secret"), "x", 0o600)
	cases := []struct{ name, extra, want string }{
		{"no cluster", `; SiteCluster = undefined`, "+remote_SiteCluster"},
		{"bad cluster", `; SiteCluster = "Not A Cluster"`, "not a cluster name"},
		{"input outside the iwd", fmt.Sprintf(`; TransferInput = %q`, filepath.Join(outside, "secret")), "outside the job's directory"},
		{"input dot-dot", `; TransferInput = "../x"`, ""},
		{"output outside the iwd", fmt.Sprintf(`; Out = %q`, filepath.Join(outside, "out")), "outside the job's directory"},
		{"remap outside the iwd", `; TransferOutput = "a"; TransferOutputRemaps = "a = ../a"`, "outside the job's directory"},
		{"remap to a URL", `; TransferOutput = "a"; TransferOutputRemaps = "a = https://x.org/a"`, "URL"},
		{"output path leaves", `; TransferOutput = "../a"`, "leaves the job's directory"},
		{"reserved output name", `; TransferOutput = ".htcondor_exit_status"`, "reserved"},
		{"ftp input", `; TransferInput = "ftp://x.org/a"`, "http or https"},
		{"url without a name", `; TransferInput = "https://x.org/"`, "file name"},
		{"bad extra args", `; BatchExtraSubmitArgs = "notanoption"`, "is not an option"},
		{"bad gpu model", `; GPUNumber = 1; GPUModel = "a100:2"`, "gpu_type"},
		{"extra args to another cluster", `; BatchExtraSubmitArgs = "--qos debug -M other"`, "-M/--clusters is not allowed"},
		{"extra args, long cluster", `; BatchExtraSubmitArgs = "--clusters other"`, "-M/--clusters is not allowed"},
		{"extra args, array", `; BatchExtraSubmitArgs = "--array=1-4"`, "-a/--array is not allowed"},
		{"extra args, output", `; BatchExtraSubmitArgs = "-o /tmp/x"`, "-o/--output is not allowed"},
		{"extra args, job name", `; BatchExtraSubmitArgs = "-J mine"`, "-J/--job-name is not allowed"},
		{"extra args, quiet", `; BatchExtraSubmitArgs = "--qos debug -Q"`, "-Q/--quiet is not allowed"},
		{"relative cmd off the cluster", `; StageCmd = false; Cmd = "bin/x"`, "absolute path"},
		{"missing input", `; TransferInput = "nope.txt"`, "nope.txt"},
		{"no iwd", `; Iwd = undefined`, "absolute Iwd"},
		{"no cmd", `; Cmd = undefined`, "Cmd"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			iwd := t.TempDir()
			_, err := Parse(gridmanagerAd(t, iwd, c.extra))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
		})
	}
}

func TestParseDirectories(t *testing.T) {
	iwd := t.TempDir()
	writeFile(t, filepath.Join(iwd, "in", "a.txt"), "a", 0o644)
	writeFile(t, filepath.Join(iwd, "in", "sub", "b.txt"), "b", 0o600)
	writeFile(t, filepath.Join(iwd, "flat", "c.txt"), "c", 0o644)
	s, err := Parse(gridmanagerAd(t, iwd, `; TransferInput = "in, flat/"`))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, in := range s.Description.Inputs {
		names = append(names, in.Name)
	}
	if !slices.Equal(names, []string{"analyze.sh", "in/a.txt", "in/sub/b.txt", "c.txt"}) {
		t.Fatalf("%v", names)
	}
}

func TestExtraArgs(t *testing.T) {
	got, err := ExtraArgs("--qos=debug --mail-type END -A abc")
	if err != nil || !slices.Equal(got, []string{"--qos=debug", "--mail-type=END", "-Aabc"}) {
		t.Fatalf("%q %v", got, err)
	}
	for _, bad := range []string{"x", "--a b c", "-"} {
		if _, err := ExtraArgs(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

// batch_extra_submit_args is sbatch options when it starts with -, and
// HTCondor submit lines when it is name = value lines.
func TestExtraSubmit(t *testing.T) {
	args, lines, err := ExtraSubmit("--qos=debug -A abc")
	if err != nil || lines != nil || !slices.Equal(args, []string{"--qos=debug", "-Aabc"}) {
		t.Fatalf("sbatch: %q %q %v", args, lines, err)
	}
	args, lines, err = ExtraSubmit(`+ProjectName = "chtc"\naccounting_group = group_physics`)
	if err != nil || args != nil || !slices.Equal(lines, []string{`+ProjectName = "chtc"`, "accounting_group = group_physics"}) {
		t.Fatalf("submit lines: %q %q %v", args, lines, err)
	}
	if _, _, err := ExtraSubmit("executable = /bin/sh"); err == nil || !strings.Contains(err.Error(), "the agent sets it") {
		t.Fatalf("refused line: %v", err)
	}
	// Quoted options are options.
	args, lines, err = ExtraSubmit(`'--comment=hello world' --qos=debug`)
	if err != nil || lines != nil || !slices.Equal(args, []string{"--comment=hello world", "--qos=debug"}) {
		t.Fatalf("quoted: %q %q %v", args, lines, err)
	}
	if _, _, err := ExtraSubmit("x"); err == nil {
		t.Fatal("a word that is neither was accepted")
	}
	if args, lines, err := ExtraSubmit("  "); err != nil || args != nil || lines != nil {
		t.Fatalf("empty: %q %q %v", args, lines, err)
	}
}

// The wrapper, run as Slurm runs a batch script -- a copy in a spool
// directory, in the --chdir directory: arguments, environment and
// redirections reach the job intact, and its exit code is kept where the
// agent looks for it.
func TestWrapperRuns(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "job.sh"), "#!/bin/sh\nprintf '%s|' \"$@\"\necho \"$WEIRD-$PLAIN\"\ncat\necho err >&2\nexit 7\n", 0o644)
	writeFile(t, filepath.Join(dir, StdinName), "from stdin\n", 0o644)
	args := []string{"a b", "it's", "$HOME", "*", ""}
	env := []blah.EnvVar{{Name: "WEIRD", Value: "x'y \"z\""}, {Name: "PLAIN", Value: "p"}}
	w, err := Wrapper("./job.sh", args, env, StdinName, StdoutName, StderrName)
	if err != nil {
		t.Fatal(err)
	}
	spooled := filepath.Join(t.TempDir(), "slurm_script")
	writeFile(t, spooled, w, 0o755)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", spooled) //nolint:gosec // the test's own script
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("wrapper: %v\n%s", err, out)
	}
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n)) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := read(StdoutName); got != "a b|it's|$HOME|*||x'y \"z\"-p\nfrom stdin\n" {
		t.Fatalf("stdout %q", got)
	}
	if got := read(StderrName); got != "err\n" {
		t.Fatalf("stderr %q", got)
	}
	if got := strings.TrimSpace(read(siteagent.ExitStatusName)); got != strconv.Itoa(7) {
		t.Fatalf("exit status %q", got)
	}
	if _, err := Wrapper("./x", nil, []blah.EnvVar{{Name: "A=B", Value: "1"}}, devNull, devNull, devNull); err == nil {
		t.Fatal("a bad variable name was accepted")
	}
}

// A job's PATH comes before the node's, so the job finds its own
// commands first and the node's after; an empty one changes nothing.
func TestWrapperMergesPath(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "job.sh"), "#!/bin/sh\nprintf '%s\\n' \"$PATH\"\necho found | cat\n", 0o755)
	run := func(env []blah.EnvVar) string {
		t.Helper()
		w, err := Wrapper("./job.sh", nil, env, devNull, StdoutName, StderrName)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "w.sh"), w, 0o755)
		cmd := exec.CommandContext(t.Context(), "/bin/sh", filepath.Join(dir, "w.sh")) //nolint:gosec // the test's own script
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("wrapper: %v\n%s\n%s", err, out, w)
		}
		b, err := os.ReadFile(filepath.Join(dir, StdoutName)) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if got := run([]blah.EnvVar{{Name: "PATH", Value: "/job's bin:/opt/x"}, {Name: "A", Value: "1"}}); got != "/job's bin:/opt/x:/usr/bin:/bin\nfound\n" {
		t.Fatalf("with the job's PATH: %q", got)
	}
	if got := run([]blah.EnvVar{{Name: "PATH", Value: ""}}); got != "/usr/bin:/bin\nfound\n" {
		t.Fatalf("with an empty PATH: %q", got)
	}
	w, err := Wrapper("./job.sh", nil, []blah.EnvVar{{Name: "PATH", Value: "/job/bin"}}, devNull, devNull, devNull)
	if err != nil || !strings.Contains(w, `env PATH=/job/bin"${PATH:+:$PATH}" ./job.sh`) {
		t.Fatalf("%v\n%s", err, w)
	}
}

func TestParseSiteServer(t *testing.T) {
	for extra, want := range map[string]string{
		"":                  "",
		`; SiteServer = ""`: "",
		`; SiteServer = " https://ap.example.org "`: "https://ap.example.org",
	} {
		s, err := Parse(gridmanagerAd(t, t.TempDir(), extra))
		if err != nil || s.Server != want {
			t.Errorf("%q: %+v %v, want %q", extra, s, err, want)
		}
	}
	for _, extra := range []string{`; SiteServer = 8443`, `; SiteServer = NoSuchAttribute`, `; SiteServer = true`} {
		_, err := Parse(gridmanagerAd(t, t.TempDir(), extra))
		var be *blah.Error
		if err == nil || !errors.As(err, &be) || be.Code != 1 || !strings.Contains(err.Error(), "SiteServer is not a string") {
			t.Errorf("%q: %v", extra, err)
		}
	}
}

// SiteCredential and SiteCredentialLevels ask for the job's credential:
// both, or neither.
func TestParseSiteCredential(t *testing.T) {
	s, err := Parse(gridmanagerAd(t, t.TempDir(), ""))
	if err != nil || s.Description.Credential != nil {
		t.Fatalf("none asked: %+v %v", s.Description.Credential, err)
	}
	s, err = Parse(gridmanagerAd(t, t.TempDir(), `; SiteCredential = " ap.token "; SiteCredentialLevels = "read, ADVERTISE_STARTD READ"`))
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Description.Credential; c == nil || c.Name != "ap.token" || !slices.Equal(c.Levels, []string{"READ", "ADVERTISE_STARTD"}) ||
		c.Optional {
		t.Fatalf("credential %+v", c)
	}
	s, err = Parse(gridmanagerAd(t, t.TempDir(), `; SiteCredential = "ap.token"; SiteCredentialLevels = "READ"; SiteCredentialOptional = true`))
	if err != nil || s.Description.Credential == nil || !s.Description.Credential.Optional {
		t.Fatalf("optional: %+v %v", s.Description.Credential, err)
	}
	for extra, want := range map[string]string{ //nolint:gosec // G101: job attributes and error text
		`; SiteCredential = "ap.token"`:                                                                "needs SiteCredentialLevels",
		`; SiteCredentialLevels = "READ"`:                                                              "not a file name",
		`; SiteCredential = 3; SiteCredentialLevels = "READ"`:                                          "not a file name",
		`; SiteCredential = "a/b"; SiteCredentialLevels = "READ"`:                                      "top of the job's directory",
		`; SiteCredential = "_condor_stdout"; SiteCredentialLevels = "READ"`:                           "also an output",
		`; SiteCredential = "ap.token"; SiteCredentialLevels = "READ!"`:                                "not an HTCondor authorization level",
		`; SiteCredential = "ap.token"; SiteCredentialLevels = "READ"; SiteCredentialOptional = "yes"`: "not true or false",
	} {
		_, err := Parse(gridmanagerAd(t, t.TempDir(), extra))
		var be *blah.Error
		if err == nil || !errors.As(err, &be) || be.Code != 1 || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", extra, err, want)
		}
	}
}
