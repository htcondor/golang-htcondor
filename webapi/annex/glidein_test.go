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

//go:build unix

package annex

// These tests check glidein.sh without starting HTCondor. They are
// tapis-gahp's (annex/glidein_test.go), with the glidein run from a
// copy of the embedded script, so what is tested is what is served.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// script is the embedded glidein, written to a file of its own.
func script(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "glidein.sh")
	if err := os.WriteFile(p, Glidein, 0o700); err != nil { //nolint:gosec // a script the test runs
		t.Fatal(err)
	}
	return p
}

func TestGlideinSyntax(t *testing.T) {
	if !bytes.Equal(Glidein, mustRead(t, "glidein.sh")) {
		t.Fatal("the embedded glidein is not glidein.sh")
	}
	if out, err := exec.CommandContext(t.Context(), "bash", "-n", script(t)).CombinedOutput(); err != nil { //nolint:gosec // the test runs the glidein and HTCondor's tools
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Log("shellcheck not found; skipping it")
		return
	}
	if out, err := exec.CommandContext(t.Context(), "shellcheck", "glidein.sh").CombinedOutput(); err != nil { //nolint:gosec // the test runs the glidein and HTCondor's tools
		t.Fatalf("shellcheck: %v\n%s", err, out)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A glidein that stops before HTCondor still leaves its declared
// output, so a batch GAHP completes it with the error in glidein.err
// rather than holding it for a missing file.
func TestGlideinFailureLeavesItsOutput(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "bash", script(t), "--schedd", "ap", "--pool", "cm", "--owner", "alice", //nolint:gosec // the test runs the glidein and HTCondor's tools
		"--token", filepath.Join(dir, "none"))
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), " ERROR: no IDTOKEN in ") {
		t.Fatalf("want the token refused: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "glidein-logs.tar.gz")); err != nil {
		t.Errorf("no glidein-logs.tar.gz after an early failure: %v", err)
	}
}

// dryRun runs glidein.sh --dry-run with args and env, and returns the
// configuration directory.
func dryRun(t *testing.T, env []string, args ...string) (string, string, error) {
	t.Helper()
	dir := t.TempDir()
	tok := filepath.Join(dir, "idtoken")
	if err := os.WriteFile(tok, []byte("header.payload.signature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{script(t), "--token", tok, "--dry-run", out, //nolint:gosec // the test runs the glidein and HTCondor's tools
		"--tarball-url", "https://example.org/condor.tar.gz"}, args...)...)
	// No SLURM_* from the environment running the test.
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}, env...)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	return out, b.String(), err
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p) //nolint:gosec // a file the test wrote
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGlideinDryRun(t *testing.T) {
	end := time.Now().Add(2 * time.Hour).Unix()
	out, log, err := dryRun(t, []string{"SLURM_JOB_END_TIME=" + strconv.FormatInt(end, 10), "SLURM_CPUS_ON_NODE=1", "SLURM_JOB_ID=1234"},
		"--schedd", "ap.example.edu", "--pool", "cm.example.edu:9618", "--owner", "alice", "--idle", "600")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	base := read(t, filepath.Join(out, "config.d", "00-annex-glidein-base"))
	inst := read(t, filepath.Join(out, "config.d", "20-annex-glidein-instance"))
	node := read(t, filepath.Join(out, "config.d", "30-annex-node"))
	for _, want := range []string{
		"STARTD_DIRECT_ATTACH_SCHEDD_NAME = $(ANNEX_GLIDEIN_SCHEDD_NAME)",
		"STARTD_DIRECT_ATTACH_SCHEDD_POOL = $(ANNEX_GLIDEIN_COLLECTOR)",
		"CCB_ADDRESS = $(ANNEX_GLIDEIN_CCB)",
		"MASTER.COLLECTOR_HOST =\n",
		"SEC_CLIENT_AUTHENTICATION_METHODS = IDTOKENS",
		"SEC_TOKEN_DIRECTORY = $(LOCAL_DIR)/tokens.d",
		`START = $(START) && stringListMember( Owner, "$(ANNEX_GLIDEIN_OWNERS)" )`,
		"STARTD_NOCLAIM_SHUTDOWN = $(ANNEX_GLIDEIN_IDLE)",
	} {
		if !strings.Contains(base, want) {
			t.Errorf("00-annex-glidein-base lacks %q", want)
		}
	}
	for _, want := range []string{
		"ANNEX_GLIDEIN_COLLECTOR = cm.example.edu:9618", "ANNEX_GLIDEIN_CCB = cm.example.edu:9618",
		"ANNEX_GLIDEIN_OWNERS = alice", "ANNEX_GLIDEIN_SCHEDD_NAME = ap.example.edu",
		"ANNEX_GLIDEIN_JOB_NAME = tapis-alice", "ANNEX_GLIDEIN_REQUEST_ID = 1234", "ANNEX_GLIDEIN_IDLE = 600",
		"ANNEX_GLIDEIN_TARGET = (TARGET.TargetAnnexName =?= undefined || MY.AnnexName == TARGET.TargetAnnexName)",
	} {
		if !strings.Contains(inst, want+"\n") {
			t.Errorf("20-annex-glidein-instance lacks %q:\n%s", want, inst)
		}
	}
	stop := end - 300
	for _, want := range []string{fmt.Sprintf("MASTER.DAEMON_SHUTDOWN_FAST = time() > %d", stop), fmt.Sprintf("DaemonStopTime = %d", stop)} {
		if !strings.Contains(node, want+"\n") {
			t.Errorf("30-annex-node lacks %q:\n%s", want, node)
		}
	}
	// The whole node: Slurm's one core (what Tapis asks for) is not the
	// node's size, so HTCondor counts the cores.
	if strings.Contains(node, "NUM_CPUS") {
		t.Errorf("30-annex-node limits the cores:\n%s", node)
	}
	tokPath := filepath.Join(out, "tokens.d", "ap.idtoken")
	st, err := os.Stat(tokPath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token %v %v", st, err)
	}
	if read(t, tokPath) != "header.payload.signature\n" {
		t.Error("the token was not copied intact")
	}
	if !strings.Contains(log, "https://example.org/condor.tar.gz") {
		t.Errorf("log: %s", log)
	}
	checkWithCondor(t, out)
}

// checkWithCondor reads the configuration with condor_config_val, when
// HTCondor is installed.
func checkWithCondor(t *testing.T, dir string) {
	t.Helper()
	ccv, err := exec.LookPath("condor_config_val")
	if err != nil {
		t.Log("condor_config_val not found; not parsing the configuration with HTCondor")
		return
	}
	cfg := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(cfg, []byte("LOCAL_DIR = "+dir+"\nLOCAL_CONFIG_DIR = "+dir+"/config.d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), ccv, args...) //nolint:gosec // the test runs the glidein and HTCondor's tools
		cmd.Env = []string{"CONDOR_CONFIG=" + cfg, "PATH=" + os.Getenv("PATH")}
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"STARTD_DIRECT_ATTACH_SCHEDD_NAME"}, "ap.example.edu"},
		{[]string{"-subsystem", "startd", "COLLECTOR_HOST"}, "cm.example.edu:9618"},
		{[]string{"-subsystem", "startd", "START"}, `stringListMember( Owner, "alice" )`},
		{[]string{"-subsystem", "master", "COLLECTOR_HOST"}, "Not defined"},
		{[]string{"-subsystem", "master", "DAEMON_SHUTDOWN_FAST"}, "time() > "},
		{[]string{"SEC_DEFAULT_AUTHENTICATION_METHODS"}, "IDTOKENS"},
	} {
		if got := get(c.args...); !strings.Contains(got, c.want) {
			t.Errorf("condor_config_val %v = %q, want %q", c.args, got, c.want)
		}
	}
}

// A node with NVIDIA devices offers its GPUs; others do not look.
func TestGlideinGPUs(t *testing.T) {
	devs := t.TempDir()
	glob := "TAPIS_ANNEX_NVIDIA_DEVICES=" + filepath.Join(devs, "nvidia[0-9]*")
	args := []string{"--schedd", "ap", "--pool", "cm", "--owner", "alice"}
	for _, f := range []string{"nvidiactl", "nvidia-uvm"} { // not GPUs
		if err := os.WriteFile(filepath.Join(devs, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, log, err := dryRun(t, []string{glob}, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if node := read(t, filepath.Join(out, "config.d", "30-annex-node")); strings.Contains(node, "GPUs") {
		t.Errorf("no GPU, but:\n%s", node)
	}

	if err := os.WriteFile(filepath.Join(devs, "nvidia0"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, log, err = dryRun(t, []string{glob}, args...)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if node := read(t, filepath.Join(out, "config.d", "30-annex-node")); !strings.Contains(node, "use feature:GPUs\n") {
		t.Errorf("a GPU, but:\n%s", node)
	}
	if ccv, err := exec.LookPath("condor_config_val"); err == nil {
		cfg := filepath.Join(out, "condor_config")
		if err := os.WriteFile(cfg, []byte("LOCAL_DIR = "+out+"\nLOCAL_CONFIG_DIR = "+out+"/config.d\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), ccv, "-subsystem", "startd", "MACHINE_RESOURCE_INVENTORY_GPUs") //nolint:gosec // the test runs the glidein and HTCondor's tools
		cmd.Env = []string{"CONDOR_CONFIG=" + cfg, "PATH=" + os.Getenv("PATH")}
		got, _ := cmd.CombinedOutput()
		if !strings.Contains(string(got), "condor_gpu_discovery") {
			t.Errorf("HTCondor reads no GPU discovery from it: %s", got)
		}
	}
}

// Given --gpus, the batch system chose the GPUs: the glidein offers
// them (HTCondor's discovery keeps to CUDA_VISIBLE_DEVICES) whatever the
// device files say, and with --gpus 0 offers none, even on a node that
// has some.
func TestGlideinGPUsFromTheBatchSystem(t *testing.T) {
	devs := t.TempDir()
	glob := "TAPIS_ANNEX_NVIDIA_DEVICES=" + filepath.Join(devs, "nvidia[0-9]*")
	args := []string{"--schedd", "ap", "--pool", "cm", "--owner", "alice"}
	node := func(env []string, extra ...string) string {
		t.Helper()
		out, log, err := dryRun(t, env, append(append([]string(nil), args...), extra...)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, log)
		}
		return read(t, filepath.Join(out, "config.d", "30-annex-node"))
	}
	// No device files (an AMD node, or devices elsewhere): still offered.
	if n := node([]string{glob, "CUDA_VISIBLE_DEVICES=0,1"}, "--gpus", "2"); !strings.Contains(n, "use feature:GPUs\n") {
		t.Errorf("--gpus 2, but:\n%s", n)
	}
	if err := os.WriteFile(filepath.Join(devs, "nvidia0"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n := node([]string{glob}, "--gpus", "0"); strings.Contains(n, "GPUs") {
		t.Errorf("--gpus 0 on a node with a GPU, but:\n%s", n)
	}
	if _, log, err := dryRun(t, []string{glob}, append(append([]string(nil), args...), "--gpus", "two")...); err == nil {
		t.Errorf("--gpus two accepted\n%s", log)
	}
}

func TestGlideinOptions(t *testing.T) {
	out, log, err := dryRun(t, nil, "--schedd", "ap", "--pool", "cm", "--ccb", "annex-cm:9619", "--owner", "bob",
		"--annex-name", "my-annex", "--require-target", "--lifetime", "3600", "--cpus", "8", "--memory", "16000")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	inst := read(t, filepath.Join(out, "config.d", "20-annex-glidein-instance"))
	for _, want := range []string{"ANNEX_GLIDEIN_CCB = annex-cm:9619", "ANNEX_GLIDEIN_COLLECTOR = cm", "ANNEX_GLIDEIN_JOB_NAME = my-annex",
		"ANNEX_GLIDEIN_TARGET = MY.AnnexName == TARGET.TargetAnnexName"} {
		if !strings.Contains(inst, want+"\n") {
			t.Errorf("lacks %q:\n%s", want, inst)
		}
	}
	node := read(t, filepath.Join(out, "config.d", "30-annex-node"))
	for _, want := range []string{"NUM_CPUS = 8", "MEMORY = 16000", "MASTER.DAEMON_SHUTDOWN_FAST = time() > "} {
		if !strings.Contains(node, want) {
			t.Errorf("lacks %q:\n%s", want, node)
		}
	}
}

func TestGlideinRefuses(t *testing.T) {
	good := []string{"--schedd", "ap", "--pool", "cm", "--owner", "alice"}
	with := func(k, v string) []string {
		args := append([]string(nil), good...)
		for i := 0; i < len(args); i += 2 {
			if args[i] == k {
				args[i+1] = v
				return args
			}
		}
		return append(args, k, v)
	}
	for name, args := range map[string][]string{
		"no schedd":       good[2:],
		"quote in owner":  with("--owner", `al"ice`),
		"space in pool":   with("--pool", "cm example"),
		"macro in schedd": with("--schedd", "$(FOO)"),
		"bad idle":        with("--idle", "ten"),
		"unknown option":  with("--frobnicate", "1"),
		"ends too soon":   with("--lifetime", "200"),
		"missing value":   append(append([]string(nil), good...), "--cpus"),
	} {
		if _, log, err := dryRun(t, nil, args...); err == nil {
			t.Errorf("%s: accepted\n%s", name, log)
		}
	}
	// No token.
	cmd := exec.CommandContext(t.Context(), "bash", script(t), "--schedd", "ap", "--pool", "cm", "--owner", "alice", //nolint:gosec // the test runs the glidein and HTCondor's tools
		"--token", filepath.Join(t.TempDir(), "none"), "--dry-run", t.TempDir())
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "no IDTOKEN") {
		t.Errorf("missing token: %v %s", err, out)
	}
}

// The default tarball is checked against the release's sha256sum.txt,
// which names the versioned file the unversioned URL is an alias of.
func TestGlideinTarballChecksum(t *testing.T) {
	for _, tool := range []string{"curl", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	// A tarball that passes the check and then fails, as it holds no
	// condor-* directory: what follows the check is not under test.
	tarball := tarGz(t, map[string]string{"empty/": ""})
	sum := sha256.Sum256(tarball)
	good := hex.EncodeToString(sum[:])
	const alias = "condor-x86_64_AlmaLinux9-stripped.tar.gz"

	for _, c := range []struct {
		name, sums, want string
	}{
		{"versioned name", "0000  condor-25.15.15-aarch64_AlmaLinux9-stripped.tar.gz\n" + good + "  condor-25.15.15-x86_64_AlmaLinux9-stripped.tar.gz\n", "holds no condor-* directory"},
		{"binary-mode name", good + " *" + alias + "\n", "holds no condor-* directory"},
		{"wrong sum", strings.Repeat("0", 64) + "  condor-25.15.15-x86_64_AlmaLinux9-stripped.tar.gz\n", "does not match its published SHA-256"},
		{"other platform only", good + "  condor-25.15.15-x86_64_AlmaLinux10-stripped.tar.gz\n", "lists no checksum for " + alias},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/sha256sum.txt":
					_, _ = fmt.Fprint(w, c.sums)
				case "/" + alias:
					_, _ = w.Write(tarball)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			dir := t.TempDir()
			tok := filepath.Join(dir, "idtoken")
			if err := os.WriteFile(tok, []byte("header.payload.signature\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "bash", script(t), "--token", tok, "--schedd", "ap.example.edu", "--pool", "cm.example.edu", //nolint:gosec // the test runs the glidein and HTCondor's tools
				"--owner", "alice", "--tarball-url", srv.URL+"/"+alias)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir,
				"TAPIS_ANNEX_TARBALL_BASE=" + srv.URL + "/", "TAPIS_ANNEX_CACHE=" + filepath.Join(dir, "cache")}
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), c.want) {
				t.Errorf("want a failure saying %q; got %v:\n%s", c.want, err, out)
			}
		})
	}
}

// tarGz is a gzipped tar of files: a name ending in / is a directory, a
// name under bin/ or sbin/ is executable.
func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		h := &tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}
		switch {
		case strings.HasSuffix(n, "/"):
			h.Typeflag, h.Mode, h.Size = tar.TypeDir, 0o755, 0
		case strings.Contains(n, "/bin/") || strings.Contains(n, "/sbin/"):
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[n])); err != nil && h.Size > 0 {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The whole glidein, as the app launches it (--token idtoken, relative to
// the job's directory), with a stand-in HTCondor: the token reaches the
// configuration HTCondor runs from, and the glidein exits with the
// master's status.
// runGlidein runs glidein.sh with a fake HTCondor whose master is
// master, with args after the usual ones, in a job directory holding
// token as idtoken. It returns the output, and the job directory and
// SEEN directory the master can write to.
func runGlidein(t *testing.T, master, token string, env []string, args ...string) (out []byte, job, seen string) {
	t.Helper()
	for _, tool := range []string{"curl", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	dir := t.TempDir()
	seen = filepath.Join(dir, "seen")
	tarball := tarGz(t, map[string]string{
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/":     "",
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/bin/": "",
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/bin/make-personal-from-tarball": "#!/bin/sh\n" +
			"mkdir -p local/config.d local/tokens.d && echo personal > local/config.d/00-personal-condor\n",
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/sbin/":              "",
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/sbin/condor_master": master,
		"condor-25.15.15-x86_64_AlmaLinux9-stripped/condor.sh":          "PATH=$PWD/sbin:$PATH; export PATH\n",
	})
	sum := sha256.Sum256(tarball)
	const alias = "condor-x86_64_AlmaLinux9-stripped.tar.gz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sha256sum.txt":
			_, _ = fmt.Fprintf(w, "%s  condor-25.15.15-x86_64_AlmaLinux9-stripped.tar.gz\n", hex.EncodeToString(sum[:]))
		case "/" + alias:
			_, _ = w.Write(tarball)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	job = filepath.Join(dir, "job")
	if err := os.MkdirAll(job, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(job, "idtoken"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	all := append([]string{script(t), "--token", "idtoken", "--schedd", "ap.example.edu", "--pool", "cm.example.edu",
		"--owner", "alice", "--tarball-url", srv.URL + "/" + alias}, args...)
	cmd := exec.CommandContext(t.Context(), "bash", all...) //nolint:gosec // the test runs the glidein and HTCondor's tools
	cmd.Dir = job
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "SEEN=" + seen, "JOB=" + job,
		"TAPIS_ANNEX_TARBALL_BASE=" + srv.URL + "/", "TAPIS_ANNEX_CACHE=" + filepath.Join(dir, "cache")}, env...)
	// A process left behind holding the glidein's output open fails the
	// test rather than hanging it.
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("glidein.sh exited but left a process holding its output open:\n%s", out)
	}
	if err != nil {
		t.Fatalf("glidein.sh: %v\n%s", err, out)
	}
	return out, job, seen
}

func TestGlideinRunsHTCondor(t *testing.T) {
	const token = "header.payload.signature\n"
	// The master records what it was given and exits as told.
	out, job, seen := runGlidein(t, "#!/bin/sh\n"+
		"mkdir -p \"$SEEN\" && cp local/tokens.d/ap.idtoken \"$SEEN/token\" && ls local/config.d > \"$SEEN/config\" && exit 99\n",
		token, nil, "--lifetime", "3600")
	if got := read(t, filepath.Join(seen, "token")); got != token {
		t.Errorf("the master's token is %q, want %q", got, token)
	}
	config := read(t, filepath.Join(seen, "config"))
	if strings.Contains(config, "00-personal-condor") || !strings.Contains(config, "00-annex-glidein-base") {
		t.Errorf("the master's config.d:\n%s", config)
	}
	if !strings.Contains(string(out), "HTCondor exited with status 99") {
		t.Errorf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(job, "glidein-logs.tar.gz")); err != nil {
		t.Errorf("no glidein-logs.tar.gz: %v", err)
	}
}

// A token renewed in the job's directory, as the site agent renews it,
// reaches the directory HTCondor reads tokens from. A glidein with no
// lifetime and no idle limit runs until it is stopped.
func TestGlideinPicksUpARenewedToken(t *testing.T) {
	// The master renews the token as the agent would, waits for it to
	// be installed, and exits.
	master := "#!/bin/sh\n" +
		"mkdir -p \"$SEEN\"\n" +
		"grep '^STARTD_NOCLAIM_SHUTDOWN\\|^ANNEX_GLIDEIN_IDLE' local/config.d/* > \"$SEEN/idle\"\n" +
		"printf 'renewed.payload.signature\\n' > \"$JOB/idtoken.tmp\" && mv \"$JOB/idtoken.tmp\" \"$JOB/idtoken\"\n" +
		"n=0\n" +
		"while [ \"$(cat local/tokens.d/ap.idtoken)\" != renewed.payload.signature ]; do\n" +
		"  n=$((n+1)); [ $n -lt 300 ] || exit 3; sleep 0.1\n" +
		"done\n" +
		"stat -c %a local/tokens.d/ap.idtoken > \"$SEEN/mode\" 2>/dev/null || stat -f %Lp local/tokens.d/ap.idtoken > \"$SEEN/mode\"\n" +
		"exit 99\n"
	out, _, seen := runGlidein(t, master, "first.payload.signature\n", []string{"TAPIS_ANNEX_TOKEN_CHECK=1"}, "--idle", "0")
	if !strings.Contains(string(out), "HTCondor exited with status 99") {
		t.Fatalf("the renewed token was not installed:\n%s", out)
	}
	if got := strings.TrimSpace(read(t, filepath.Join(seen, "mode"))); got != "600" {
		t.Errorf("installed token mode %s", got)
	}
	if idle := read(t, filepath.Join(seen, "idle")); !strings.Contains(idle, "ANNEX_GLIDEIN_IDLE = 0") {
		t.Errorf("idle configuration:\n%s", idle)
	}
	if strings.Contains(string(out), "until ") {
		t.Errorf("a glidein with no lifetime set a shutdown time:\n%s", out)
	}
}

// --config's file is read after the glidein's own configuration, so it
// can override it: it is the last file of the configuration directory.
func TestGlideinExtraConfig(t *testing.T) {
	user := "STARTD_ATTRS = $(STARTD_ATTRS) ProjectName\nProjectName = \"PATh-Thing\"\nSTARTD_NOCLAIM_SHUTDOWN = 42"
	cfgFile := filepath.Join(t.TempDir(), ConfigFile)
	if err := os.WriteFile(cfgFile, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	out, log, err := dryRun(t, nil, "--schedd", "ap.example.edu", "--pool", "cm.example.edu:9618", "--owner", "alice",
		"--config", cfgFile)
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	entries, err := os.ReadDir(filepath.Join(out, "config.d"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if len(names) == 0 || names[len(names)-1] != "90-annex-custom" {
		t.Fatalf("config.d is %v; want 90-annex-custom last", names)
	}
	custom := read(t, filepath.Join(out, "config.d", "90-annex-custom"))
	if !strings.Contains(custom, user+"\n") {
		t.Errorf("90-annex-custom does not hold the file whole:\n%s", custom)
	}

	if ccv, err := exec.LookPath("condor_config_val"); err == nil {
		cfg := filepath.Join(out, "condor_config")
		if err := os.WriteFile(cfg, []byte("LOCAL_DIR = "+out+"\nLOCAL_CONFIG_DIR = "+out+"/config.d\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		get := func(name string) string {
			cmd := exec.CommandContext(t.Context(), ccv, "-subsystem", "startd", name) //nolint:gosec // the test runs the glidein and HTCondor's tools
			cmd.Env = []string{"CONDOR_CONFIG=" + cfg, "PATH=" + os.Getenv("PATH")}
			got, _ := cmd.CombinedOutput()
			return strings.TrimSpace(string(got))
		}
		if got := get("STARTD_NOCLAIM_SHUTDOWN"); got != "42" {
			t.Errorf("STARTD_NOCLAIM_SHUTDOWN = %q: the glidein's own was not overridden", got)
		}
		if got := get("STARTD_ATTRS"); !strings.Contains(got, "ProjectName") || !strings.Contains(got, "AnnexName") {
			t.Errorf("STARTD_ATTRS = %q", got)
		}
	} else {
		t.Log("condor_config_val not found; not parsing the configuration with HTCondor")
	}

	// Without --config, no such file; with a missing one, no glidein.
	out, log, err = dryRun(t, nil, "--schedd", "ap", "--pool", "cm", "--owner", "alice")
	if err != nil {
		t.Fatalf("%v\n%s", err, log)
	}
	if _, err := os.Stat(filepath.Join(out, "config.d", "90-annex-custom")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("90-annex-custom without --config: %v", err)
	}
	_, log, err = dryRun(t, nil, "--schedd", "ap", "--pool", "cm", "--owner", "alice", "--config", filepath.Join(t.TempDir(), "none"))
	if err == nil || !strings.Contains(log, "no configuration in") {
		t.Errorf("a missing --config file was not refused: %v\n%s", err, log)
	}
}

// A glidein with a renewed token that has expired, with no new one,
// stops: it can no longer reach the access point. So does one whose
// renewed token was there when it started and is never replaced, as
// where the access point stops asking after the job early.
func TestGlideinStopsWhenItsTokenExpires(t *testing.T) {
	expired := "e30." + base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice@d","exp":1000}`)) + ".c2ln"
	env := []string{"TAPIS_ANNEX_TOKEN_CHECK=1", "TAPIS_ANNEX_TOKEN_GRACE=0"}
	// The master stops gracefully, on TERM.
	wait := "n=0\nwhile [ $n -lt 300 ]; do n=$((n+1)); sleep 0.1; done\nexit 3\n"

	// Renewed after the glidein starts, as the agent would.
	master := "#!/bin/sh\ntrap 'exit 99' TERM\n" +
		"printf '" + expired + "\\n' > \"$JOB/renewed.tmp\" && mv \"$JOB/renewed.tmp\" \"$JOB/renewed.idtoken\"\n" + wait
	out, _, _ := runGlidein(t, master, "first.payload.signature\n", env, "--idle", "0", "--renewed-token", "renewed.idtoken")
	if !strings.Contains(string(out), "HTCondor exited with status 99") || !strings.Contains(string(out), "IDTOKEN for the access point expired") {
		t.Fatalf("renewed later: output:\n%s", out)
	}

	// There from the start.
	renewed := filepath.Join(t.TempDir(), "renewed.idtoken")
	if err := os.WriteFile(renewed, []byte(expired+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	master = "#!/bin/sh\ntrap 'exit 99' TERM\n" +
		"[ \"$(cat local/tokens.d/ap.idtoken)\" = '" + expired + "' ] || exit 4\n" + wait
	out, _, _ = runGlidein(t, master, "first.payload.signature\n", env, "--idle", "0", "--renewed-token", renewed)
	if !strings.Contains(string(out), "HTCondor exited with status 99") || !strings.Contains(string(out), "IDTOKEN for the access point expired") {
		t.Fatalf("renewed from the start: output:\n%s", out)
	}

	// There from the start, then gone: the launch token does not come
	// back.
	if err := os.WriteFile(renewed, []byte(expired+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	master = "#!/bin/sh\ntrap 'exit 99' TERM\nrm -f '" + renewed + "'\n" + wait
	out, _, _ = runGlidein(t, master, "first.payload.signature\n", env, "--idle", "0", "--renewed-token", renewed)
	if !strings.Contains(string(out), "HTCondor exited with status 99") || !strings.Contains(string(out), "IDTOKEN for the access point expired") {
		t.Fatalf("renewed, then gone: output:\n%s", out)
	}
}

// A glidein whose token is not renewed runs on past its expiry: its
// claims need no IDTOKEN. So does one told where a renewed token would
// be that never gets one, as where the access point refused to renew
// it. Settings that are not numbers are the defaults'.
func TestGlideinWithATokenNotRenewedRunsOn(t *testing.T) {
	master := "#!/bin/sh\ntrap 'exit 99' TERM\nn=0\nwhile [ $n -lt 25 ]; do n=$((n+1)); sleep 0.1; done\nexit 0\n"
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice@d","exp":1000}`))
	for _, args := range [][]string{{"--idle", "0"}, {"--idle", "0", "--renewed-token", "renewed.idtoken"}} {
		out, _, _ := runGlidein(t, master, "e30."+payload+".c2ln\n",
			[]string{"TAPIS_ANNEX_TOKEN_CHECK=1", "TAPIS_ANNEX_TOKEN_GRACE=0"}, args...)
		if !strings.Contains(string(out), "HTCondor exited with status 0") || strings.Contains(string(out), "expired") {
			t.Fatalf("%v: output:\n%s", args, out)
		}
	}
	out, _, _ := runGlidein(t, master, "e30."+payload+".c2ln\n",
		[]string{"TAPIS_ANNEX_TOKEN_CHECK=soon", "TAPIS_ANNEX_TOKEN_GRACE=x"}, "--idle", "0", "--renewed-token", "renewed.idtoken")
	if !strings.Contains(string(out), "HTCondor exited with status 0") {
		t.Fatalf("output:\n%s", out)
	}
}
