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

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// eventually waits, up to 20 s, for cond. A Serve that ends first, or
// the deadline, fails the test with the log.
func eventually(t *testing.T, what string, logs *syncBuffer, done <-chan error, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		select {
		case err := <-done:
			t.Fatalf("the agent stopped waiting for %s: %v\nlog:\n%s", what, err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s\nlog:\n%s", what, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// serveFixture is one agent process and the servers it may serve.
type serveFixture struct {
	t      *testing.T
	cfg    Config
	logs   *syncBuffer
	slurm  *scriptRunner
	done   chan error
	cancel context.CancelFunc
}

func newServeFixture(t *testing.T) *serveFixture {
	f := &serveFixture{t: t, logs: &syncBuffer{}, slurm: sbatchRunner()}
	f.cfg = Config{
		Store:       testStore(t),
		Prober:      testProber(slurmHost(), map[string]string{"HOME": "/home/x-alice"}),
		Limiter:     newLimiter(noLimits()),
		StateDir:    t.TempDir(),
		JobsDir:     t.TempDir(),
		CacheDir:    t.TempDir(),
		SlurmRunner: f.slurm,
		Logger:      slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		backoffMax:  50 * time.Millisecond,
	}
	return f
}

// enroll stores credentials for fs, as enroll would, and returns its
// server URL.
func (f *serveFixture) enroll(fs *fakeServer, token string) string {
	f.t.Helper()
	server, err := NormalizeServer(fs.srv.URL)
	if err != nil {
		f.t.Fatal(err)
	}
	fs.get(func() { fs.refresh = token })
	if err := f.cfg.Store.Save(server, CredEntry{RefreshToken: token}); err != nil {
		f.t.Fatal(err)
	}
	return server
}

func (f *serveFixture) serve(opts ServeOptions) {
	f.t.Helper()
	opts.poll = 20 * time.Millisecond
	opts.minConflictWait = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	f.cancel = cancel
	f.done = make(chan error, 1)
	go func() { f.done <- Serve(ctx, f.cfg, opts) }()
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-f.done:
		case <-time.After(20 * time.Second):
			f.t.Error("Serve did not stop")
		}
	})
}

func (f *serveFixture) stop() error {
	f.cancel()
	err := <-f.done
	f.done <- err // for the cleanup
	return err
}

func (f *serveFixture) status() *serveStatus {
	st, err := readStatus(statusPath(f.cfg.StateDir))
	if err != nil {
		return nil
	}
	return st
}

func (f *serveFixture) state(server string) string {
	if st := f.status(); st != nil {
		return st.Servers[server].State
	}
	return ""
}

func holder(fs *fakeServer) string {
	var h string
	fs.get(func() { h = fs.leaseHolder })
	return h
}

func sessionIDs(fs *fakeServer) map[string]bool {
	ids := map[string]bool{}
	fs.get(func() {
		for _, s := range fs.sessions {
			ids[s.SessionID] = true
		}
	})
	return ids
}

// waitResults collects the results of the tasks ids, in any order.
func waitResults(t *testing.T, fs *fakeServer, f *serveFixture, ids ...string) map[string]postedResult {
	t.Helper()
	got := map[string]postedResult{}
	timeout := time.After(20 * time.Second)
	for len(got) < len(ids) {
		select {
		case r := <-fs.results:
			got[r.id] = r
		case err := <-f.done:
			t.Fatalf("the agent stopped waiting for results %v: %v\nlog:\n%s", ids, err, f.logs.String())
		case <-timeout:
			t.Fatalf("results %v of %v\nlog:\n%s", got, ids, f.logs.String())
		}
	}
	for _, id := range ids {
		if _, ok := got[id]; !ok {
			t.Fatalf("results %v, want %v", got, ids)
		}
	}
	return got
}

func waitResult(t *testing.T, fs *fakeServer, f *serveFixture, id string) postedResult {
	t.Helper()
	return waitResults(t, fs, f, id)[id]
}

// One process serves two servers: each opens its own session, each
// server's tasks are answered to it under its session, and the same
// job key from both lands in two directories.
func TestServeTwoServers(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\necho hi > out\n", Outputs: siteagent.OutputSpec{Files: []string{"out"}},
		Batch: siteagent.BatchDirectives{Queue: "normal", WalltimeMinutes: 5}}
	for _, fs := range []*fakeServer{fa, fb} {
		task := submitTask(t, "job-key-0001", 1, desc)
		fs.get(func() { fs.jobTasks = []siteagent.Task{task} })
	}
	a, b := f.enroll(fa, "rt-a"), f.enroll(fb, "rt-b")
	f.serve(ServeOptions{})

	for _, fs := range []*fakeServer{fa, fb} {
		for id, r := range waitResults(t, fs, f, "task-1", "t-job-key-0001") {
			if !r.result.OK || r.result.SessionID != holder(fs) {
				t.Fatalf("%s result %+v, session holder %q", id, r, holder(fs))
			}
		}
	}
	if holder(fa) == "" || holder(fa) == holder(fb) {
		t.Fatalf("sessions %q and %q", holder(fa), holder(fb))
	}
	if n := len(f.slurm.callsOf("sbatch")); n != 2 {
		t.Fatalf("%d sbatch calls, want one per server", n)
	}
	seen := map[string]bool{}
	for _, server := range []string{a, b} {
		dir := filepath.Join(f.cfg.JobsDir, serverDirName(server), "job-key-0001")
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatalf("%s's job directory: %v", server, err)
		}
		m, ok := readMarker(root)
		_ = root.Close()
		if !ok || seen[m.BatchJobID] {
			t.Fatalf("%s's marker %+v %v", server, m, ok)
		}
		seen[m.BatchJobID] = true
	}
	if _, err := os.Stat(filepath.Join(f.cfg.JobsDir, "job-key-0001")); err == nil {
		t.Fatal("a job directory was made outside the servers' directories")
	}
	eventually(t, "both up in the status file", f.logs, f.done, func() bool {
		return f.state(a) == stateUp && f.state(b) == stateUp
	})
	if st := f.status(); st.PID != os.Getpid() || st.Servers[a].JobsDir == st.Servers[b].JobsDir {
		t.Fatalf("status %+v", st)
	}
	if err := f.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// A server enrolled while the agent runs is served without the first
// one's runner starting over; a server removed is let go while the
// other keeps working.
func TestServeAddAndRemove(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	a := f.enroll(fa, "rt-a")
	f.serve(ServeOptions{})
	eventually(t, "the first session", f.logs, f.done, func() bool { return f.state(a) == stateUp })
	first := holder(fa)

	b := f.enroll(fb, "rt-b")
	eventually(t, "the second session", f.logs, f.done, func() bool { return f.state(b) == stateUp && holder(fb) != "" })
	if ids := sessionIDs(fa); len(ids) != 1 || !ids[first] {
		t.Fatalf("the first server saw sessions %v; want %q alone", ids, first)
	}

	if err := f.cfg.Store.Forget(a); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first server let go", f.logs, f.done, func() bool {
		st := f.status()
		_, still := st.Servers[a]
		return !still && st.Servers[b].State == stateUp
	})
	var claims int
	fb.get(func() { claims = fb.claims })
	eventually(t, "the second server still claimed from", f.logs, f.done, func() bool {
		var now int
		fb.get(func() { now = fb.claims })
		return now > claims+2
	})

	// The last server removed: nothing is left to serve.
	if err := f.cfg.Store.Forget(b); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-f.done:
		if err != nil {
			t.Fatalf("Serve with no server left: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("Serve kept running with no server\nlog:\n%s", f.logs.String())
	}
	f.done <- nil // for the cleanup
}

// A server that refuses the agent stops its runner alone, and one whose
// cluster another agent holds waits; the third keeps working. Enrolling
// the refused one again serves it again, and the waiting one is served
// once its cluster is free.
func TestServeIsolatesFailures(t *testing.T) {
	f := newServeFixture(t)
	refused, held, good := newFakeServer(t), newFakeServer(t), newFakeServer(t)
	r := f.enroll(refused, "rt-r")
	refused.get(func() { refused.refresh = "something else" }) // the server no longer takes rt-r
	h := f.enroll(held, "rt-h")
	held.get(func() { held.leaseHolder = "another-agents-session" })
	g := f.enroll(good, "rt-g")
	f.serve(ServeOptions{})

	eventually(t, "one stopped, one waiting, one up", f.logs, f.done, func() bool {
		return f.state(r) == stateStopped && f.state(h) == stateWaiting && f.state(g) == stateUp
	})
	if st := f.status(); !strings.Contains(st.Servers[r].Error, "enroll") ||
		!strings.Contains(st.Servers[h].Error, "login01.anvil.rcac.purdue.edu") {
		t.Fatalf("status errors: %+v", st.Servers)
	}
	if !strings.Contains(f.logs.String(), "enroll again to serve it") {
		t.Fatalf("the log does not say to enroll again:\n%s", f.logs.String())
	}

	refused.get(func() { refused.refresh = "rt-r2" })
	if err := f.cfg.Store.Save(r, CredEntry{RefreshToken: "rt-r2"}); err != nil {
		t.Fatal(err)
	}
	held.get(func() { held.leaseHolder = "" })
	eventually(t, "all three up", f.logs, f.done, func() bool {
		return f.state(r) == stateUp && f.state(h) == stateUp && f.state(g) == stateUp
	})
	if err := f.stop(); err != nil {
		t.Fatalf("Serve: %v", err)
	}
}

// With every server refusing it, the agent has nothing to serve and
// says why, as the single-server agent did.
func TestServeAllRefused(t *testing.T) {
	f := newServeFixture(t)
	fa := newFakeServer(t)
	f.enroll(fa, "revoked")
	fa.get(func() { fa.refresh = "something else" })
	f.serve(ServeOptions{})
	select {
	case err := <-f.done:
		if !errors.Is(err, siteagent.ErrReauthRequired) {
			t.Fatalf("Serve: %v, want ErrReauthRequired", err)
		}
		if code := fail(&bytes.Buffer{}, err); code != exitReenroll {
			t.Fatalf("exit status %d", code)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("Serve did not stop\nlog:\n%s", f.logs.String())
	}
	f.done <- nil

	// And with nothing enrolled, it does not start.
	empty := newServeFixture(t)
	if err := Serve(t.Context(), empty.cfg, ServeOptions{}); !errors.Is(err, ErrNotEnrolled) {
		t.Fatalf("Serve with no server: %v", err)
	}
}

// --server serves that one only; sessions handed over are continued,
// an older build's bare one by the current server.
func TestServeOnlyAndSessions(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	a := f.enroll(fa, "rt-a")
	f.enroll(fb, "rt-b") // the current server
	f.serve(ServeOptions{Only: a, Sessions: map[string]string{a: "0123456789abcdef0123456789abcdef"}})
	eventually(t, "the session", f.logs, f.done, func() bool { return f.state(a) == stateUp })
	if holder(fa) != "0123456789abcdef0123456789abcdef" || holder(fb) != "" {
		t.Fatalf("holders %q %q", holder(fa), holder(fb))
	}
	if st := f.status(); st.Only != a || len(st.Servers) != 1 {
		t.Fatalf("status %+v", st)
	}
	_ = f.stop()

	g := newServeFixture(t)
	fc, fd := newFakeServer(t), newFakeServer(t)
	g.enroll(fc, "rt-c")
	d := g.enroll(fd, "rt-d")
	g.serve(ServeOptions{Sessions: map[string]string{"": "fedcba9876543210fedcba9876543210"}})
	eventually(t, "both sessions", g.logs, g.done, func() bool { return holder(fc) != "" && holder(fd) != "" })
	if holder(fd) != "fedcba9876543210fedcba9876543210" {
		t.Fatalf("the current server %s's session is %q", d, holder(fd))
	}
}

// Job directories an agent serving one server left in the jobs
// directory stay that server's: a repeated submit finds its marker
// there, while another server's same key gets its own directory.
func TestServeLegacyJobDirs(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	a := f.enroll(fa, "rt-a")
	legacy := filepath.Join(f.cfg.JobsDir, "job-key-0001")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(marker{BatchJobID: "777", Generation: 1, SubmittedAt: time.Now()})
	if err := os.WriteFile(filepath.Join(legacy, markerName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// The agent was enrolled with a; enrolling b makes b current, but
	// a stays the owner of the old directories.
	if got := legacyJobsServer(f.cfg.StateDir, f.cfg.Store, ""); got != a {
		t.Fatalf("legacy owner %q", got)
	}
	f.enroll(fb, "rt-b")
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\ntrue\n", Batch: siteagent.BatchDirectives{WalltimeMinutes: 5}}
	for _, fs := range []*fakeServer{fa, fb} {
		task := submitTask(t, "job-key-0001", 1, desc)
		fs.get(func() {
			fs.jobTasks = []siteagent.Task{task}
			fs.taskGiven = true // no probe task
		})
	}
	f.serve(ServeOptions{})
	if id := batchID(t, waitResult(t, fa, f, "t-job-key-0001").result); id != "777" {
		t.Fatalf("a's repeated submit: batch id %q, want the marker's", id)
	}
	if id := batchID(t, waitResult(t, fb, f, "t-job-key-0001").result); id == "777" {
		t.Fatal("b's submit took a's job")
	}
	if n := len(f.slurm.callsOf("sbatch")); n != 1 {
		t.Fatalf("%d sbatch calls, want b's alone", n)
	}
	if _, err := os.Stat(filepath.Join(f.cfg.JobsDir, serverDirName(a), "job-key-0001")); err == nil {
		t.Fatal("a's job moved out of the old directory")
	}
}

func TestServerDirName(t *testing.T) {
	for in, want := range map[string]string{
		"https://ap40.uw.osg-htc.org":       "ap40.uw.osg-htc.org",
		"https://ap40.uw.osg-htc.org:443":   "ap40.uw.osg-htc.org",
		"https://ap.example.edu:8443":       "ap.example.edu_8443",
		"http://127.0.0.1:9000":             "http_127.0.0.1_9000",
		"http://localhost:80":               "http_localhost",
		"https://ap.example.edu/api/":       "ap.example.edu-",
		"https://ap.example.edu/other-path": "ap.example.edu-",
		"https://..":                        "server-",
		"https://.hidden.example.edu":       "server-",
	} {
		got := serverDirName(in)
		switch {
		case want == "server-":
			if !strings.HasPrefix(got, want) || len(got) != len(want)+12 || got == serverDirName("https://...") {
				t.Errorf("%s: %q", in, got)
			}
		case strings.HasSuffix(want, "-"):
			if !strings.HasPrefix(got, want) || len(got) != len(want)+8 {
				t.Errorf("%s: %q", in, got)
			}
		case got != want:
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	if serverDirName("https://ap.example.edu/a") == serverDirName("https://ap.example.edu/b") {
		t.Error("two paths on one host share a directory")
	}
	if serverDirName("http://127.0.0.1:9000") == serverDirName("https://127.0.0.1:9000") {
		t.Error("http and https on one host and port share a directory")
	}
}

// A server's scheme port is no part of its key: enrolled as
// https://h:443 by an older build and as https://h now, it is one
// server, served once.
func TestServerKeyDropsDefaultPort(t *testing.T) {
	if n, _ := NormalizeServer("HTTPS://AP.example.edu:443/"); n != "https://ap.example.edu" {
		t.Fatalf("normalized %q", n)
	}
	if n, _ := NormalizeServer("http://127.0.0.1:80"); n != "http://127.0.0.1" {
		t.Fatalf("normalized %q", n)
	}
	if n, _ := NormalizeServer("https://ap.example.edu:8443"); n != "https://ap.example.edu:8443" {
		t.Fatalf("normalized %q", n)
	}
	path := filepath.Join(t.TempDir(), "credentials.json")
	old := `{"version":1,"current":"https://ap.example.edu:443","entries":{` +
		`"https://ap.example.edu:443":{"refresh_token":"old","persisted_at":"2026-01-01T00:00:00Z"},` +
		`"https://ap.example.edu":{"refresh_token":"new","persisted_at":"2026-06-01T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	store := &CredStore{Path: path}
	all, err := store.List()
	if err != nil || len(all) != 1 || all["https://ap.example.edu"].RefreshToken != "new" {
		t.Fatalf("entries %v %v", all, err)
	}
	if cur, _ := store.Current(); cur != "https://ap.example.edu" {
		t.Fatalf("current %q", cur)
	}
}

// A server that requires a newer agent updates it once, to the newest
// build any enrolled server offers (never one below the minimum), and
// the restart carries every server's session.
func TestServeSelfUpdateNewest(t *testing.T) {
	u := newUpdateFixture(t) // enrolled with u.fs, which requires 99.0.0
	f := newServeFixture(t)
	f.cfg.Store = u.cfg.Store
	f.cfg.Executable, f.cfg.updatePlatform = u.cfg.Executable, u.cfg.updatePlatform
	a, _ := NormalizeServer(u.fs.srv.URL)
	newer, older := newFakeServer(t), newFakeServer(t)
	u.fs.get(func() {
		u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "99.0.0", []byte("a's build"))}}
		u.fs.build = []byte("a's build")
	})
	newer.get(func() {
		newer.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "99.5.0", []byte("the newest build"))}}
		newer.build = []byte("the newest build")
	})
	older.get(func() {
		older.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "98.0.0", []byte("too old"))}}
		older.build = []byte("too old")
	})
	b, c := f.enroll(newer, "rt-b"), f.enroll(older, "rt-c")
	f.serve(ServeOptions{})
	var err error
	select {
	case err = <-f.done:
		f.done <- err
	case <-time.After(20 * time.Second):
		t.Fatalf("no restart\nlog:\n%s", f.logs.String())
	}
	var re *RestartError
	if !errors.As(err, &re) || re.Version != "99.5.0" {
		t.Fatalf("Serve = %v, want a restart into 99.5.0\nlog:\n%s", err, f.logs.String())
	}
	if got, _ := os.ReadFile(u.bin); string(got) != "the newest build" {
		t.Fatalf("the binary is now %q", got)
	}
	for _, s := range []string{a, b, c} {
		if !sessionIDPattern.MatchString(re.Sessions[s]) {
			t.Fatalf("restart sessions %v lack %s", re.Sessions, s)
		}
	}
	if h := holder(newer); h != "" && re.Sessions[b] != h {
		t.Fatalf("b's session %q, held %q", re.Sessions[b], holder(newer))
	}
}

// A runner that stopped for good starts again for new credentials,
// judged by the token it was refused with, not the poller's copy,
// which may hold an enroll's new token already. One whose credentials
// were replaced under it starts again while the server is enrolled.
func TestServeRestartAfterStop(t *testing.T) {
	f := newServeFixture(t)
	s := &supervisor{cfg: f.cfg, opts: ServeOptions{poll: time.Minute}, log: f.cfg.Logger, runners: map[string]*serverRunner{}}
	const server = "https://ap.example.edu"
	if err := f.cfg.Store.Save(server, CredEntry{RefreshToken: "t-new"}); err != nil {
		t.Fatal(err)
	}
	s.entries = map[string]CredEntry{server: {RefreshToken: "t-new"}} // the poller read it first
	stop := func(err error) *serverRunner {
		r := &serverRunner{server: server, running: true, cancel: func() {}, lastToken: "t-old"}
		s.runners[server] = r
		if !s.exited(runnerExit{server: server, err: err}) {
			t.Fatal("not running")
		}
		return r
	}

	r := stop(fmt.Errorf("refresh: %w", siteagent.ErrReauthRequired))
	if r.stoppedToken != "t-old" || !s.restartStopped(r, s.entries[server], time.Now()) {
		t.Fatalf("refused with t-old, the store holding t-new: %+v", r)
	}
	if s.restartStopped(r, CredEntry{RefreshToken: "t-old"}, time.Now()) {
		t.Fatal("restarted with the token refused")
	}

	r = stop(ErrCredentialsReplaced)
	if s.restartStopped(r, CredEntry{RefreshToken: "t-old"}, time.Now()) {
		t.Fatal("restarted within a poll")
	}
	if !s.restartStopped(r, CredEntry{RefreshToken: "t-old"}, time.Now().Add(time.Minute)) {
		t.Fatalf("replaced credentials, the server still enrolled: not restarted: %+v", r)
	}
}

// An agent that ran with --server served that server, whichever is
// current: its old job directories are that server's.
func TestLegacyJobsServerPrefersOnly(t *testing.T) {
	store := testStore(t)
	_ = store.Save("https://a.example.edu", CredEntry{RefreshToken: "x"})
	_ = store.Save("https://b.example.edu", CredEntry{RefreshToken: "y"}) // current
	dir := t.TempDir()
	if got := legacyJobsServer(dir, store, "https://a.example.edu"); got != "https://a.example.edu" {
		t.Fatalf("owner %q", got)
	}
	// Recorded: a later agent without --server keeps it.
	if got := legacyJobsServer(dir, store, ""); got != "https://a.example.edu" {
		t.Fatalf("owner after the record %q", got)
	}
}

// A restart for a self-update waits for the other runners' job tasks
// under way: a submit in sbatch when the update lands finishes, and
// its result reaches its server, before the agent restarts.
func TestServeRestartFinishesTasks(t *testing.T) {
	u := newUpdateFixture(t) // requires 99.0.0
	f := newServeFixture(t)
	lim := noLimits()
	lim.CommandTimeout = time.Minute
	f.cfg.Limiter = newLimiter(lim)
	f.cfg.Executable, f.cfg.updatePlatform = u.cfg.Executable, u.cfg.updatePlatform
	started, release := make(chan struct{}), make(chan struct{})
	f.cfg.SlurmRunner = &scriptRunner{answerCtx: func(ctx context.Context, name string, _ []string) (string, string, error) {
		if name != "sbatch" {
			return "", "", nil
		}
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
		return "4242\n", "", nil
	}}
	fb := newFakeServer(t)
	desc := siteagent.JobDescription{Wrapper: "#!/bin/sh\ntrue\n", Batch: siteagent.BatchDirectives{WalltimeMinutes: 5}}
	task := submitTask(t, "job-key-0001", 1, desc)
	fb.get(func() {
		fb.jobTasks = []siteagent.Task{task}
		fb.taskGiven = true
	})
	f.enroll(fb, "rt-b")
	f.serve(ServeOptions{})
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatalf("no sbatch\nlog:\n%s", f.logs.String())
	}

	// The server that requires an update is enrolled now.
	u.fs.get(func() {
		u.fs.manifest = siteagent.Manifest{Builds: []siteagent.Build{buildEntry("linux-amd64", "99.0.0", []byte("the new build"))}}
		u.fs.build = []byte("the new build")
	})
	a, _ := NormalizeServer(u.fs.srv.URL)
	if err := f.cfg.Store.Save(a, CredEntry{RefreshToken: "rt-0"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the update", f.logs, f.done, func() bool {
		got, _ := os.ReadFile(u.bin)
		return string(got) == "the new build"
	})
	eventually(t, "the drain", f.logs, f.done, func() bool {
		return strings.Contains(f.logs.String(), "finishing the job tasks under way")
	})
	select {
	case err := <-f.done:
		t.Fatalf("restarted with a submit under way: %v", err)
	default:
	}

	close(release)
	if id := batchID(t, waitResult(t, fb, f, "t-job-key-0001").result); id != "4242" {
		t.Fatalf("batch id %q", id)
	}
	select {
	case err := <-f.done:
		f.done <- err
		var re *RestartError
		if !errors.As(err, &re) {
			t.Fatalf("Serve = %v, want a restart", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("no restart after the submit finished\nlog:\n%s", f.logs.String())
	}
}

// A runner trying again after waiting out another agent's lease still
// shows as waiting, with the reason, until the attempt has an outcome:
// a status read between retries must not find it connecting with no
// error. Any outcome, the session up or an error, replaces it.
func TestStandbyRetryStaysWaiting(t *testing.T) {
	const server = "https://ap.example"
	held := "another agent holds cluster login01"
	since := time.Now().Add(-time.Minute)
	for _, c := range []struct {
		name      string
		state     string
		err       error
		wantState string
		wantErr   string
	}{
		{"connecting", stateConnecting, nil, stateWaiting, held},
		{"up", stateUp, nil, stateUp, ""},
		{"retrying", stateRetrying, errors.New("dial: refused"), stateRetrying, "dial: refused"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &supervisor{runners: map[string]*serverRunner{
				server: {server: server, state: stateWaiting, err: held, since: since},
			}}
			r := s.runners[server]
			r.standbyRetry = r.state == stateWaiting // as startLocked sets it
			s.setState(server, c.state, c.err)
			if r.state != c.wantState || r.err != c.wantErr {
				t.Fatalf("after %s: state %q error %q, want %q %q", c.state, r.state, r.err, c.wantState, c.wantErr)
			}
			if c.wantState == stateWaiting && !r.since.Equal(since) {
				t.Errorf("since moved to %v; the wait began at %v", r.since, since)
			}
			// Once the attempt has an outcome, a later connecting is shown.
			s.setState(server, stateConnecting, nil)
			if c.wantState != stateWaiting && r.state != stateConnecting {
				t.Errorf("connecting after %s shows %q", c.state, r.state)
			}
		})
	}
}
