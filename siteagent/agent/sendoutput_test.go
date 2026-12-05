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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// outputServer answers each output PUT with the next status of
// statuses, and reports each body it read on bodies.
func outputServer(t *testing.T, statuses ...int) (*siteagent.Client, chan string) {
	t.Helper()
	bodies := make(chan string, len(statuses)+1)
	next := make(chan int, len(statuses))
	for _, s := range statuses {
		next <- s
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+siteagent.PathAgentJobs+"/{key}/outputs/{n}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		status := http.StatusInternalServerError
		select {
		case status = <-next:
		default:
		}
		if status == http.StatusNoContent {
			w.WriteHeader(status)
		} else {
			writeRefusal(w, status)
		}
		bodies <- string(b)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl := siteagent.NewClient(srv.URL, srv.Client())
	cl.Tokens = siteagent.NewTokenSource(cl, nil, siteagent.Token{AccessToken: "access", Expiry: time.Now().Add(time.Hour)}, nil)
	return cl, bodies
}

// otherConflict, as a status for outputServer or inputServer, is a 409
// that is not a lapsed session.
const otherConflict = 1409

// writeRefusal answers status: 409 is the server's refusal of a session
// not holding the cluster, otherConflict another 409.
func writeRefusal(w http.ResponseWriter, status int) {
	switch status {
	case http.StatusConflict:
		writeJSON(w, status, siteagent.Error{Error: siteagent.ErrorSessionNotHeld, Message: siteagent.SessionNotHeldMessage, Code: status})
	case otherConflict:
		writeJSON(w, http.StatusConflict, siteagent.Error{Error: "Conflict", Message: "The job is not being submitted (it is running)", Code: http.StatusConflict})
	default:
		writeJSON(w, status, siteagent.Error{Error: http.StatusText(status), Message: "refused", Code: status})
	}
}

// sendOutputTask is a job.send_output task for a job directory holding
// the output "out" with contents body.
func sendOutputTask(t *testing.T, base, body string) siteagent.Task {
	t.Helper()
	dir := filepath.Join(base, "job-key-0001")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(body))
	raw, _ := json.Marshal(siteagent.JobSendOutputTask{Key: "job-key-0001", Transfer: "tr-1",
		Output: siteagent.OutputFile{N: 0, Name: "out", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}})
	return siteagent.Task{ID: "t-send", Kind: siteagent.TaskJobSendOutput, Payload: raw, Attempt: 1,
		LeaseExpires: time.Now().Add(10 * time.Minute)}
}

// A send refused because the session lapsed goes again, the whole
// file, once the runner has the session back.
func TestSendOutputWaitsForALapsedSession(t *testing.T) {
	base := t.TempDir()
	cl, bodies := outputServer(t, http.StatusConflict, http.StatusNoContent)
	m := testManager(cl, nil, base)
	done := make(chan siteagent.TaskResult, 1)
	go func() { done <- m.handle(t.Context(), sendOutputTask(t, base, "stdout text\n")) }()

	if b := <-bodies; b != "stdout text\n" {
		t.Fatalf("first send: %q", b)
	}
	m.sessionOpened()
	select {
	case b := <-bodies:
		if b != "stdout text\n" {
			t.Fatalf("second send: %q", b)
		}
	case res := <-done:
		t.Fatalf("the send ended without going again: %+v", res)
	}
	if res := <-done; !res.OK {
		t.Fatalf("result: %+v", res)
	}
}

// Other refusals are not waited on; a lapse that outlasts the wait
// ends the send with the refusal.
func TestSendOutputDoesNotWaitOnOtherRefusals(t *testing.T) {
	base := t.TempDir()
	cl, bodies := outputServer(t, http.StatusNotFound)
	m := testManager(cl, nil, base)
	if res := m.handle(t.Context(), sendOutputTask(t, base, "x")); res.OK || !strings.Contains(res.Error, "404") {
		t.Fatalf("404: %+v", res)
	}
	if len(bodies) != 1 {
		t.Fatalf("%d sends for a 404", len(bodies))
	}

	// A 409 that is not a lapsed session: another request sends the file.
	cl, bodies = outputServer(t, otherConflict, http.StatusNoContent)
	m = testManager(cl, nil, base)
	if res := m.handle(t.Context(), sendOutputTask(t, base, "x")); res.OK || !strings.Contains(res.Error, "409") {
		t.Fatalf("another 409: %+v", res)
	}
	if len(bodies) != 1 {
		t.Fatalf("%d sends for another 409", len(bodies))
	}

	cl, bodies = outputServer(t, http.StatusConflict, http.StatusConflict)
	m = testManager(cl, nil, base)
	m.sessionLapseWait = time.Millisecond
	if res := m.handle(t.Context(), sendOutputTask(t, base, "x")); res.OK || !strings.Contains(res.Error, "409") {
		t.Fatalf("a lapse with no session: %+v", res)
	}
	if len(bodies) != 1 {
		t.Fatalf("%d sends with no session back", len(bodies))
	}
}

// inputServer answers each input GET with the next status of statuses,
// sending body with a 200, and reports each request on asked.
func inputServer(t *testing.T, body string, statuses ...int) (*siteagent.Client, chan struct{}) {
	t.Helper()
	asked := make(chan struct{}, len(statuses)+1)
	next := make(chan int, len(statuses))
	for _, s := range statuses {
		next <- s
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+siteagent.PathAgentJobs+"/{key}/inputs/{n}", func(w http.ResponseWriter, _ *http.Request) {
		status := http.StatusInternalServerError
		select {
		case status = <-next:
		default:
		}
		asked <- struct{}{}
		if status == http.StatusOK {
			_, _ = io.WriteString(w, body)
			return
		}
		writeRefusal(w, status)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cl := siteagent.NewClient(srv.URL, srv.Client())
	cl.Tokens = siteagent.NewTokenSource(cl, nil, siteagent.Token{AccessToken: "access", Expiry: time.Now().Add(time.Hour)}, nil)
	return cl, asked
}

func submitWithInput(t *testing.T, body string) siteagent.Task {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	return submitTask(t, "job-key-0001", 1, siteagent.JobDescription{
		Wrapper: "#!/bin/sh\nsh analyze.sh\n",
		Inputs:  []siteagent.InputFile{{Name: "analyze.sh", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), Mode: 0o755}},
		Batch:   siteagent.BatchDirectives{WalltimeMinutes: 5},
	})
}

// An input refused because the session lapsed is asked for again once
// the runner has the session back, and the submit goes on.
func TestFetchInputWaitsForALapsedSession(t *testing.T) {
	base := t.TempDir()
	cl, asked := inputServer(t, "echo analyzed\n", http.StatusConflict, http.StatusOK)
	m := testManager(cl, sbatchRunner(), base)
	done := make(chan siteagent.TaskResult, 1)
	go func() { done <- m.handle(t.Context(), submitWithInput(t, "echo analyzed\n")) }()

	<-asked
	m.sessionOpened()
	select {
	case <-asked:
	case res := <-done:
		t.Fatalf("the submit ended without asking again: %+v", res)
	}
	res := <-done
	if id := batchID(t, res); id == "" {
		t.Fatalf("result: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(base, "job-key-0001", "analyze.sh")) //nolint:gosec // the test's own file
	if err != nil || string(got) != "echo analyzed\n" {
		t.Fatalf("input: %q %v", got, err)
	}
}

// A lapse that outlasts the wait fails the submit with the refusal.
func TestFetchInputLapseOutlastsTheWait(t *testing.T) {
	base := t.TempDir()
	cl, asked := inputServer(t, "x", http.StatusConflict, http.StatusConflict)
	m := testManager(cl, sbatchRunner(), base)
	m.sessionLapseWait = time.Millisecond
	if res := m.handle(t.Context(), submitWithInput(t, "x")); res.OK || !strings.Contains(res.Error, "409") {
		t.Fatalf("a lapse with no session: %+v", res)
	}
	if len(asked) != 1 {
		t.Fatalf("%d requests with no session back", len(asked))
	}
}

// A 409 that is not a lapsed session (the job is not being submitted)
// fails the submit at once, without waiting for a session.
func TestFetchInputOtherConflictFails(t *testing.T) {
	base := t.TempDir()
	cl, asked := inputServer(t, "x", otherConflict, http.StatusOK)
	m := testManager(cl, sbatchRunner(), base)
	// A wait would outlast the test.
	m.sessionLapseWait = time.Hour
	res := m.handle(t.Context(), submitWithInput(t, "x"))
	if res.OK || !strings.Contains(res.Error, "not being submitted") {
		t.Fatalf("result: %+v", res)
	}
	if len(asked) != 1 {
		t.Fatalf("%d requests for a final 409", len(asked))
	}
}
