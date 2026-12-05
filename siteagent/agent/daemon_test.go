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

package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// mainEnv makes the test binary act as the agent's command, embedded
// as "<binary> site-agent ...", the way the server's binary runs it.
const mainEnv = "SITEAGENT_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(mainEnv) == "1" && len(os.Args) > 1 && os.Args[1] == "site-agent" {
		os.Exit(Main(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func TestArgPrefix(t *testing.T) {
	saved := os.Args
	defer func() { os.Args = saved }()
	os.Args = []string{"/usr/bin/htcondor-api", "site-agent", "start", "--if-not-running"}
	if p := argPrefix([]string{"start", "--if-not-running"}); strings.Join(p, " ") != "site-agent" {
		t.Fatalf("prefix = %q", p)
	}
	os.Args = []string{"/usr/bin/htcondor-site-agent", "start"}
	if p := argPrefix([]string{"start"}); len(p) != 0 {
		t.Fatalf("prefix = %q", p)
	}
	// Arguments that are not a suffix of os.Args give no prefix.
	if p := argPrefix([]string{"other"}); len(p) != 0 {
		t.Fatalf("prefix = %q", p)
	}
}

// TestStartStatusStop runs the command line as the server's binary
// would: start re-executes it in the background, keeping "site-agent"
// before "run"; status sees it; stop ends it.
func TestStartStatusStop(t *testing.T) { //nolint:gocyclo // one scenario, checked step by step
	fs := newFakeServer(t)
	server, _ := NormalizeServer(fs.srv.URL)
	home := t.TempDir()
	env := append(os.Environ(),
		mainEnv+"=1",
		"HOME="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"XDG_STATE_HOME="+filepath.Join(home, "state"),
	)
	store := &CredStore{Path: filepath.Join(home, "config", appDir, "credentials.json")}
	fs.get(func() { fs.refresh = "rt-0" })
	if err := store.Save(server, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) (string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, append([]string{"site-agent"}, args...)...) //nolint:gosec // the test binary itself
		cmd.Env = env
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return out.String(), code
	}
	d := &Daemon{Dir: filepath.Join(home, "state", appDir), Exe: exe}
	t.Cleanup(func() { _ = d.Stop(&bytes.Buffer{}) })

	out, code := cli("start")
	if code != 0 || !strings.Contains(out, "running in the background") {
		t.Fatalf("start: %d\n%s", code, out)
	}
	pid, ok := d.Running()
	if !ok || pid <= 1 {
		t.Fatalf("not running after start (pid %d)", pid)
	}
	cmdline, known := processCommand(pid)
	if known && (!strings.HasSuffix(cmdline, "site-agent run") || strings.Contains(cmdline, "--server")) {
		t.Fatalf("the background agent runs as %q; want the site-agent prefix kept, and every server served", cmdline)
	}

	out, code = cli("start", "--if-not-running")
	if code != 0 || !strings.Contains(out, "already running") {
		t.Fatalf("start --if-not-running: %d\n%s", code, out)
	}
	out, code = cli("start")
	if code == 0 || !strings.Contains(out, "already running") {
		t.Fatalf("a second start succeeded: %d\n%s", code, out)
	}

	out, code = cli("status")
	if code != 0 || !strings.Contains(out, "Running:     yes") || !strings.Contains(out, "Server:      "+server) {
		t.Fatalf("status: %d\n%s", code, out)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		out, code = cli("servers")
		if code == 0 && strings.Contains(out, server) && strings.Contains(out, " up\n") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("servers: %d\n%s", code, out)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Wait until the agent has opened its session, so stop interrupts
	// a working agent.
	deadline = time.Now().Add(20 * time.Second)
	for {
		var holder string
		fs.get(func() { holder = fs.leaseHolder })
		if holder != "" {
			break
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(d.LogPath())
			t.Fatalf("the background agent never opened a session; log:\n%s", b)
		}
		time.Sleep(50 * time.Millisecond)
	}

	out, code = cli("stop")
	if code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("stop: %d\n%s", code, out)
	}
	if _, ok := d.Running(); ok {
		t.Fatal("still running after stop")
	}
	log, _ := os.ReadFile(d.LogPath())
	if !strings.Contains(string(log), "agent starting") || !strings.Contains(string(log), "agent stopping") {
		t.Fatalf("log:\n%s", log)
	}
	out, _ = cli("status")
	if !strings.Contains(out, "Running:     no") || !strings.Contains(out, "Cluster:     anvil (owner alice)") {
		t.Fatalf("status after stop:\n%s", out)
	}

	// A keepalive entry written when an agent served one server names
	// it; the agent it starts serves them all.
	out, code = cli("start", "--if-not-running", "--server", server)
	if code != 0 || !strings.Contains(out, "running in the background") {
		t.Fatalf("keepalive's start: %d\n%s", code, out)
	}
	if pid, ok = d.Running(); !ok {
		t.Fatal("not running after keepalive's start")
	}
	if cmdline, known := processCommand(pid); known && strings.Contains(cmdline, "--server") {
		t.Fatalf("keepalive's start runs %q", cmdline)
	}
	// start --server, by hand, serves that one only.
	if out, code = cli("stop"); code != 0 {
		t.Fatalf("stop: %d\n%s", code, out)
	}
	if out, code = cli("start", "--server", server); code != 0 {
		t.Fatalf("start --server: %d\n%s", code, out)
	}
	if pid, ok = d.Running(); !ok {
		t.Fatal("not running after start --server")
	}
	if cmdline, known := processCommand(pid); known && !strings.HasSuffix(cmdline, "site-agent run --server "+server) {
		t.Fatalf("start --server runs %q", cmdline)
	}
	// start --server for a server not enrolled fails, with status 1,
	// as the agent it starts refuses at once.
	if out, code = cli("stop"); code != 0 {
		t.Fatalf("stop: %d\n%s", code, out)
	}
	if out, code = cli("start", "--server", "https://other.example.edu"); code != 1 || !strings.Contains(out, "not enrolled") {
		t.Fatalf("start --server for another server: %d\n%s", code, out)
	}
}

// keepalive's entry starts the one agent, naming no server, whatever
// --server says.
func TestKeepaliveCommandServesAll(t *testing.T) {
	cron := cronFixture(t, "crontab")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	var out, errb bytes.Buffer
	if code := MainPrefixed(nil, []string{"keepalive", "--server", "https://ap.example.edu", "--cache-limit", "1G"}, &out, &errb); code != exitOK {
		t.Fatalf("keepalive: %d %s %s", code, out.String(), errb.String())
	}
	script, err := os.ReadFile(filepath.Join(home, "state", appDir, "keepalive.sh")) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), " start --if-not-running --cache-limit 1G 2>&1)") || strings.Contains(string(script), "--server") {
		t.Fatalf("keepalive script:\n%s", script)
	}
	if tab := table(t, cron, "crontab"); !strings.Contains(tab, "keepalive.sh") {
		t.Fatalf("crontab:\n%s", tab)
	}
}

func TestLockExcludes(t *testing.T) {
	d := &Daemon{Dir: t.TempDir(), Exe: "/usr/bin/htcondor-site-agent"}
	l, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if pid, ok := d.Running(); !ok || pid != os.Getpid() {
		t.Fatalf("Running = %d, %v while locked", pid, ok)
	}
	if _, err := d.Lock(); err == nil {
		t.Fatal("a second lock succeeded")
	}
	l.Release()
	if _, ok := d.Running(); ok {
		t.Fatal("running after release")
	}
}
