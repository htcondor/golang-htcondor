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
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/golang-gahp/blah"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func TestNormalizeServerURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://ap.example.org":            "https://ap.example.org",
		"HTTPS://AP.Example.ORG/":           "https://ap.example.org",
		"https://ap.example.org:443/api//":  "https://ap.example.org/api",
		"http://ap.example.org:80":          "http://ap.example.org",
		"http://ap.example.org:8080/":       "http://ap.example.org:8080",
		"https://ap.example.org:80":         "https://ap.example.org:80",
		"  https://ap.example.org/htc  ":    "https://ap.example.org/htc",
		"http://[::1]:8080":                 "http://[::1]:8080",
		"https://[2001:DB8::1]/":            "https://[2001:db8::1]",
		"https://ap.example.org/a%20b/":     "https://ap.example.org/a%20b",
		"https://ap.example.org:8443/x/y/z": "https://ap.example.org:8443/x/y/z",
	} {
		got, err := NormalizeServerURL(raw)
		if err != nil || got != want {
			t.Errorf("NormalizeServerURL(%q) = %q %v, want %q", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "ftp://ap.example.org", "ap.example.org", "https://", "https:///path",
		"https://user@ap.example.org", "https://user:pw@ap.example.org", "https://ap.example.org/?x=1",
		"https://ap.example.org/?", "https://ap.example.org/#top", "https://ap.example.org#", "mailto:x@example.org",
		"https://ap example.org"} {
		if got, err := NormalizeServerURL(bad); err == nil {
			t.Errorf("NormalizeServerURL(%q) accepted: %q", bad, got)
		}
	}
	if h := ServerHost("https://ap.example.org:8443/api"); h != "ap.example.org:8443" {
		t.Errorf("ServerHost = %q", h)
	}
}

func TestParseServers(t *testing.T) {
	got, err := ParseServers(" https://ap.example.org/, https://hub.example.org:8443\n\thttp://localhost:8080 ,")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "https://ap.example.org https://hub.example.org:8443 http://localhost:8080" {
		t.Fatalf("ParseServers = %q", got)
	}
	for raw, want := range map[string]string{
		"":    "no server URLs",
		" , ": "no server URLs",
		"https://a.example.org, https://a.example.org/dev": "the same host a.example.org",
		"https://a.example.org, https://A.example.org:443": "the same host a.example.org",
		"https://a.example.org, https://u@b.example.org":   "user name",
		"https://a.example.org, https://b.example.org?x=1": "query",
		"https://a.example.org, gopher://b.example.org":    "not an http or https URL",
	} {
		if _, err := ParseServers(raw); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseServers(%q): %v, want %q", raw, err, want)
		}
	}
}

func TestNewRefusesServersWithOneHost(t *testing.T) {
	a := siteagent.NewUserClient("https://ap.example.org", nil, nil)
	b := siteagent.NewUserClient("https://AP.example.org/dev", nil, nil)
	if _, err := New(Config{StateDir: t.TempDir(), Servers: []*siteagent.UserClient{a, b}}); err == nil {
		t.Fatal("two servers with one host accepted")
	}
	c := siteagent.NewUserClient("https://u@ap.example.org", nil, nil)
	if _, err := New(Config{StateDir: t.TempDir(), Servers: []*siteagent.UserClient{c}}); err == nil {
		t.Fatal("a server URL with a user accepted")
	}
}

// Each job goes to the server it names, the first when it names none,
// and everything after the submit follows it there.
func TestJobsGoToTheirServer(t *testing.T) { //nolint:gocyclo // one job on each server, step by step
	f1, f2 := newFakeServer(t), newFakeServer(t)
	e := newTestBackend(t, f1, t.TempDir(), f2)
	ctx := context.Background()

	idA, err := e.b.Submit(ctx, gridmanagerAd(t, t.TempDir(), `; JobDirectory = "home_bl_x_y_1.0_1"`))
	if err != nil {
		t.Fatal(err)
	}
	// Written differently from the list: same server.
	named := "HTTP" + strings.TrimPrefix(f2.ts.URL, "http") + "/"
	idB, err := e.b.Submit(ctx, gridmanagerAd(t, t.TempDir(), `; JobDirectory = "home_bl_x_y_2.0_1"; SiteServer = "`+named+`"`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(idA, "site/"+f1.host()+"/anvil/") || !strings.HasPrefix(idB, "site/"+f2.host()+"/anvil/") {
		t.Fatalf("ids %q %q", idA, idB)
	}
	if f1.job(idA) == nil || f2.job(idB) == nil || f1.job(idB) != nil || f2.job(idA) != nil || f1.creates != 1 || f2.creates != 1 {
		t.Fatalf("created on the wrong server: %d on the first, %d on the second", f1.creates, f2.creates)
	}

	// Inputs: each server's wanted poll, for its own jobs.
	f1.wantAll(idA)
	f2.wantAll(idB)
	eventually(t, "inputs sent to both servers", func() bool {
		_, a := f1.got(idA, 1)
		_, b := f2.got(idB, 1)
		return a && b
	})

	// One bulk status call to each server, with its own jobs.
	s1, s2 := f1.count("status"), f2.count("status")
	f2.set(idB, func(j *fakeJob) { j.view.State = siteagent.JobRunning })
	ads, err := e.b.StatusMany(ctx, []string{idA, idB})
	if err != nil {
		t.Fatal(err)
	}
	if jobStatus(ads[idA]) != 1 || jobStatus(ads[idB]) != 2 {
		t.Fatalf("statuses %v", ads)
	}
	if f1.count("status") != s1+1 || f2.count("status") != s2+1 {
		t.Fatalf("status calls: %d to the first, %d to the second", f1.count("status")-s1, f2.count("status")-s2)
	}
	if ad, err := e.b.Status(ctx, idB); err != nil || jobStatus(ad) != 2 {
		t.Fatalf("status of the second's job: %v", err)
	}

	// Hold, release and cancel go to the job's server.
	if err := e.b.Hold(ctx, idB); err != nil || f2.job(idB).view.State != siteagent.JobHeld || f1.count("hold") != 0 {
		t.Fatalf("hold: %v", err)
	}
	if err := e.b.Resume(ctx, idB); err != nil || f2.job(idB).view.State != siteagent.JobQueued || f1.count("release") != 0 {
		t.Fatalf("release: %v", err)
	}
	if err := e.b.Cancel(ctx, idB); err != nil || f2.job(idB).view.State != siteagent.JobCleaned || f1.count("delete") != 0 {
		t.Fatalf("cancel: %v", err)
	}

	// Outputs come from the job's server.
	f1.finish(idA, 0, map[string]string{StdoutName: "o"}, StdoutName)
	statusOf(t, e.b, idA)
	eventually(t, "the first's job complete", func() bool { return jobStatus(statusOf(t, e.b, idA)) == 4 })
	if f1.count("output") == 0 || f2.count("output") != 0 {
		t.Fatalf("outputs fetched: %d from the first, %d from the second", f1.count("output"), f2.count("output"))
	}

	// An id naming a server not listed is not sent anywhere.
	if _, err := e.b.Status(ctx, "site/elsewhere.example.org/anvil/abcdefgh1"); err == nil ||
		!strings.Contains(err.Error(), "not one of this access point's site servers") {
		t.Fatalf("status of an unlisted server's job: %v", err)
	}
}

// A job naming a server not in the list is held, and that server is
// never contacted.
func TestUnlistedServerIsRefused(t *testing.T) {
	f1, f2, other := newFakeServer(t), newFakeServer(t), newFakeServer(t)
	e := newTestBackend(t, f1, t.TempDir(), f2)
	for _, named := range []string{other.ts.URL, "https://elsewhere.example.org", "not a url",
		strings.Replace(f2.ts.URL, "http://", "http://user@", 1), f2.ts.URL + "/?x=1", f2.ts.URL + "/api"} {
		_, err := e.b.Submit(context.Background(), gridmanagerAd(t, t.TempDir(), `; SiteServer = "`+named+`"`))
		var be *blah.Error
		if err == nil || !errors.As(err, &be) || be.Code != 1 ||
			!strings.Contains(err.Error(), "is not one of this access point's site servers (SITE_GAHP_SERVERS: "+f1.ts.URL+", "+f2.ts.URL+")") {
			t.Errorf("SiteServer %q: %v", named, err)
		}
	}
	if n := other.total(); n != 0 {
		t.Fatalf("the unlisted server got %d requests", n)
	}
	if f1.creates != 0 || f2.creates != 0 {
		t.Fatalf("created %d and %d jobs", f1.creates, f2.creates)
	}
}

// An id from before ids named the server is the first server's.
func TestLegacyIDGoesToTheFirstServer(t *testing.T) {
	f1, f2 := newFakeServer(t), newFakeServer(t)
	e := newTestBackend(t, f1, t.TempDir(), f2)
	ctx := context.Background()
	id, err := e.b.Submit(ctx, gridmanagerAd(t, t.TempDir(), ""))
	if err != nil {
		t.Fatal(err)
	}
	legacy := f1.sid(id)
	if strings.Count(legacy, "/") != 2 {
		t.Fatalf("legacy id %q", legacy)
	}
	f1.set(id, func(j *fakeJob) { j.view.State = siteagent.JobRunning })
	ads, err := e.b.StatusMany(ctx, []string{legacy})
	if err != nil || jobStatus(ads[legacy]) != 2 {
		t.Fatalf("bulk status of the legacy id: %v %v", ads, err)
	}
	if ad, err := e.b.Status(ctx, legacy); err != nil || jobStatus(ad) != 2 {
		t.Fatalf("status of the legacy id: %v", err)
	}
	if err := e.b.Cancel(ctx, legacy); err != nil || f1.job(id).view.State != siteagent.JobCleaned {
		t.Fatalf("cancel of the legacy id: %v", err)
	}
	if n := f2.total(); n != 0 {
		t.Fatalf("the second server got %d requests", n)
	}
	// The cancel marked the record, under its full id.
	e.b.mu.Lock()
	r := e.b.records[id]
	e.b.mu.Unlock()
	if r == nil || !r.Cancelled {
		t.Fatalf("record %+v", r)
	}
}

// A GAHP started again routes each recorded job to its own server; a
// record from before records named their server is the first's, and
// moves when saved.
func TestRecordsKeepTheirServer(t *testing.T) {
	f1, f2 := newFakeServer(t), newFakeServer(t)
	state := t.TempDir()
	first := newTestBackend(t, f1, state, f2)
	iwd := t.TempDir()
	id, err := first.b.Submit(context.Background(), gridmanagerAd(t, iwd, `; SiteServer = "`+f2.ts.URL+`"`))
	if err != nil {
		t.Fatal(err)
	}
	first.b.Close()
	if _, err := os.Stat(filepath.Join(state, "records", f2.host(), "anvil", f2.job(id).view.Key+".json")); err != nil {
		t.Fatalf("the record: %v", err)
	}

	// A legacy record, of a job that ended.
	liwd := t.TempDir()
	writeFile(t, filepath.Join(liwd, "in.txt"), "legacy", 0o644)
	exit := 0
	old := jobRecord{Cluster: "anvil", Key: "legacyjob1", Iwd: liwd, Created: time.Now(), Updated: time.Now(),
		AwaitingInputs: true, OutputsDone: true, Outputs: map[string]string{},
		Inputs: []recordInput{{Name: "in.txt", Path: filepath.Join(liwd, "in.txt"), Size: 6,
			SHA256: "1ac6b0a2b8f4d5fdc6c1e5e4ed0b4b43ab2bbcfd3ce5e0f4e4ab1dd2d2e3d5ab"}},
		Final: &siteagent.StatusAd{JobStatus: siteagent.StatusCompleted, ExitCode: &exit}}
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"server"`) {
		t.Fatalf("a legacy record names a server: %s", raw)
	}
	legacyFile := filepath.Join(state, "jobs", "anvil", "legacyjob1.json")
	writeFile(t, legacyFile, string(raw), 0o600)

	second := newTestBackend(t, f1, state, f2)
	f2.wantAll(id)
	eventually(t, "inputs sent to the job's server", func() bool {
		_, a := f2.got(id, 0)
		_, b := f2.got(id, 1)
		return a && b
	})
	if len(f1.received) != 0 {
		t.Fatalf("inputs sent to the first server: %v", f1.received)
	}

	w := siteagent.WantedInput{Cluster: "anvil", Key: "legacyjob1", N: 0, Name: "in.txt", Size: 6, SHA256: old.Inputs[0].SHA256}
	if _, err := second.b.InputPath(f1.host(), w); err != nil {
		t.Fatalf("the legacy record is not the first server's: %v", err)
	}
	if _, err := second.b.InputPath(f2.host(), w); err == nil {
		t.Fatal("the legacy record is the second server's too")
	}
	legacyID := "site/anvil/legacyjob1"
	if st := jobStatus(statusOf(t, second.b, legacyID)); st != 4 {
		t.Fatalf("the legacy job's final status: %d", st)
	}
	second.b.markCancelled(siteagent.GridJobID(f1.host(), "anvil", "legacyjob1"))
	if _, err := os.Stat(legacyFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the legacy record was not moved: %v", err)
	}
	moved, err := os.ReadFile(filepath.Join(state, "records", f1.host(), "anvil", "legacyjob1.json")) //nolint:gosec // the test's own directory
	if err != nil || !strings.Contains(string(moved), `"server": "`+f1.host()+`"`) {
		t.Fatalf("the moved record: %s %v", moved, err)
	}
}
