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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// fastURLLimits are the defaults with the waits shortened.
func fastURLLimits() URLLimits {
	l := DefaultURLLimits()
	l.RetryBase = 5 * time.Millisecond
	l.BytesPerSecond = 0
	return l
}

// anyHost is a client that sends every host to the test server, so a
// test can use many host names.
func anyHost(srv *httptest.Server) *http.Client {
	addr := srv.Listener.Addr().String()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}}
}

func urlInput(name, url string) siteagent.InputFile {
	return siteagent.InputFile{Name: name, URL: url}
}

// A URL input arrives in the job's directory with its mode, the agent's
// User-Agent, and nothing left behind.
func TestURLFetch(t *testing.T) {
	body := []byte("reference genome, or something like it\n")
	var ua atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua.Store(r.UserAgent())
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	f := NewURLFetcher(srv.Client(), "htcondor-site-agent/1.2.3", fastURLLimits(), nil)
	root := jobRoot(t)
	in := urlInput("ref/genome.fa", srv.URL+"/genome.fa")
	in.Mode = 0o600
	if err := f.Fetch(t.Context(), root, 0, in); err != nil {
		t.Fatal(err)
	}
	if got := readBack(t, root, "ref/genome.fa"); !bytes.Equal(got, body) {
		t.Fatalf("got %q", got)
	}
	if st, _ := root.Stat("ref/genome.fa"); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if ua.Load() != "htcondor-site-agent/1.2.3" {
		t.Fatalf("User-Agent %q", ua.Load())
	}
	if _, err := root.Stat(tmpPrefix + "0"); err == nil {
		t.Fatal("temporary file left")
	}
}

// Only http and https: another scheme is refused without a request, and
// so is a redirect to one.
func TestURLFetchSchemes(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
	}))
	defer srv.Close()
	f := NewURLFetcher(srv.Client(), "ua", fastURLLimits(), nil)
	root := jobRoot(t)
	for _, u := range []string{"ftp://example.org/x", "file:///etc/passwd", "gopher://x/y"} {
		err := f.Fetch(t.Context(), root, 0, urlInput("x", u))
		if !errors.Is(err, errURLFetch) || !strings.Contains(err.Error(), "not an http or https URL") {
			t.Errorf("%s: %v", u, err)
		}
	}
	err := f.Fetch(t.Context(), root, 0, urlInput("x", srv.URL+"/redirect"))
	if err == nil || !strings.Contains(err.Error(), "not http or https") {
		t.Fatalf("redirect to file: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("%d requests; a redirect refused by scheme is not retried", hits.Load())
	}
	if _, err := root.Stat("x"); err == nil {
		t.Fatal("a refused URL left a file")
	}
}

// Server errors are retried with backoff, three times; client errors
// are not; and the failure says what was tried.
func TestURLFetchRetries(t *testing.T) {
	var hits, fails atomic.Int32
	fails.Store(2)
	status := http.StatusServiceUnavailable
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		mu.Lock()
		st := status
		mu.Unlock()
		if n <= fails.Load() {
			w.WriteHeader(st)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	f := NewURLFetcher(srv.Client(), "ua", fastURLLimits(), nil)
	root := jobRoot(t)
	if err := f.Fetch(t.Context(), root, 0, urlInput("a", srv.URL+"/a")); err != nil {
		t.Fatalf("after two 503s: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("%d requests, want 3", hits.Load())
	}

	hits.Store(0)
	fails.Store(100)
	err := f.Fetch(t.Context(), root, 1, urlInput("b", srv.URL+"/b"))
	if !errors.Is(err, errURLFetch) || !strings.Contains(err.Error(), "tried 4 times") ||
		!strings.Contains(err.Error(), srv.URL+"/b") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("exhausted: %v", err)
	}
	if hits.Load() != 4 {
		t.Fatalf("%d requests, want 4 (3 retries)", hits.Load())
	}

	hits.Store(0)
	mu.Lock()
	status = http.StatusNotFound
	mu.Unlock()
	err = f.Fetch(t.Context(), root, 2, urlInput("c", srv.URL+"/c"))
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("404: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("a 404 was tried %d times", hits.Load())
	}
}

// A Retry-After longer than the backoff is waited out.
func TestURLFetchRetryAfter(t *testing.T) {
	var hits atomic.Int32
	var times []time.Time
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	f := NewURLFetcher(srv.Client(), "ua", fastURLLimits(), nil)
	if err := f.Fetch(t.Context(), jobRoot(t), 0, urlInput("a", srv.URL+"/a")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(times) != 2 || times[1].Sub(times[0]) < 950*time.Millisecond {
		t.Fatalf("retried after %v, Retry-After was 1s", times[len(times)-1].Sub(times[0]))
	}
}

// The server's per-file limit: refused from Content-Length without
// reading, and cut off when a body without one runs over.
func TestURLFetchSizeCap(t *testing.T) {
	big := bytes.Repeat([]byte("x"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chunked" {
			w.Header().Set("Content-Type", "application/octet-stream")
			for i := 0; i < 4; i++ {
				_, _ = w.Write(big[:1024])
				w.(http.Flusher).Flush()
			}
			return
		}
		_, _ = w.Write(big)
	}))
	defer srv.Close()
	limit := int64(2000)
	f := NewURLFetcher(srv.Client(), "ua", fastURLLimits(), func() int64 { return limit })
	root := jobRoot(t)
	for _, p := range []string{"/sized", "/chunked"} {
		err := f.Fetch(t.Context(), root, 0, urlInput("big", srv.URL+p))
		if err == nil || !strings.Contains(err.Error(), "2000 bytes an input may be") || !strings.Contains(err.Error(), "tried once") {
			t.Errorf("%s: %v", p, err)
		}
		if _, err := root.Stat("big"); err == nil {
			t.Errorf("%s: an oversized input was kept", p)
		}
		if _, err := root.Stat(tmpPrefix + "0"); err == nil {
			t.Errorf("%s: temporary file left", p)
		}
	}
	limit = 4096
	if err := f.Fetch(t.Context(), root, 0, urlInput("big", srv.URL+"/sized")); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
}

// Two fetches at once, one per host.
func TestURLFetchConcurrency(t *testing.T) {
	var mu sync.Mutex
	perHost := map[string]int{}
	maxPerHost, total, maxTotal := 0, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.Split(r.Host, ":")[0]
		mu.Lock()
		perHost[host]++
		total++
		maxPerHost = max(maxPerHost, perHost[host])
		maxTotal = max(maxTotal, total)
		mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		perHost[host]--
		total--
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	f := NewURLFetcher(anyHost(srv), "ua", fastURLLimits(), nil)
	root := jobRoot(t)
	var wg sync.WaitGroup
	n := 0
	for _, host := range []string{"a.test", "b.test", "c.test"} {
		for range 3 {
			wg.Add(1)
			i := n
			n++
			go func() {
				defer wg.Done()
				u := fmt.Sprintf("http://%s/f%d", host, i)
				if err := f.Fetch(t.Context(), root, i, urlInput(fmt.Sprintf("f%d", i), u)); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	if maxPerHost != 1 || maxTotal != 2 {
		t.Fatalf("at most %d to one host and %d in all; want 1 and 2", maxPerHost, maxTotal)
	}
}

// Requests to one host are spaced to PerHostPerWindow per Window.
func TestURLFetchHostRate(t *testing.T) {
	var mu sync.Mutex
	var times []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		mu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	lim := fastURLLimits()
	lim.PerHostPerWindow, lim.Window = 2, 400*time.Millisecond
	f := NewURLFetcher(anyHost(srv), "ua", lim, nil)
	root := jobRoot(t)
	for i := range 3 {
		if err := f.Fetch(t.Context(), root, i, urlInput(fmt.Sprintf("f%d", i), "http://a.test/x")); err != nil {
			t.Fatal(err)
		}
	}
	// Another host is not held back by the first one's budget.
	start := time.Now()
	if err := f.Fetch(t.Context(), root, 3, urlInput("g", "http://b.test/x")); err != nil {
		t.Fatal(err)
	}
	other := time.Since(start)
	mu.Lock()
	defer mu.Unlock()
	if len(times) != 4 {
		t.Fatalf("%d requests", len(times))
	}
	if gap := times[2].Sub(times[0]); gap < 380*time.Millisecond {
		t.Fatalf("the third request to one host came %v after the first; the window is 400ms for 2", gap)
	}
	if times[1].Sub(times[0]) > 200*time.Millisecond || other > 200*time.Millisecond {
		t.Fatalf("requests within the budget waited: %v, %v", times[1].Sub(times[0]), other)
	}
}

// Every fetch together keeps to BytesPerSecond.
func TestURLFetchBandwidth(t *testing.T) {
	body := bytes.Repeat([]byte("y"), 256<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer srv.Close()
	lim := fastURLLimits()
	lim.BytesPerSecond = 512 << 10
	lim.ConcurrentPerHost = 2
	f := NewURLFetcher(srv.Client(), "ua", lim, nil)
	root := jobRoot(t)
	start := time.Now()
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.Fetch(t.Context(), root, i, urlInput(fmt.Sprintf("f%d", i), srv.URL+"/x")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	// 512 KiB at 512 KiB/s is a second; the first reads go at once.
	if took := time.Since(start); took < 800*time.Millisecond {
		t.Fatalf("512 KiB at 512 KiB/s took %v", took)
	}
	for i := range 2 {
		if got := readBack(t, root, fmt.Sprintf("f%d", i)); len(got) != len(body) {
			t.Fatalf("f%d is %d bytes", i, len(got))
		}
	}
}

// A submit with a URL input fetches it, and one that cannot be fetched
// is refused with a transfer-input hold code and a message that names
// the URL.
func TestSubmitURLInput(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("from the web\n"))
	}))
	defer srv.Close()
	base := t.TempDir()
	r := sbatchRunner()
	m := testManager(nil, r, base)
	m.urls = NewURLFetcher(srv.Client(), "ua", fastURLLimits(), nil)
	d := siteagent.JobDescription{Wrapper: "#!/bin/sh\n", Inputs: []siteagent.InputFile{{Name: "web.txt", URL: srv.URL + "/web.txt"}}}
	if id := batchID(t, m.handle(t.Context(), submitTask(t, "url-job-01", 1, d))); id == "" {
		t.Fatal("no batch id")
	}
	if got, _ := os.ReadFile(base + "/url-job-01/web.txt"); string(got) != "from the web\n" { //nolint:gosec // the test's own file
		t.Fatalf("got %q", got)
	}
	d.Inputs[0].URL = srv.URL + "/missing"
	res := m.handle(t.Context(), submitTask(t, "url-job-02", 1, d))
	if res.OK || !strings.Contains(res.Error, srv.URL+"/missing") || !strings.Contains(res.Error, "404") {
		t.Fatalf("missing URL: %+v", res)
	}
	if !strings.Contains(string(res.Data), fmt.Sprintf(`"hold_reason_code":%d`, siteagent.HoldCodeTransferInputError)) {
		t.Fatalf("hold code: %s", res.Data)
	}
	if len(r.callsOf("sbatch")) != 1 {
		t.Fatalf("sbatch ran %d times", len(r.callsOf("sbatch")))
	}
}
