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
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func TestBatchChoiceKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if got := loadBatchChoice(dir); got != "" {
		t.Fatalf("nothing saved, loaded %q", got)
	}
	if err := saveBatchChoice(dir, siteagent.BatchSystemLocal); err != nil {
		t.Fatal(err)
	}
	if got := loadBatchChoice(dir); got != siteagent.BatchSystemLocal {
		t.Fatalf("loaded %q", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, batchChoiceFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("choice file: %v %v", fi, err)
	}
	if err := saveBatchChoice(dir, batchAuto); err != nil {
		t.Fatal(err)
	}
	if got := loadBatchChoice(dir); got != "" {
		t.Fatalf("auto forgot nothing: loaded %q", got)
	}
	if err := saveBatchChoice(dir, ""); err != nil {
		t.Fatalf("forgetting twice: %v", err)
	}
	// A file naming something the agent does not know is no choice.
	if err := os.WriteFile(filepath.Join(dir, batchChoiceFile), []byte("pbs\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := loadBatchChoice(dir); got != "" {
		t.Fatalf("loaded %q from an unknown choice", got)
	}
}

func TestAskYesNo(t *testing.T) {
	for in, want := range map[string]bool{"y\n": true, "YES\n": true, "yes \n": true, "\n": false, "": false, "n\n": false, "sure\n": false} {
		var out bytes.Buffer
		got, err := askYesNo(strings.NewReader(in), &out, "Q? ")
		if err != nil || got != want {
			t.Errorf("answer %q: %v, %v; want %v", in, got, err, want)
		}
		if out.String() != "Q? " {
			t.Errorf("asked %q", out.String())
		}
	}
}

// enrollNoBatch enrolls on a host with no batch system, answering the
// question with ask (nil: no one to ask).
func enrollNoBatch(t *testing.T, ask func(string) (bool, error)) (*EnrollResult, *fakeServer, string, []string) {
	t.Helper()
	fs := newFakeServer(t)
	server, err := NormalizeServer(fs.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	var asked []string
	cfg := Config{
		Server:       server,
		Store:        testStore(t),
		HTTPClient:   fs.srv.Client(),
		Prober:       testProber(newFakeRunner(), map[string]string{"HOME": "/home/alice"}),
		StateDir:     t.TempDir(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Out:          &out,
		pollInterval: 10 * time.Millisecond,
		backoffMax:   50 * time.Millisecond,
		noSession:    true,
	}
	if ask != nil {
		cfg.Ask = func(q string) (bool, error) {
			asked = append(asked, q)
			return ask(q)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := Enroll(ctx, cfg)
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	return res, fs, out.String(), asked
}

// With no batch system, enroll asks before the code is shown; yes
// makes this a local host, and the approval page sees it.
func TestEnrollAsksForLocal(t *testing.T) {
	res, fs, shown, asked := enrollNoBatch(t, func(string) (bool, error) { return true, nil })
	if len(asked) != 1 {
		t.Fatalf("asked %d questions", len(asked))
	}
	if res.BatchSystem != siteagent.BatchSystemLocal {
		t.Fatalf("result batch system %q", res.BatchSystem)
	}
	fs.get(func() {
		if fs.report == nil || fs.report.Platform.BatchSystem != siteagent.BatchSystemLocal {
			t.Fatalf("the approval page got %+v", fs.report)
		}
	})
	if q, code := strings.Index(shown, "No batch system was found"), strings.Index(shown, "WXYZ-1234"); q < 0 || code < 0 || q > code {
		t.Fatalf("the question did not come before the code:\n%s", shown)
	}
}

// No keeps the host without a batch system.
func TestEnrollLocalDeclined(t *testing.T) {
	res, fs, shown, asked := enrollNoBatch(t, func(string) (bool, error) { return false, nil })
	if len(asked) != 1 || res.BatchSystem != "" {
		t.Fatalf("asked %d, result %q", len(asked), res.BatchSystem)
	}
	fs.get(func() {
		if fs.report == nil || fs.report.Platform.BatchSystem != "" {
			t.Fatalf("the approval page got %+v", fs.report)
		}
	})
	if !strings.Contains(shown, "cannot run jobs here until it has one") {
		t.Fatalf("no word on declining:\n%s", shown)
	}
}

// With no one to ask, enroll says how to choose and carries on.
func TestEnrollNoOneToAsk(t *testing.T) {
	res, _, shown, _ := enrollNoBatch(t, nil)
	if res.BatchSystem != "" || !strings.Contains(shown, "--batch-system local") {
		t.Fatalf("result %q, shown:\n%s", res.BatchSystem, shown)
	}
}

// The answer given at enrollment is kept for the agents started later.
func TestEnrollCommandKeepsTheChoice(t *testing.T) {
	fs := newFakeServer(t)
	server, err := NormalizeServer(fs.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	state := t.TempDir()
	cfg := Config{
		Server:       server,
		Store:        testStore(t),
		HTTPClient:   fs.srv.Client(),
		Prober:       testProber(newFakeRunner(), map[string]string{"HOME": "/home/alice"}),
		StateDir:     state,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Out:          &out,
		Ask:          func(string) (bool, error) { return true, nil },
		pollInterval: 10 * time.Millisecond,
		backoffMax:   50 * time.Millisecond,
	}
	d := &Daemon{Dir: state, Exe: "/usr/bin/htcondor-site-agent"}
	if err := enrollCommand(t.Context(), d, cfg, true, "", &out); err != nil {
		t.Fatalf("enroll: %v\n%s", err, out.String())
	}
	if got := loadBatchChoice(state); got != siteagent.BatchSystemLocal {
		t.Fatalf("kept %q", got)
	}
}
