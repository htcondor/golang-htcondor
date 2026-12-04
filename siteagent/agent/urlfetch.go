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

// URL inputs (design_notes/SITE_AGENT.md, "URL inputs"): http and https
// entries in a job's inputs, which the agent fetches itself, within its
// limits on the site's network whatever the server asks. They are not
// cached: a URL names no fixed bytes.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// URLLimits bound the agent's URL fetches.
type URLLimits struct {
	// Concurrent fetches in all, and to one host.
	Concurrent        int
	ConcurrentPerHost int
	// PerHostPerWindow requests to one host in any Window.
	PerHostPerWindow int
	Window           time.Duration
	// BytesPerSecond is the bandwidth of every fetch together.
	BytesPerSecond int64
	// Retries after the first attempt, with exponential backoff from
	// RetryBase, or the server's Retry-After when it asks for longer,
	// up to MaxRetryAfter.
	Retries       int
	RetryBase     time.Duration
	MaxRetryAfter time.Duration
	// Timeout bounds one attempt with no bytes arriving.
	IdleTimeout time.Duration
}

// DefaultURLLimits are the design's: 2 fetches at once and 1 per host,
// 30 requests a minute per host, 25 MiB/s in all, 3 retries.
func DefaultURLLimits() URLLimits {
	return URLLimits{
		Concurrent:        2,
		ConcurrentPerHost: 1,
		PerHostPerWindow:  30,
		Window:            time.Minute,
		BytesPerSecond:    25 << 20,
		Retries:           3,
		RetryBase:         2 * time.Second,
		MaxRetryAfter:     5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
}

// URLFetcher fetches URL inputs within URLLimits. One serves every job
// worker of the agent, so the limits are the agent's, not a job's.
type URLFetcher struct {
	client    *http.Client
	userAgent string
	lim       URLLimits
	// maxBytes is the largest file fetched; the server's per-file
	// input limit.
	maxBytes func() int64

	slots chan struct{}
	bw    *bandwidth

	mu    sync.Mutex
	hosts map[string]*hostState
}

type hostState struct {
	slots chan struct{}
	// recent are the start times of the requests to the host within the
	// last Window, oldest first.
	recent []time.Time
	refs   int
}

// NewURLFetcher returns a fetcher. hc sends the requests (redirects are
// followed only to http and https); maxBytes gives the per-file limit.
func NewURLFetcher(hc *http.Client, userAgent string, lim URLLimits, maxBytes func() int64) *URLFetcher {
	if hc == nil {
		hc = &http.Client{}
	}
	c := *hc
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
			return fmt.Errorf("redirected to %s, which is not http or https", req.URL.Redacted())
		}
		return nil
	}
	return &URLFetcher{
		client:    &c,
		userAgent: userAgent,
		lim:       lim,
		maxBytes:  maxBytes,
		slots:     make(chan struct{}, max(lim.Concurrent, 1)),
		bw:        &bandwidth{rate: float64(lim.BytesPerSecond)},
		hosts:     map[string]*hostState{},
	}
}

// errURLFetch marks a URL input that could not be fetched.
var errURLFetch = errors.New("URL input not fetched")

// Fetch brings the URL input in into the job's directory.
func (f *URLFetcher) Fetch(ctx context.Context, root *os.Root, n int, in siteagent.InputFile) error {
	u, err := url.Parse(in.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: input %q: %q is not an http or https URL", errURLFetch, in.Name, in.URL)
	}
	if err := checkJobPath(in.Name); err != nil {
		return err
	}
	host := strings.ToLower(u.Hostname())
	shown := u.Redacted()

	release, err := f.acquire(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: input %q from %s: %w", errURLFetch, in.Name, shown, err)
	}
	defer release()

	attempts := f.lim.Retries + 1
	var last error
	tried := 0
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := f.paceHost(ctx, host); err != nil {
			return fmt.Errorf("%w: input %q from %s: %w", errURLFetch, in.Name, shown, err)
		}
		tried++
		retry, wait, err := f.once(ctx, root, n, in)
		if err == nil {
			return nil
		}
		last = err
		if !retry || attempt == attempts || ctx.Err() != nil {
			break
		}
		backoff := f.lim.RetryBase << (attempt - 1)
		if wait > backoff {
			backoff = min(wait, f.lim.MaxRetryAfter)
		}
		if siteagent.Sleep(ctx, backoff) != nil {
			break
		}
	}
	tries := "once"
	if tried > 1 {
		tries = strconv.Itoa(tried) + " times"
	}
	if ctx.Err() != nil && last == nil {
		last = ctx.Err()
	}
	return fmt.Errorf("%w: input %q could not be fetched from %s (tried %s): %w", errURLFetch, in.Name, shown, tries, last)
}

// once is one attempt. retry says whether another might succeed, and
// wait is the server's Retry-After.
func (f *URLFetcher) once(ctx context.Context, root *os.Root, n int, in siteagent.InputFile) (retry bool, wait time.Duration, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, in.URL, nil)
	if err != nil {
		return false, 0, err
	}
	req.Header.Set("User-Agent", f.userAgent)
	resp, err := f.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) && strings.Contains(ue.Err.Error(), "redirected to") {
			return false, 0, ue.Err
		}
		return true, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		retryable := resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusRequestTimeout
		return retryable, retryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("the server answered %s", resp.Status)
	}
	limit := f.limit()
	if resp.ContentLength > limit {
		return false, 0, fmt.Errorf("it is %d bytes, more than the %d bytes an input may be", resp.ContentLength, limit)
	}
	// A server that stops sending is cut off after IdleTimeout, and
	// the fetch tried again.
	idle := time.AfterFunc(f.lim.IdleTimeout, cancel)
	defer idle.Stop()
	body := &paced{ctx: ctx, r: resp.Body, bw: f.bw, idle: idle, timeout: f.lim.IdleTimeout}
	err = writeURLInput(root, n, in, body, limit)
	if errors.Is(err, errTooLarge) {
		return false, 0, fmt.Errorf("it is more than the %d bytes an input may be", limit)
	}
	if err != nil {
		return body.readErr != nil, 0, err
	}
	return false, 0, nil
}

func (f *URLFetcher) limit() int64 {
	if f.maxBytes != nil {
		if n := f.maxBytes(); n > 0 {
			return n
		}
	}
	return siteagent.DefaultMaxInputBytes
}

// retryAfter reads a Retry-After header: seconds or an HTTP date.
func retryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0)
	}
	return 0
}

// acquire takes a slot for host, then one of the fetcher's: in that
// order, so a fetch holding a global slot never waits on a host.
func (f *URLFetcher) acquire(ctx context.Context, host string) (func(), error) {
	f.mu.Lock()
	f.sweepLocked()
	h := f.hosts[host]
	if h == nil {
		h = &hostState{slots: make(chan struct{}, max(f.lim.ConcurrentPerHost, 1))}
		f.hosts[host] = h
	}
	h.refs++
	f.mu.Unlock()
	drop := func() {
		f.mu.Lock()
		h.refs--
		f.mu.Unlock()
	}
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
	select {
	case f.slots <- struct{}{}:
	case <-ctx.Done():
		<-h.slots
		drop()
		return nil, ctx.Err()
	}
	return func() {
		<-f.slots
		<-h.slots
		drop()
	}, nil
}

// sweepLocked forgets hosts with no fetch under way and no request
// within the window.
func (f *URLFetcher) sweepLocked() {
	now := time.Now()
	for name, h := range f.hosts {
		if h.refs == 0 && (len(h.recent) == 0 || now.Sub(h.recent[len(h.recent)-1]) >= f.lim.Window) {
			delete(f.hosts, name)
		}
	}
}

// paceHost waits until a request to host keeps within PerHostPerWindow,
// and counts it.
func (f *URLFetcher) paceHost(ctx context.Context, host string) error {
	for {
		f.mu.Lock()
		h := f.hosts[host]
		now := time.Now()
		cut := 0
		for cut < len(h.recent) && now.Sub(h.recent[cut]) >= f.lim.Window {
			cut++
		}
		h.recent = h.recent[cut:]
		if len(h.recent) < max(f.lim.PerHostPerWindow, 1) {
			h.recent = append(h.recent, now)
			f.mu.Unlock()
			return nil
		}
		wait := f.lim.Window - now.Sub(h.recent[0])
		f.mu.Unlock()
		if err := siteagent.Sleep(ctx, wait); err != nil {
			return err
		}
	}
}

// bandwidth spaces reads so that, together, they average at most rate
// bytes a second.
type bandwidth struct {
	mu   sync.Mutex
	rate float64
	next time.Time
}

// take reserves n bytes and waits for their turn. Waits under a few
// milliseconds are let through and settled by later ones, so small reads
// do not each sleep.
func (b *bandwidth) take(ctx context.Context, n int) error {
	if b.rate <= 0 || n <= 0 {
		return nil
	}
	b.mu.Lock()
	now := time.Now()
	if b.next.Before(now) {
		b.next = now
	}
	at := b.next
	b.next = b.next.Add(time.Duration(float64(n) / b.rate * float64(time.Second)))
	b.mu.Unlock()
	if d := time.Until(at); d > 5*time.Millisecond {
		return siteagent.Sleep(ctx, d)
	}
	return nil
}

// paced reads a response body within the bandwidth, and pushes back the
// idle timer with each read that brings bytes.
type paced struct {
	ctx     context.Context
	r       io.Reader
	bw      *bandwidth
	idle    *time.Timer
	timeout time.Duration
	readErr error
}

func (p *paced) Read(b []byte) (int, error) {
	if len(b) > 32<<10 {
		b = b[:32<<10]
	}
	if err := p.bw.take(p.ctx, len(b)); err != nil {
		p.readErr = err
		return 0, err
	}
	n, err := p.r.Read(b)
	if n > 0 {
		p.idle.Reset(p.timeout)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		p.readErr = err
	}
	return n, err
}

// errTooLarge is a body longer than the limit.
var errTooLarge = errors.New("larger than the limit")

// writeURLInput streams a URL input into the job's directory through a
// temporary file, refusing more than limit bytes.
func writeURLInput(root *os.Root, n int, in siteagent.InputFile, body io.Reader, limit int64) error {
	if dir := path.Dir(in.Name); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating the directory for input %q: %w", in.Name, err)
		}
	}
	tmp := tmpPrefix + strconv.Itoa(n)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("writing input %q: %w", in.Name, err)
	}
	got, err := io.Copy(f, io.LimitReader(body, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && got > limit {
		err = errTooLarge
	}
	if err != nil {
		_ = root.Remove(tmp)
		return err
	}
	mode := os.FileMode(in.Mode)
	if mode == 0 {
		mode = 0o644
	}
	if err := root.Chmod(tmp, mode); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, in.Name); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("putting input %q in place: %w", in.Name, err)
	}
	return nil
}
