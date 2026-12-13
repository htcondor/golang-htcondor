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
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// podSide is the server's side of a job's file endpoints, as its pod
// sees them with its transfer token.
type podSide struct {
	srv    *httptest.Server
	token  string
	inputs map[int][]byte

	mu      sync.Mutex
	listing *siteagent.PodOutputs
	wanted  []siteagent.WantedOutput
	got     map[string][]byte
	authBad int
	sent    chan string
}

func newPodSide(t *testing.T, key string) *podSide {
	p := &podSide{token: siteagent.TransferTokenPrefix + "abc", inputs: map[int][]byte{}, got: map[string][]byte{},
		sent: make(chan string, 10)}
	mux := http.NewServeMux()
	base := siteagent.PathAgentJobs + "/" + key
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer "+p.token {
			p.mu.Lock()
			p.authBad++
			p.mu.Unlock()
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
			return false
		}
		return true
	}
	mux.HandleFunc("GET "+base+"/inputs/{n}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		n, _ := strconv.Atoi(r.PathValue("n"))
		b, ok := p.inputs[n]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such input"})
			return
		}
		_, _ = w.Write(b)
	})
	mux.HandleFunc("POST "+base+"/outputs", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var l siteagent.PodOutputs
		_ = json.NewDecoder(r.Body).Decode(&l)
		p.mu.Lock()
		p.listing = &l
		// First, one the pod never listed: its first output's place and
		// size, another file.
		if len(l.Outputs) > 0 {
			p.wanted = append(p.wanted, siteagent.WantedOutput{Transfer: "tr-bad", N: 0, Name: "../../etc/passwd",
				Size: l.Outputs[0].Size, SHA256: strings.Repeat("0", 64)})
		}
		for _, o := range l.Outputs {
			p.wanted = append(p.wanted, siteagent.WantedOutput{Transfer: "tr-" + o.Name, N: o.N, Name: o.Name, Size: o.Size, SHA256: o.SHA256})
		}
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET "+base+"/outputs/wanted", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		p.mu.Lock()
		list := p.wanted
		p.wanted = nil
		p.mu.Unlock()
		if len(list) == 0 {
			<-r.Context().Done()
			return
		}
		writeJSON(w, http.StatusOK, siteagent.WantedOutputsResponse{Outputs: list})
	})
	mux.HandleFunc("PUT "+base+"/outputs/{n}", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		b, _ := io.ReadAll(r.Body)
		name := strings.TrimPrefix(r.URL.Query().Get("transfer"), "tr-")
		p.mu.Lock()
		p.got[name] = b
		p.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		p.sent <- name
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func testStager(t *testing.T, p *podSide, man podManifest, jobDir, podInfo string) *stager {
	t.Helper()
	man.Server = p.srv.URL
	s, err := newStager(man, jobDir, podInfo, func() (string, error) { return p.token, nil }, time.Minute,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.poll = 10 * time.Millisecond
	return s
}

// stage-in lays out the job's directory: each input checked, the URL
// inputs fetched, the wrapper written, the credential linked from the
// Secret volume, and everything open to the job's user.
func TestStageIn(t *testing.T) {
	p := newPodSide(t, "job-key-001")
	run := []byte("#!/bin/sh\necho hi\n")
	data := []byte("some data\n")
	p.inputs[0], p.inputs[1] = run, data
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "from the web\n") }))
	defer web.Close()
	man := podManifest{Key: "job-key-001", Generation: 1, Wrapper: "#!/bin/sh\n./run.sh\n", Credential: "idtoken",
		Inputs: []siteagent.InputFile{
			{Name: "run.sh", Size: int64(len(run)), SHA256: hexSHA(run), Mode: 0o700},
			{Name: "data/in.txt", Size: int64(len(data)), SHA256: hexSHA(data), Mode: 0o600},
			{Name: "web.txt", URL: web.URL + "/web.txt"},
			{Name: "idtoken", Size: 4, SHA256: strings.Repeat("0", 64)},
		}}
	dir := t.TempDir()
	if err := testStager(t, p, man, dir, "").stageIn(t.Context()); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"run.sh": string(run), "data/in.txt": string(data), "web.txt": "from the web\n",
		siteagent.WrapperName: man.Wrapper} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want { //nolint:gosec // the test's own directory
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	modes := map[string]os.FileMode{"run.sh": 0o777, "data/in.txt": 0o666, "data": 0o777, siteagent.WrapperName: 0o777}
	for name, want := range modes {
		st, err := os.Stat(filepath.Join(dir, name))
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %v (%v)", name, st.Mode().Perm(), want, err)
		}
	}
	if target, err := os.Readlink(filepath.Join(dir, "idtoken")); err != nil || target != filepath.Join(podCredentialDir, secretCredential) {
		t.Fatalf("credential link %q %v", target, err)
	}

	// An input whose bytes are not the manifest's is refused.
	p.inputs[0] = []byte("#!/bin/sh\nevil\n")
	man.Inputs = man.Inputs[:1]
	man.Credential = ""
	err := testStager(t, p, man, t.TempDir(), "").stageIn(t.Context())
	if err == nil || !strings.Contains(err.Error(), "should be") {
		t.Fatalf("a changed input: %v", err)
	}
	// So is a token the server does not know, at once.
	p.token = "htsjt_other"
	s := testStager(t, p, man, t.TempDir(), "")
	s.tc.Token = func() (string, error) { return "htsjt_wrong", nil }
	if err := s.stageIn(t.Context()); siteagent.StatusOf(err) != http.StatusUnauthorized {
		t.Fatalf("a bad token: %v", err)
	}
}

// The Downward API's annotations file: one key="quoted value" a line.
func TestReadEnded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "annotations")
	raw, _ := json.Marshal(podEndedMark{Generation: 2, State: siteagent.BatchFinished, ExitCode: ptr(1)})
	content := kubeAnnotKey + "=\"job-key-001\"\n" + kubeAnnotEnded + "=" + strconv.Quote(string(raw)) + "\nkubernetes.io/config.seen=\"x\"\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	end, ok := readEnded(path)
	if !ok || end.Generation != 2 || end.State != siteagent.BatchFinished || *end.ExitCode != 1 {
		t.Fatalf("read %+v %v", end, ok)
	}
	if _, ok := readEnded(filepath.Join(t.TempDir(), "none")); ok {
		t.Fatal("read an end from no file")
	}
}

// stage-out waits for the end, lists the outputs, and sends each one
// wanted that it listed; it refuses one it did not.
func TestStageOut(t *testing.T) {
	p := newPodSide(t, "job-key-001")
	dir := t.TempDir()
	files := map[string]string{"run.sh": "#!/bin/sh\n", "out": "stdout\n", "result.txt": "result\n", "new.dat": "new\n",
		siteagent.ExitStatusName: "0\n"}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.Symlink("/htcondor/credential/credential", filepath.Join(dir, "idtoken"))
	man := podManifest{Key: "job-key-001", Generation: 3, Credential: "idtoken",
		Inputs:  []siteagent.InputFile{{Name: "run.sh"}},
		Outputs: siteagent.OutputSpec{Stdout: "out", Files: []string{"result.txt", "missing.txt"}, NewFiles: true}}
	info := filepath.Join(t.TempDir(), "annotations")
	s := testStager(t, p, man, dir, info)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.stageOut(ctx) }()

	// An end of another generation is not this pod's.
	raw, _ := json.Marshal(podEndedMark{Generation: 2, State: siteagent.BatchFinished})
	writeInfo := func(raw []byte) {
		tmp := info + ".tmp"
		_ = os.WriteFile(tmp, []byte(kubeAnnotEnded+"="+strconv.Quote(string(raw))+"\n"), 0o600)
		_ = os.Rename(tmp, info)
	}
	writeInfo(raw)
	raw, _ = json.Marshal(podEndedMark{Generation: 3, State: siteagent.BatchFinished, ExitCode: ptr(0)})
	writeInfo(raw)

	want := map[string]bool{"out": true, "result.txt": true, "new.dat": true}
	for range want {
		select {
		case name := <-p.sent:
			if !want[name] {
				t.Fatalf("sent %q", name)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("outputs were not sent")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if l := p.listing; l == nil || l.Generation != 3 || len(l.Outputs) != 3 || l.Outputs[0].Name != "out" ||
		len(l.Missing) != 1 || l.Missing[0] != "missing.txt" {
		t.Fatalf("listing %+v", p.listing)
	}
	for name := range want {
		if string(p.got[name]) != files[name] {
			t.Errorf("%s: %q", name, p.got[name])
		}
	}
	if _, ok := p.got["bad"]; ok {
		t.Fatal("sent an output the pod did not list")
	}
}

// A job that ended without finishing has no outputs: stage-out lists
// none and stops.
func TestStageOutNotFinished(t *testing.T) {
	p := newPodSide(t, "job-key-001")
	info := filepath.Join(t.TempDir(), "annotations")
	raw, _ := json.Marshal(podEndedMark{Generation: 1, State: siteagent.BatchStopped})
	_ = os.WriteFile(info, []byte(kubeAnnotEnded+"="+strconv.Quote(string(raw))+"\n"), 0o600)
	s := testStager(t, p, podManifest{Key: "job-key-001", Generation: 1}, t.TempDir(), info)
	if err := s.stageOut(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.listing != nil {
		t.Fatal("listed the outputs of a job that did not finish")
	}
}
