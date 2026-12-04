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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// fakeBuild is the "new agent": a script that writes its arguments and
// one variable of its environment to $SELFUPDATE_OUT.
const fakeBuild = "#!/bin/sh\nprintf '%s\\n' \"$*\" \"$HTCONDOR_SITE_AGENT_SESSION_ID\" > \"$SELFUPDATE_OUT\"\n"

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func buildEntry(platform, version string, body []byte) siteagent.Build {
	s := sha256.Sum256(body)
	return siteagent.Build{Platform: platform, Version: version, Size: int64(len(body)), SHA256: hex.EncodeToString(s[:]),
		Command: []string{"htcondor-site-agent"}}
}

// updateFixture is an enrolled agent, older than the fake server's
// minimum, installed as a symlink to its binary.
type updateFixture struct {
	fs   *fakeServer
	cfg  Config
	bin  string // the real file
	link string // what the agent was run as
	logs *syncBuffer
}

func newUpdateFixture(t *testing.T) *updateFixture {
	t.Helper()
	fs := newFakeServer(t)
	server, _ := NormalizeServer(fs.srv.URL)
	dir := t.TempDir()
	bin := filepath.Join(dir, "versions", "htcondor-site-agent-1.0")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil { //nolint:gosec // an install directory
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil { //nolint:gosec // an executable
		t.Fatal(err)
	}
	// The temporary directory may itself be under a symlink (/var on
	// macOS); the agent replaces the file all links resolve to.
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "htcondor-site-agent")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	cfg := Config{
		Server: server, Store: testStore(t), HTTPClient: fs.srv.Client(), Prober: testProber(slurmHost(), nil),
		JobsDir: t.TempDir(), CacheDir: t.TempDir(), StateDir: t.TempDir(),
		Executable: link, updatePlatform: "linux-amd64", backoffMax: 50 * time.Millisecond,
		Logger: newTestLogger(logs),
	}
	fs.get(func() {
		fs.refresh = "rt-0"
		fs.taskGiven = true
		fs.minVersion = "99.0.0"
	})
	if err := cfg.Store.Save(server, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	return &updateFixture{fs: fs, cfg: cfg, bin: bin, link: link, logs: logs}
}

// An agent older than the server's minimum downloads its build, checks
// it, puts it in place of its binary (through the symlink it was run
// as), and restarts it with the same arguments and its session.
func TestSelfUpdateSwapAndRestart(t *testing.T) {
	u := newUpdateFixture(t)
	body := []byte(fakeBuild)
	u.fs.get(func() {
		u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{
			buildEntry("linux-arm64", "99.0.0", []byte("not ours")),
			buildEntry("linux-amd64", "99.0.0", body),
		}}
		u.fs.build = body
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err := Run(ctx, u.cfg, "")
	var re *RestartError
	if !errors.As(err, &re) {
		t.Fatalf("Run = %v, want a RestartError\nlog:\n%s", err, u.logs.String())
	}
	if re.Path != u.bin || re.Version != "99.0.0" || re.SessionID == "" {
		t.Fatalf("restart %+v; the binary is %s", re, u.bin)
	}
	if got, _ := os.ReadFile(u.bin); string(got) != fakeBuild {
		t.Fatalf("the binary is now %q", got)
	}
	if fi, err := os.Lstat(u.link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink the agent ran as was replaced, not its target")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(u.bin), ".htcondor-site-agent.update-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
	var claims int
	u.fs.get(func() { claims = u.fs.claims })
	if claims != 0 {
		t.Fatalf("an agent below the minimum claimed tasks %d times", claims)
	}

	// The restart: the same argv, as the server binary's prefix case
	// runs it, and the session handed over.
	saved := os.Args
	defer func() { os.Args = saved }()
	os.Args = []string{"/home/u/.local/bin/htcondor-api", "site-agent", "run", "--server", "https://ap.example.edu"}
	t.Setenv(sessionIDEnv, "stale-session-from-the-environment")
	var gotPath string
	var gotArgv, gotEnv []string
	if err := Restart(re, func(path string, argv, env []string) error {
		gotPath, gotArgv, gotEnv = path, argv, env
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if gotPath != u.bin || !slices.Equal(gotArgv, os.Args) {
		t.Fatalf("exec %s %q", gotPath, gotArgv)
	}
	var sessions []string
	for _, kv := range gotEnv {
		if v, ok := strings.CutPrefix(kv, sessionIDEnv+"="); ok {
			sessions = append(sessions, v)
		}
	}
	if !slices.Equal(sessions, []string{re.SessionID}) {
		t.Fatalf("session in the new environment: %q", sessions)
	}

	// And the new build is what runs: exec it as Restart would.
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command(gotPath, gotArgv[1:]...) //nolint:gosec,noctx // the test's own script
	cmd.Env = append(slices.Clone(gotEnv), "SELFUPDATE_OUT="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("running the new build: %v: %s", err, b)
	}
	got, _ := os.ReadFile(out) //nolint:gosec // the test's own file
	if string(got) != "site-agent run --server https://ap.example.edu\n"+re.SessionID+"\n" {
		t.Fatalf("the new build saw %q", got)
	}
}

// When the agent cannot update, it keeps its session without claiming
// work, says why in each renewal, and keeps its binary.
func TestSelfUpdateFailures(t *testing.T) {
	good := []byte(fakeBuild)
	for _, c := range []struct {
		name  string
		setup func(u *updateFixture)
		want  string
	}{
		{"no build for the platform", func(u *updateFixture) {
			u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-arm64", "99.0.0", good)}}
			u.fs.build = good
		}, "no agent build for linux-amd64 (it has: linux-arm64)"},
		{"download does not match", func(u *updateFixture) {
			u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "99.0.0", good)}}
			u.fs.build = []byte(strings.Replace(fakeBuild, "printf", "prentf", 1))
		}, "does not match the manifest"},
		{"build older than the minimum", func(u *updateFixture) {
			u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "98.0.0", good)}}
			u.fs.build = good
		}, "version 98.0.0, older than the 99.0.0 it requires"},
		{"read-only directory", func(u *updateFixture) {
			u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "99.0.0", good)}}
			u.fs.build = good
			dir := filepath.Dir(u.bin)
			if err := os.Chmod(dir, 0o555); err != nil { //nolint:gosec // read-only on purpose
				panic(err)
			}
		}, "cannot write the new build next to"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "read-only directory" && os.Geteuid() == 0 {
				t.Skip("root writes to a read-only directory")
			}
			u := newUpdateFixture(t)
			u.fs.get(func() { c.setup(u) })
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(u.bin), 0o755) }) //nolint:gosec // restored for clean-up
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- Run(ctx, u.cfg, "") }()
			var reported string
			deadline := time.Now().Add(10 * time.Second)
			for reported == "" && time.Now().Before(deadline) {
				u.fs.get(func() {
					for _, s := range u.fs.sessions {
						if s.UpdateError != "" {
							reported = s.UpdateError
						}
					}
				})
				time.Sleep(20 * time.Millisecond)
			}
			// It goes on renewing without claiming.
			time.Sleep(1500 * time.Millisecond)
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run = %v", err)
			}
			if !strings.Contains(reported, c.want) {
				t.Fatalf("update error %q, want %q\nlog:\n%s", reported, c.want, u.logs.String())
			}
			u.fs.get(func() {
				if u.fs.claims != 0 {
					t.Errorf("claimed %d times while it could not update", u.fs.claims)
				}
				if len(u.fs.sessions) < 2 {
					t.Errorf("%d session requests; it should keep renewing", len(u.fs.sessions))
				}
			})
			if got, _ := os.ReadFile(u.bin); string(got) != "#!/bin/sh\necho old\n" {
				t.Fatalf("the binary changed: %q", got)
			}
			if !strings.Contains(u.logs.String(), "could not update the agent") {
				t.Fatalf("not logged:\n%s", u.logs.String())
			}
		})
	}
}

// A server that lowers its minimum lets the waiting agent work again.
func TestSelfUpdateSettles(t *testing.T) {
	u := newUpdateFixture(t)
	u.fs.get(func() { u.fs.manifest = siteagent.Manifest{} })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, u.cfg, "") }()
	waitFor := func(what string, cond func() bool) {
		deadline := time.Now().Add(10 * time.Second)
		for {
			ok := false
			u.fs.get(func() { ok = cond() })
			if ok {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s\nlog:\n%s", what, u.logs.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("no update error reported", func() bool {
		return len(u.fs.sessions) > 0 && u.fs.sessions[len(u.fs.sessions)-1].UpdateError != ""
	})
	u.fs.get(func() { u.fs.minVersion = "" })
	waitFor("no claims after the minimum was lowered", func() bool { return u.fs.claims > 0 })
	waitFor("the update error was not cleared", func() bool {
		return u.fs.sessions[len(u.fs.sessions)-1].UpdateError == ""
	})
	cancel()
	<-done
}
