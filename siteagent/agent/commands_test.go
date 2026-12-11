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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// enroll and remove against the agent running on this host: this test
// is that agent, holding the pid file and serving in-process. enroll
// adds a server without a session of its own, and the running agent
// opens it; the first server's session is not touched. remove lets one
// go and the other stays. servers and status show each.
func TestEnrollAndRemoveWithAgentRunning(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	a := f.enroll(fa, "rt-a")
	d := &Daemon{Dir: f.cfg.StateDir, Exe: "/usr/bin/htcondor-site-agent"}
	lock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	f.serve(ServeOptions{})
	eventually(t, "the first session", f.logs, f.done, func() bool { return f.state(a) == stateUp })
	first := holder(fa)

	b, _ := NormalizeServer(fb.srv.URL)
	cfg := f.cfg
	cfg.Server = b
	cfg.HTTPClient = fb.srv.Client()
	cfg.pollInterval = 10 * time.Millisecond
	var out syncBuffer
	cfg.Out = &out
	if err := enrollCommand(t.Context(), d, cfg, false, "", &out); err != nil {
		t.Fatalf("enroll: %v\n%s\nlog:\n%s", err, out.String(), f.logs.String())
	}
	if s := out.String(); !strings.Contains(s, "serves it too") || !strings.Contains(s, `It serves cluster "anvil" for alice at `+b) {
		t.Fatalf("enroll said:\n%s", s)
	}
	if ids := sessionIDs(fb); len(ids) != 1 || !ids[holder(fb)] {
		t.Fatalf("the new server saw sessions %v: enroll should leave the session to the running agent", ids)
	}
	if ids := sessionIDs(fa); len(ids) != 1 || !ids[first] {
		t.Fatalf("the first server saw sessions %v; want %q alone", ids, first)
	}

	var buf bytes.Buffer
	if err := serversCommand(d, f.cfg.Store, &buf); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{a, b} {
		if !strings.Contains(buf.String(), s) {
			t.Fatalf("servers:\n%s", buf.String())
		}
	}
	if strings.Count(buf.String(), " up\n") != 2 || !strings.Contains(buf.String(), "anvil") {
		t.Fatalf("servers:\n%s", buf.String())
	}

	buf.Reset()
	if err := removeCommand(t.Context(), d, f.cfg.Store, a, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "no longer serves "+a) {
		t.Fatalf("remove said:\n%s", buf.String())
	}
	if f.state(b) != stateUp {
		t.Fatalf("the other server: %+v", f.status())
	}
	buf.Reset()
	if err := statusCommand(d, f.cfg.Store, "", &buf); err != nil {
		t.Fatal(err)
	}
	if s := buf.String(); strings.Contains(s, a) || !strings.Contains(s, "Server:      "+b) ||
		!strings.Contains(s, "Session:     up") || !strings.Contains(s, "Jobs:        "+filepath.Join(f.cfg.JobsDir, serverDirName(b))) {
		t.Fatalf("status:\n%s", s)
	}
	buf.Reset()
	if err := removeCommand(t.Context(), d, f.cfg.Store, a, &buf); err != nil || !strings.Contains(buf.String(), "not enrolled") {
		t.Fatalf("removing again: %v %s", err, buf.String())
	}
	if err := f.stop(); err != nil {
		t.Fatal(err)
	}
}

// soleServer: enroll and remove without --server mean the one server,
// and ask which when there are several.
func TestSoleServer(t *testing.T) {
	store := testStore(t)
	if _, err := soleServer(store, "enroll"); err == nil || !strings.Contains(err.Error(), "enroll --server") {
		t.Fatalf("no server: %v", err)
	}
	_ = store.Save("https://a.example.edu", CredEntry{RefreshToken: "x"})
	if s, err := soleServer(store, "remove"); err != nil || s != "https://a.example.edu" {
		t.Fatalf("one server: %q %v", s, err)
	}
	_ = store.Save("https://b.example.edu", CredEntry{RefreshToken: "y"})
	if _, err := soleServer(store, "remove"); err == nil || !strings.Contains(err.Error(), "https://a.example.edu and https://b.example.edu") {
		t.Fatalf("two servers: %v", err)
	}
}

// The usage names the new commands, and they take their flags.
func TestUsageAndFlags(t *testing.T) {
	var out, errb bytes.Buffer
	if code := MainPrefixed(nil, []string{"help"}, &out, &errb); code != exitOK {
		t.Fatalf("help: %d", code)
	}
	for _, want := range []string{"servers", "remove --server URL", "serve every enrolled server", "--server URL serves only"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("usage lacks %q:\n%s", want, out.String())
		}
	}
	for _, cmd := range []string{"servers", "remove", "status", "start", "run", "enroll"} {
		if _, _, done := parseCommand(cmd, []string{"--server", "https://ap.example.edu"}, "", &out, &errb); done {
			t.Errorf("%s --server: refused\n%s", cmd, errb.String())
		}
	}
	if _, code, done := parseCommand("servers", []string{"extra"}, "", &out, &errb); !done || code != exitUsage {
		t.Error("servers took an argument")
	}
}

// With nothing enrolled, run and start say to enroll; remove says which
// server it means.
func TestCommandsNotEnrolled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	for _, args := range [][]string{{"start"}, {"run"}, {"remove"}} {
		var out, errb bytes.Buffer
		if code := MainPrefixed(nil, args, &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "enroll") {
			t.Errorf("%v: %d %s", args, code, errb.String())
		}
	}
	// A server named and not enrolled: run exits 4, as it always has.
	var out0, errb0 bytes.Buffer
	if code := MainPrefixed(nil, []string{"run", "--server", "https://ap.example.edu"}, &out0, &errb0); code != exitReenroll ||
		!strings.Contains(errb0.String(), "enroll --server https://ap.example.edu") {
		t.Errorf("run --server: %d %s", code, errb0.String())
	}
	var out, errb bytes.Buffer
	if code := MainPrefixed(nil, []string{"servers"}, &out, &errb); code != exitOK || !strings.Contains(out.String(), "enrolled with no server") {
		t.Errorf("servers: %d %s %s", code, out.String(), errb.String())
	}
	if _, err := os.Stat(filepath.Join(home, "state")); err == nil {
		// Nothing above should have started an agent.
		if pid, ok := (&Daemon{Dir: filepath.Join(home, "state", appDir)}).Running(); ok {
			t.Fatalf("an agent runs (pid %d)", pid)
		}
	}
}

// Re-enrolling a server the running agent was refused by while the
// person approves: the refusal, reported during the approval, is not
// taken for the outcome; the agent serves the new credentials.
func TestEnrollIgnoresStatesFromBeforeTheSave(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	f.enroll(fa, "rt-a") // keeps the agent running when b is refused
	b := f.enroll(fb, "rt-b")
	fb.get(func() { fb.accessTTL = 61 }) // every call refreshes
	d := &Daemon{Dir: f.cfg.StateDir, Exe: "/usr/bin/htcondor-site-agent"}
	lock, err := d.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	f.serve(ServeOptions{})
	eventually(t, "the session", f.logs, f.done, func() bool { return f.state(b) == stateUp })

	// At the first poll the server revokes the agent; the approval
	// waits for the agent to report it stopped.
	fb.get(func() {
		fb.approveAfter = 2
		fb.onDevicePoll = func() {
			fb.get(func() {
				fb.onDevicePoll = nil
				fb.refresh, fb.access = "revoked", map[string]bool{}
			})
			eventually(t, "the refusal", f.logs, f.done, func() bool { return f.state(b) == stateStopped })
		}
	})
	cfg := f.cfg
	cfg.Server, cfg.HTTPClient, cfg.pollInterval = b, fb.srv.Client(), 10*time.Millisecond
	var out syncBuffer
	cfg.Out = &out
	if err := enrollCommand(t.Context(), d, cfg, false, "", &out); err != nil {
		t.Fatalf("enroll: %v\n%s\nlog:\n%s", err, out.String(), f.logs.String())
	}
	if !strings.Contains(out.String(), `It serves cluster "anvil" for alice at `+b) {
		t.Fatalf("enroll said:\n%s\nlog:\n%s", out.String(), f.logs.String())
	}
}

// An agent started while the person approves (by keepalive, say): enroll
// leaves the session to it rather than opening one that holds the
// cluster against it, and does not try to start another.
func TestEnrollWithAgentStartedDuringApproval(t *testing.T) {
	f := newServeFixture(t)
	fa, fb := newFakeServer(t), newFakeServer(t)
	f.enroll(fa, "rt-a")
	d := &Daemon{Dir: f.cfg.StateDir, Exe: "/usr/bin/htcondor-site-agent"}
	var lock *PIDLock
	defer func() { lock.Release() }()
	fb.get(func() {
		fb.onDevicePoll = func() {
			fb.get(func() { fb.onDevicePoll = nil })
			var err error
			if lock, err = d.Lock(); err != nil {
				t.Error(err)
				return
			}
			f.serve(ServeOptions{})
		}
	})
	b, _ := NormalizeServer(fb.srv.URL)
	cfg := f.cfg
	cfg.Server, cfg.HTTPClient, cfg.pollInterval = b, fb.srv.Client(), 10*time.Millisecond
	var out syncBuffer
	cfg.Out = &out
	if err := enrollCommand(t.Context(), d, cfg, false, "", &out); err != nil {
		t.Fatalf("enroll: %v\n%s\nlog:\n%s", err, out.String(), f.logs.String())
	}
	if s := out.String(); !strings.Contains(s, "serves it too") || !strings.Contains(s, `It serves cluster "anvil" for alice at `+b) {
		t.Fatalf("enroll said:\n%s", s)
	}
	if ids := sessionIDs(fb); len(ids) != 1 || !ids[holder(fb)] {
		t.Fatalf("the server saw sessions %v; enroll should have left the session to the agent", ids)
	}
}
