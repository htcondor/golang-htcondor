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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// fakeServer is the job endpoints of the API server, in memory: enough
// to drive the GAHP. Tests move jobs between states themselves.
type fakeServer struct {
	t  *testing.T
	ts *httptest.Server

	mu       sync.Mutex
	clusters map[string]bool
	jobs     map[string]*fakeJob // by id
	// createState is the state a new job is in when the create
	// answers.
	createState string
	// wanted is what the next transfers/wanted poll returns.
	wanted   []siteagent.WantedInput
	wantedCh chan struct{}
	// received are the inputs sent, by id and n.
	received map[string]map[int][]byte
	// requests counts requests by "METHOD path-kind".
	requests map[string]int
	// bodies are the outputs, by id and name.
	creates int
	// hang, when set, holds every request until it is closed.
	hang chan struct{}
}

type fakeJob struct {
	view   siteagent.JobView
	digest string
	desc   siteagent.JobDescription
	files  map[string][]byte
}

func newFakeServer(t *testing.T) *fakeServer {
	f := &fakeServer{
		t: t, clusters: map[string]bool{"anvil": true}, jobs: map[string]*fakeJob{},
		createState: siteagent.JobQueued, wantedCh: make(chan struct{}, 1),
		received: map[string]map[int][]byte{}, requests: map[string]int{},
	}
	f.ts = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.ts.Close)
	return f
}

// host is the server's host:port, as in the GAHP's job ids.
func (f *fakeServer) host() string { return siteagent.ServerHost(f.ts.URL) }

// sid is the server's id of a job, from the GAHP's.
func (f *fakeServer) sid(id string) string {
	_, cluster, key, ok := siteagent.ParseGridJobID(id)
	if !ok {
		f.t.Fatalf("job id %q", id)
	}
	return siteagent.JobID(cluster, key)
}

// hangAll makes the server answer nothing until release is called, or
// the test ends; then it answers 503 to what it held, and as usual after.
func (f *fakeServer) hangAll() (release func()) {
	hang := make(chan struct{})
	f.mu.Lock()
	f.hang = hang
	f.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			f.mu.Lock()
			f.hang = nil
			f.mu.Unlock()
			close(hang)
		})
	}
	f.t.Cleanup(release)
	return release
}

// total is the number of requests the server got.
func (f *fakeServer) total() int { return f.count("any") }

// count is the number of requests of one kind.
func (f *fakeServer) count(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[kind]
}

// forget drops a job, as a server that cleaned it up long ago.
func (f *fakeServer) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.jobs, f.sid(id))
}

func (f *fakeServer) client() *siteagent.UserClient {
	return siteagent.NewUserClient(f.ts.URL, f.ts.Client(), func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer test")
	})
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(siteagent.Error{Error: http.StatusText(status), Message: msg, Code: status})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeServer) serve(w http.ResponseWriter, r *http.Request) { //nolint:gocyclo // every endpoint of the fake
	f.bump("any")
	f.mu.Lock()
	hang := f.hang
	f.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
		writeErr(w, http.StatusServiceUnavailable, "hung")
		return
	}
	if r.Header.Get("Authorization") != "Bearer test" {
		writeErr(w, http.StatusUnauthorized, "no credential")
		return
	}
	p := r.URL.Path
	switch p {
	case siteagent.PathClusterJobsStatus:
		f.bump("status")
		var req siteagent.JobsStatusRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := siteagent.JobsStatusResponse{Jobs: []siteagent.JobView{}}
		f.mu.Lock()
		for _, id := range req.IDs {
			if j := f.jobs[id]; j != nil {
				resp.Jobs = append(resp.Jobs, j.view)
			} else {
				resp.Missing = append(resp.Missing, id)
			}
		}
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	case siteagent.PathTransfersWanted:
		f.bump("wanted")
		var req siteagent.WantedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		deadline := time.After(time.Duration(req.WaitSeconds) * time.Second)
		for {
			// As the server does, a want stands until its input has
			// arrived: a poll whose GAHP has gone (closed, restarted)
			// must not take it away from the next one.
			f.mu.Lock()
			var list []siteagent.WantedInput
			for _, w := range f.wanted {
				if _, got := f.received[siteagent.JobID(w.Cluster, w.Key)][w.N]; !got {
					list = append(list, w)
				}
			}
			f.wanted = list
			f.mu.Unlock()
			if len(list) > 0 {
				writeJSON(w, http.StatusOK, siteagent.WantedResponse{Transfers: list})
				return
			}
			select {
			case <-f.wantedCh:
			case <-deadline:
				writeJSON(w, http.StatusOK, siteagent.WantedResponse{Transfers: []siteagent.WantedInput{}})
				return
			case <-r.Context().Done():
				return
			}
		}
	}
	rest, ok := strings.CutPrefix(p, siteagent.PathClusters+"/")
	if !ok {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[1] != "jobs" {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	cluster, key := parts[0], parts[2]
	f.mu.Lock()
	known := f.clusters[cluster]
	f.mu.Unlock()
	if !known {
		writeErr(w, http.StatusNotFound, "You have no cluster named "+strconv.Quote(cluster))
		return
	}
	id := siteagent.JobID(cluster, key)
	switch {
	case len(parts) == 3:
		f.serveJob(w, r, cluster, key, id)
	case len(parts) == 4 && (parts[3] == "hold" || parts[3] == "release"):
		f.bump(parts[3])
		f.mu.Lock()
		j := f.jobs[id]
		if j != nil {
			if parts[3] == "hold" {
				j.view.State = siteagent.JobHeld
			} else {
				j.view.State = siteagent.JobQueued
			}
		}
		f.mu.Unlock()
		if j == nil {
			writeErr(w, http.StatusNotFound, "no job")
			return
		}
		writeJSON(w, http.StatusOK, f.view(id))
	case len(parts) == 5 && parts[3] == "inputs":
		f.bump("input")
		n, _ := strconv.Atoi(parts[4])
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		if f.received[id] == nil {
			f.received[id] = map[int][]byte{}
		}
		f.received[id][n] = body
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 5 && parts[3] == "outputs":
		f.bump("output")
		n, _ := strconv.Atoi(parts[4])
		f.mu.Lock()
		j := f.jobs[id]
		var body []byte
		found := false
		if j != nil && n >= 0 && n < len(j.view.Outputs) {
			body, found = j.files[j.view.Outputs[n].Name]
		}
		f.mu.Unlock()
		if !found {
			writeErr(w, http.StatusNotFound, "no output")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = w.Write(body)
	default:
		writeErr(w, http.StatusNotFound, "not found")
	}
}

func (f *fakeServer) bump(kind string) {
	f.mu.Lock()
	f.requests[kind]++
	f.mu.Unlock()
}

func (f *fakeServer) view(id string) siteagent.JobView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id].view
}

func (f *fakeServer) serveJob(w http.ResponseWriter, r *http.Request, cluster, key, id string) {
	switch r.Method {
	case http.MethodGet:
		f.bump("get")
		f.mu.Lock()
		j := f.jobs[id]
		f.mu.Unlock()
		if j == nil {
			writeErr(w, http.StatusNotFound, "You have no job "+key)
			return
		}
		writeJSON(w, http.StatusOK, f.view(id))
	case http.MethodDelete:
		f.bump("delete")
		f.mu.Lock()
		j := f.jobs[id]
		if j != nil {
			switch j.view.State {
			case siteagent.JobFinished, siteagent.JobCompleted:
				j.view.State, j.view.Ad.JobStatus = siteagent.JobCleaned, siteagent.StatusCompleted
			case siteagent.JobCleaned:
			default:
				j.view.State, j.view.Ad.JobStatus = siteagent.JobCleaned, siteagent.StatusRemoved
			}
		}
		f.mu.Unlock()
		if j == nil {
			writeErr(w, http.StatusNotFound, "no job")
			return
		}
		writeJSON(w, http.StatusOK, f.view(id))
	case http.MethodPut:
		f.bump("create")
		raw, _ := io.ReadAll(r.Body)
		d, err := siteagent.ParseJobDescription(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "The job description is not valid: "+err.Error())
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if j := f.jobs[id]; j != nil {
			if j.digest != d.Digest() {
				f.mu.Unlock()
				writeErr(w, http.StatusConflict, "exists with a different description")
				f.mu.Lock()
				return
			}
			writeJSON(w, http.StatusOK, j.view)
			return
		}
		f.creates++
		now := time.Now().UTC()
		j := &fakeJob{digest: d.Digest(), desc: *d, files: map[string][]byte{},
			view: siteagent.JobView{ID: id, Cluster: cluster, Key: key, State: f.createState, CreatedAt: now, UpdatedAt: now}}
		if f.createState == siteagent.JobRefused {
			j.view.Ad.HoldReason = "sbatch: error: invalid partition specified: nosuch"
		}
		f.jobs[id] = j
		writeJSON(w, http.StatusCreated, j.view)
	default:
		writeErr(w, http.StatusMethodNotAllowed, "no")
	}
}

// set changes a job.
func (f *fakeServer) set(id string, change func(*fakeJob)) {
	id = f.sid(id)
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.jobs[id]
	if j == nil {
		f.t.Fatalf("no job %s", id)
	}
	change(j)
}

// job returns a copy of a job.
func (f *fakeServer) job(id string) *fakeJob {
	id = f.sid(id)
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.jobs[id]; j != nil {
		c := *j
		return &c
	}
	return nil
}

// want queues inputs for the next wanted poll.
func (f *fakeServer) want(ws ...siteagent.WantedInput) {
	f.mu.Lock()
	f.wanted = append(f.wanted, ws...)
	f.mu.Unlock()
	select {
	case f.wantedCh <- struct{}{}:
	default:
	}
}

// wantAll asks for every local input of a job, as an agent submitting
// it would.
func (f *fakeServer) wantAll(id string) {
	j := f.job(id)
	var ws []siteagent.WantedInput
	for n, in := range j.desc.Inputs {
		if in.URL != "" {
			continue
		}
		ws = append(ws, siteagent.WantedInput{Transfer: f.sid(id) + "-" + strconv.Itoa(n), Cluster: j.view.Cluster, Key: j.view.Key,
			N: n, Name: in.Name, Size: in.Size, SHA256: in.SHA256, Expires: time.Now().Add(time.Minute)})
	}
	f.want(ws...)
}

func (f *fakeServer) got(id string, n int) ([]byte, bool) {
	id = f.sid(id)
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.received[id][n]
	return b, ok
}

// finish ends a job with outputs.
func (f *fakeServer) finish(id string, exit int, files map[string]string, order ...string) {
	f.set(id, func(j *fakeJob) {
		j.view.State = siteagent.JobFinished
		j.view.Ad.JobStatus = siteagent.StatusRunning
		j.view.Ad.ExitCode, j.view.Ad.ExitBySignal = &exit, new(bool)
		wall := 12.0
		j.view.Ad.WallClock = &wall
		j.view.Ad.ResidentSetSize, j.view.Ad.ImageSize = 51200, 51200
		j.view.Ad.CpusProvisioned, j.view.Ad.MemoryProvisioned = 4, 1000
		j.view.Outputs = nil
		for i, name := range order {
			body := []byte(files[name])
			sum := sha256.Sum256(body)
			j.view.Outputs = append(j.view.Outputs, siteagent.OutputFile{N: i, Name: name, Size: int64(len(body)),
				SHA256: hex.EncodeToString(sum[:])})
			j.files[name] = body
		}
	})
}
