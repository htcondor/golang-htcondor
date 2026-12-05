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
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/bbockelm/golang-gahp/blah"
	"github.com/bbockelm/golang-gahp/blahtest"

	"github.com/htcondor/golang-htcondor/siteagent"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type fakeUsage struct {
	mu   sync.Mutex
	sets []string
	err  error
}

func (u *fakeUsage) SetUsage(_ context.Context, c, p int, rss, img int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.sets = append(u.sets, fmt.Sprintf("%d %d %d %d", c, p, rss, img))
	return u.err
}

type testEnv struct {
	f     *fakeServer
	b     *Backend
	dir   string
	logs  *logBuffer
	usage *fakeUsage
}

func newTestBackend(t *testing.T, f *fakeServer, stateDir string, more ...*fakeServer) *testEnv {
	t.Helper()
	logs := &logBuffer{}
	usage := &fakeUsage{}
	servers := []*siteagent.UserClient{f.client()}
	for _, m := range more {
		servers = append(servers, m.client())
	}
	b, err := New(Config{
		Servers: servers, StateDir: stateDir, Usage: usage, WantedWait: time.Second,
		SubmitWait: time.Second, CancelWait: time.Second,
		Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return &testEnv{f: f, b: b, dir: stateDir, logs: logs, usage: usage}
}

// eventually polls cond until it holds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not %s after 15s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func statusOf(t *testing.T, b *Backend, id string) *classad.ClassAd {
	t.Helper()
	ads, err := b.StatusMany(context.Background(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	ad := ads[id]
	if ad == nil {
		t.Fatalf("no status for %s", id)
	}
	return ad
}

func jobStatus(ad *classad.ClassAd) int64 {
	n, _ := ad.EvaluateAttrInt("JobStatus")
	return n
}

func TestSubmitIsIdempotent(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	blahtest.SubmitIsIdempotent(t, e.b, gridmanagerAd(t, t.TempDir(), ""))
	if f.creates != 2 {
		t.Fatalf("%d remote jobs for one job submitted, cancelled and submitted again", f.creates)
	}
}

func TestSubmitIDAndRefusal(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	ad := gridmanagerAd(t, t.TempDir(), "")
	_, hash, _ := blah.SubmitKey(ad)
	id, err := e.b.Submit(context.Background(), ad)
	if err != nil {
		t.Fatal(err)
	}
	if id != "site/"+f.host()+"/anvil/"+hash || strings.ContainsAny(id, " \t") {
		t.Fatalf("id %q", id)
	}

	// A refusal within the wait fails the submit with the reason.
	f.createState = siteagent.JobRefused
	ad2 := gridmanagerAd(t, t.TempDir(), `; JobDirectory = "home_bl_x_y_9.0_1"`)
	_, err = e.b.Submit(context.Background(), ad2)
	if err == nil || !strings.Contains(err.Error(), `Cluster "anvil" refused the job: sbatch: error: invalid partition`) {
		t.Fatalf("refused submit: %v", err)
	}
	// A cluster the user does not have.
	ad3 := gridmanagerAd(t, t.TempDir(), `; SiteCluster = "bridges"; JobDirectory = "home_bl_x_y_10.0_1"`)
	if _, err := e.b.Submit(context.Background(), ad3); err == nil || !strings.Contains(err.Error(), `no cluster named "bridges"`) {
		t.Fatalf("unknown cluster: %v", err)
	}
}

// The GAHP sends only what its manifest lists: a request for another
// input number, a different name, size or digest, a job it did not
// submit, or a file outside the job's Iwd is refused, and nothing is
// sent.
func TestWantedSendsOnlyTheManifest(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	iwd := t.TempDir()
	id, err := e.b.Submit(context.Background(), gridmanagerAd(t, iwd, ""))
	if err != nil {
		t.Fatal(err)
	}
	j := f.job(id)
	in := j.desc.Inputs[1] // data.csv
	good := siteagent.WantedInput{Transfer: "t-good", Cluster: "anvil", Key: j.view.Key, N: 1, Name: in.Name, Size: in.Size, SHA256: in.SHA256}

	bad := map[string]siteagent.WantedInput{}
	w := good
	w.N, w.Transfer = 7, "t-n"
	bad["an input number past the manifest"] = w
	w = good
	w.N, w.Transfer = -1, "t-neg"
	bad["a negative input number"] = w
	w = good
	w.Name, w.Transfer = "../../etc/passwd", "t-name"
	bad["another name"] = w
	w = good
	w.Size, w.Transfer = 1<<20, "t-size"
	bad["another size"] = w
	w = good
	w.SHA256, w.Transfer = strings.Repeat("0", 64), "t-sum"
	bad["another digest"] = w
	w = good
	w.N, w.Name, w.Size, w.SHA256, w.Transfer = 2, "ref.fa", 0, "", "t-url"
	bad["the URL input"] = w
	w = good
	w.Key, w.Transfer = "someoneelsesjob1", "t-key"
	bad["another job"] = w
	w = good
	w.Cluster, w.Transfer = "bridges", "t-cluster"
	bad["another cluster"] = w
	for what, w := range bad {
		if p, err := e.b.InputPath(f.host(), w); err == nil {
			t.Errorf("%s: would send %s", what, p)
		}
	}
	if p, err := e.b.InputPath("other.example.org", good); err == nil {
		t.Errorf("another server's job: would send %s", p)
	}
	if p, err := e.b.InputPath(f.host(), good); err != nil || p != filepath.Join(iwd, "data.csv") {
		t.Fatalf("the listed input: %q %v", p, err)
	}

	// Through the server: the bad requests send nothing, the good one
	// sends the file.
	for _, w := range bad {
		f.want(w)
	}
	f.want(good)
	eventually(t, "the listed input sent", func() bool { _, ok := f.got(id, 1); return ok })
	time.Sleep(200 * time.Millisecond)
	if got, _ := f.got(id, 1); string(got) != "a,b\n1,2\n" {
		t.Fatalf("sent %q", got)
	}
	// What was received, whatever the number of sends (a want stands
	// until its input arrives, so the listed one may go twice): the
	// listed input of this job and nothing else.
	f.mu.Lock()
	for job, inputs := range f.received {
		for n := range inputs {
			if job != f.sid(id) || n != 1 {
				t.Errorf("input %d of %s was sent; only the listed one should be", n, job)
			}
		}
	}
	f.mu.Unlock()
	if !strings.Contains(e.logs.String(), "refused to send an input") {
		t.Fatalf("refusals were not logged:\n%s", e.logs.String())
	}
}

// A record whose input lies outside its Iwd (a state file tampered with,
// or a bug in the translation) is still refused when asked for.
func TestWantedRefusesOutsideTheIwd(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	outside := filepath.Join(t.TempDir(), "secret")
	writeFile(t, outside, "secret", 0o600)
	iwd := t.TempDir()
	r := &jobRecord{Server: f.host(), Cluster: "anvil", Key: "tampered1", Iwd: iwd, Created: time.Now(), AwaitingInputs: true,
		Inputs: []recordInput{{Name: "secret", Path: outside, Size: 6, SHA256: "2bb80d537b1da3e38bd30361aa855686bde0eacd7162fef6a25fe97bf527a25b"}}}
	e.b.mu.Lock()
	e.b.records[r.id()] = r
	e.b.mu.Unlock()
	w := siteagent.WantedInput{Transfer: "t", Cluster: "anvil", Key: "tampered1", N: 0, Name: "secret", Size: 6, SHA256: r.Inputs[0].SHA256}
	if p, err := e.b.InputPath(f.host(), w); err == nil || !strings.Contains(err.Error(), "outside the job's directory") {
		t.Fatalf("sent %q (%v)", p, err)
	}
	r.Inputs[0].Path = filepath.Join(iwd, "..", filepath.Base(filepath.Dir(outside)), "secret")
	if p, err := e.b.InputPath(f.host(), w); err == nil {
		t.Fatalf("sent %q through ..", p)
	}
	// The executable may be anywhere.
	r.Executable = outside
	r.Inputs[0].Path = outside
	if _, err := e.b.InputPath(f.host(), w); err != nil {
		t.Fatalf("the executable: %v", err)
	}
}

func TestOutputPathConfined(t *testing.T) {
	iwd := t.TempDir()
	r := &jobRecord{Iwd: iwd, Outputs: map[string]string{StdoutName: filepath.Join(iwd, "out.txt"),
		"evil": filepath.Join(iwd, "..", "evil")}, NewFiles: true, Remaps: map[string]string{"r": "../r", "ok": "sub/ok"}}
	for name, want := range map[string]string{
		StdoutName: filepath.Join(iwd, "out.txt"),
		"new.dat":  filepath.Join(iwd, "new.dat"),
		"ok":       filepath.Join(iwd, "sub", "ok"),
	} {
		if got, err := r.OutputPath(name); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"evil", "r", "a/b", "../x", "..", ".htcondor_job.sh", ""} {
		if got, err := r.OutputPath(name); err == nil {
			t.Errorf("%q would be written to %s", name, got)
		}
	}
	r.NewFiles = false
	if got, err := r.OutputPath("new.dat"); err == nil {
		t.Errorf("an undeclared output would be written to %s", got)
	}
}

func TestStatusAndOutputs(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	iwd := t.TempDir()
	id, err := e.b.Submit(context.Background(), gridmanagerAd(t, iwd, `; TransferOutput = "res.dat"; TransferOutputRemaps = "res.dat = results/res.dat"`))
	if err != nil {
		t.Fatal(err)
	}
	if st := jobStatus(statusOf(t, e.b, id)); st != 1 {
		t.Fatalf("queued job reports %d", st)
	}
	f.set(id, func(j *fakeJob) { j.view.State = siteagent.JobRunning; j.view.Ad.BatchJobID = "1001" })
	ad := statusOf(t, e.b, id)
	if jobStatus(ad) != 2 {
		t.Fatalf("running: %s", ad)
	}
	if v, _ := ad.EvaluateAttrString("BatchJobId"); v != "1001" {
		t.Fatalf("running: %s", ad)
	}

	f.finish(id, 3, map[string]string{StdoutName: "out\n", StderrName: "err\n", "res.dat": "result",
		"../../escape": "x", "extra.dat": "y"}, StdoutName, StderrName, "res.dat", "../../escape", "extra.dat")
	ad = statusOf(t, e.b, id)
	if jobStatus(ad) != 2 {
		t.Fatalf("finished, outputs not fetched: %s", ad)
	}
	if _, ok := ad.Lookup("ExitCode"); ok {
		t.Fatalf("exit code reported before the outputs are in place: %s", ad)
	}
	eventually(t, "outputs in place", func() bool { return jobStatus(statusOf(t, e.b, id)) == 4 })
	ad = statusOf(t, e.b, id)
	code, _ := ad.EvaluateAttrInt("ExitCode")
	rss, _ := ad.EvaluateAttrInt("ResidentSetSize")
	wall, _ := ad.EvaluateAttrReal("RemoteWallClockTime")
	cpus, _ := ad.EvaluateAttrInt("CpusProvisioned")
	if code != 3 || rss != 51200 || wall != 12 || cpus != 4 {
		t.Fatalf("completed: %s", ad)
	}
	for name, want := range map[string]string{"out.txt": "out\n", "err.txt": "err\n", "results/res.dat": "result"} {
		got, err := os.ReadFile(filepath.Join(iwd, name)) //nolint:gosec // the test's own directory
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	for _, p := range []string{filepath.Join(iwd, "..", "..", "escape"), filepath.Join(iwd, "extra.dat")} {
		if _, err := os.Stat(p); err == nil {
			t.Fatalf("%s was written", p)
		}
	}
	e.usage.mu.Lock()
	sets := e.usage.sets
	e.usage.mu.Unlock()
	if len(sets) != 1 || sets[0] != "123 4 51200 51200" {
		t.Fatalf("usage set %v", sets)
	}
	// Reporting 4 cleans up the remote job; it still reports 4.
	eventually(t, "cleaned up", func() bool { return f.job(id).view.State == siteagent.JobCleaned })
	if st := jobStatus(statusOf(t, e.b, id)); st != 4 {
		t.Fatalf("after clean-up: %d", st)
	}
	// Once the server forgets it, the record answers.
	f.forget(id)
	if st := jobStatus(statusOf(t, e.b, id)); st != 4 {
		t.Fatalf("after the server forgot it: %d", st)
	}
}

func TestStatusHolds(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	submit := func(extra string) string {
		id, err := e.b.Submit(context.Background(), gridmanagerAd(t, t.TempDir(), extra))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	walltime := submit(`; JobDirectory = "home_bl_a_b_1.0_1"`)
	f.set(walltime, func(j *fakeJob) {
		j.view.State = siteagent.JobHeld
		j.view.Ad.HoldReason = "Ran past its batch_runtime of 1 minute; Slurm ended it (TIMEOUT)."
		j.view.Ad.HoldReasonCode = siteagent.HoldCodeJobExecuteExceeded
	})
	ad := statusOf(t, e.b, walltime)
	code, _ := ad.EvaluateAttrInt("HoldReasonCode")
	reason, _ := ad.EvaluateAttrString("HoldReason")
	if jobStatus(ad) != 5 || code != 47 || !strings.Contains(reason, "TIMEOUT") {
		t.Fatalf("walltime: %s", ad)
	}

	missing := submit(`; JobDirectory = "home_bl_a_b_2.0_1"; TransferOutput = "must.dat"`)
	f.finish(missing, 0, map[string]string{StdoutName: "x"}, StdoutName)
	statusOf(t, e.b, missing)
	eventually(t, "held for the missing output", func() bool { return jobStatus(statusOf(t, e.b, missing)) == 5 })
	ad = statusOf(t, e.b, missing)
	code, _ = ad.EvaluateAttrInt("HoldReasonCode")
	reason, _ = ad.EvaluateAttrString("HoldReason")
	if code != siteagent.HoldCodeTransferOutputError || !strings.Contains(reason, "must.dat") {
		t.Fatalf("missing output: %s", ad)
	}

	removed := submit(`; JobDirectory = "home_bl_a_b_3.0_1"`)
	f.set(removed, func(j *fakeJob) { j.view.State = siteagent.JobRemoved })
	if st := jobStatus(statusOf(t, e.b, removed)); st != 3 {
		t.Fatalf("removed at the site: %d", st)
	}

	refused := submit(`; JobDirectory = "home_bl_a_b_4.0_1"`)
	f.set(refused, func(j *fakeJob) {
		j.view.State, j.view.Ad.HoldReason = siteagent.JobRefused, "the agent refused it"
	})
	ad = statusOf(t, e.b, refused)
	reason, _ = ad.EvaluateAttrString("HoldReason")
	if jobStatus(ad) != 5 || reason != "the agent refused it" {
		t.Fatalf("refused later: %s", ad)
	}

	if _, err := e.b.Status(context.Background(), "site/anvil/nosuchjob1"); err == nil {
		t.Fatal("an unknown job has a status")
	}
	if _, err := e.b.Status(context.Background(), "not an id"); err == nil {
		t.Fatal("a malformed id has a status")
	}
}

func TestCancelHoldRelease(t *testing.T) {
	f := newFakeServer(t)
	e := newTestBackend(t, f, t.TempDir())
	id, err := e.b.Submit(context.Background(), gridmanagerAd(t, t.TempDir(), ""))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.b.Hold(context.Background(), id); err != nil || f.job(id).view.State != siteagent.JobHeld {
		t.Fatalf("hold: %v %s", err, f.job(id).view.State)
	}
	if err := e.b.Resume(context.Background(), id); err != nil || f.job(id).view.State != siteagent.JobQueued {
		t.Fatalf("release: %v", err)
	}
	if err := e.b.Cancel(context.Background(), id); err != nil || f.job(id).view.State != siteagent.JobCleaned {
		t.Fatalf("cancel: %v", err)
	}
	// Cancelling again, or a job the server forgot, succeeds.
	if err := e.b.Cancel(context.Background(), "site/anvil/forgotten1"); err != nil {
		t.Fatalf("cancel of an unknown job: %v", err)
	}
	if err := e.b.Ping(context.Background(), "site"); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

// A GAHP started again with the same state directory answers for the
// jobs the one before it submitted: their inputs, and their outputs.
func TestRestartRecovery(t *testing.T) {
	f := newFakeServer(t)
	state := t.TempDir()
	first := newTestBackend(t, f, state)
	iwd := t.TempDir()
	id, err := first.b.Submit(context.Background(), gridmanagerAd(t, iwd, ""))
	if err != nil {
		t.Fatal(err)
	}
	first.b.Close()

	second := newTestBackend(t, f, state)
	// Its wanted loop starts by itself, for a job that may want inputs.
	f.wantAll(id)
	eventually(t, "inputs sent by the new GAHP", func() bool {
		_, a := f.got(id, 0)
		_, b := f.got(id, 1)
		return a && b
	})
	if got, _ := f.got(id, 0); string(got) != "#!/bin/sh\necho hi\n" {
		t.Fatalf("executable sent as %q", got)
	}
	f.finish(id, 0, map[string]string{StdoutName: "o", "new.dat": "n"}, StdoutName, "new.dat")
	statusOf(t, second.b, id)
	eventually(t, "outputs in place", func() bool { return jobStatus(statusOf(t, second.b, id)) == 4 })
	if got, err := os.ReadFile(filepath.Join(iwd, "new.dat")); err != nil || string(got) != "n" { //nolint:gosec // the test's own directory
		t.Fatalf("new file: %q %v", got, err)
	}
	// A third, after the job ended, still answers from its record.
	second.b.Close()
	f.forget(id)
	third := newTestBackend(t, f, state)
	if st := jobStatus(statusOf(t, third.b, id)); st != 4 {
		t.Fatalf("third GAHP: %d", st)
	}
}

func TestDigestCache(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	writeFile(t, p, "hello", 0o644)
	c := &digestCache{path: filepath.Join(dir, "digests.json")}
	_, _, a, err := c.Sum(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, b, _ := c.Sum(p); b != a || c.Hashed() != 1 {
		t.Fatalf("hashed %d times", c.Hashed())
	}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	// Another process reads the saved cache.
	c2 := &digestCache{path: c.path}
	if _, _, b, _ := c2.Sum(p); b != a || c2.Hashed() != 0 {
		t.Fatalf("a new cache hashed %d times", c2.Hashed())
	}
	// A changed file is read again.
	time.Sleep(10 * time.Millisecond)
	writeFile(t, p, "hello, world", 0o644)
	if _, _, b, _ := c2.Sum(p); b == a || c2.Hashed() != 1 {
		t.Fatalf("a changed file: %s, hashed %d", b, c2.Hashed())
	}
}

func TestUnavailable(t *testing.T) {
	b, err := New(Config{StateDir: t.TempDir(), Unavailable: errors.New("SITE_GAHP_SERVERS is not set")})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Ping(context.Background(), "site"); err != nil {
		t.Fatalf("ping: %v", err)
	}
	if _, err := b.Submit(context.Background(), gridmanagerAd(t, t.TempDir(), "")); err == nil ||
		!strings.Contains(err.Error(), "SITE_GAHP_SERVERS is not set") {
		t.Fatalf("submit: %v", err)
	}
	if _, err := b.Status(context.Background(), "site/anvil/abcdefgh1"); err == nil ||
		!strings.Contains(err.Error(), "SITE_GAHP_SERVERS is not set") {
		t.Fatalf("status: %v", err)
	}
}
