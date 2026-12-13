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

// Package agent is the site agent: it runs on a cluster's login node as
// the user, signs in to an HTCondor API server with a device code, and
// keeps an outbound HTTPS session to it, doing the tasks the server
// queues for it. See design_notes/SITE_AGENT.md.
package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Config is what enrollment and the main loop share.
type Config struct {
	// Server is the API server's URL, as NormalizeServer returns it.
	Server string
	// Store keeps the refresh token.
	Store *CredStore
	// HTTPClient sends requests; http.DefaultClient when nil.
	HTTPClient *http.Client
	// Prober runs the probes.
	Prober *Prober
	// Ask asks the person enrolling a yes-or-no question; nil where
	// there is no one to ask.
	Ask func(question string) (bool, error)
	// Limiter holds the agent's limits on the site. One is made when
	// nil.
	Limiter *Limiter
	// StateDir keeps the last probe report, so the probe limit holds
	// across restarts. Nothing is kept when empty.
	StateDir string
	// JobsDir holds the job directories; DefaultJobsDir when empty.
	// LegacyJobsDir, when set, holds job directories from before each
	// server had its own JobsDir: jobs found there stay there.
	JobsDir       string
	LegacyJobsDir string
	// SlurmRunner runs the batch commands for jobs; the real commands
	// when nil, from SlurmBinDir when that is set.
	SlurmRunner Runner
	SlurmBinDir string
	// CacheDir holds the input cache; CacheDir() when empty.
	// CacheLimit bounds it on disk; DefaultCacheLimit when zero. The
	// server may lower it, never raise it.
	CacheDir   string
	CacheLimit int64
	// URLClient fetches URL inputs; one that honors HTTPS_PROXY when
	// nil. URLLimits bound those fetches; DefaultURLLimits when nil.
	URLClient *http.Client
	URLLimits *URLLimits
	// Executable is the agent's own program, which a self-update
	// replaces; the running executable, symlinks resolved, when empty.
	Executable string
	// Kube configures the kubernetes batch system, for an agent that
	// runs jobs as pods; nil otherwise.
	Kube *KubeConfig
	// Logger logs operations, to stderr in the command.
	Logger *slog.Logger
	// Out is where messages for the person go: the enrollment code.
	Out io.Writer

	// pollInterval overrides the device grant's polling interval.
	// Only tests set it.
	pollInterval time.Duration
	// backoffMax overrides the reconnect backoff's ceiling. Only
	// tests set it.
	backoffMax time.Duration
	// updatePlatform and updateRetry override the build a self-update
	// asks for and how long a failed one waits. Only tests set them.
	updatePlatform string
	updateRetry    time.Duration

	// Set by Serve, for the runners it starts: onState hears the
	// runner's state, and onToken each refresh token it uses; updater replaces selfUpdate; probes shares the
	// newest probe report among the runners, cache the input cache,
	// and squeue one squeue.
	onState func(state string, err error)
	onToken func(token string)
	updater updateFunc
	probes  *probeShare
	cache   *Cache
	squeue  *queueShare
	// local is the local batch system, one per process.
	local *localHost
	// drain, closed, has the runner stop claiming, finish the job
	// tasks under way (up to drainWait) and return: the process is
	// about to restart.
	drain     <-chan struct{}
	drainWait time.Duration
	// noSession ends Enroll once the credentials are saved, for the
	// agent already running to open the session; so does agentRunning
	// reporting, then, that one has started meanwhile.
	noSession    bool
	agentRunning func() bool
}

// state tells Serve the runner's state, when it listens.
func (c *Config) state(state string, err error) {
	if c.onState != nil {
		c.onState(state, err)
	}
}

func (c *Config) defaults() {
	if c.Limiter == nil {
		c.Limiter = NewLimiter()
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if c.Out == nil {
		c.Out = io.Discard
	}
	if c.Prober == nil {
		c.Prober = NewProber()
	}
}

func (c *Config) client() *siteagent.Client {
	cl := siteagent.NewClient(c.Server, c.HTTPClient)
	cl.UserAgent = "htcondor-site-agent/" + ReportedVersion()
	return cl
}

// tokenSource returns a token source that keeps its refresh token in
// the credential store.
func (c *Config) tokenSource(cl *siteagent.Client, md *siteagent.Metadata, tok siteagent.Token) *siteagent.TokenSource {
	if c.onToken != nil && tok.RefreshToken != "" {
		c.onToken(tok.RefreshToken)
	}
	return siteagent.NewTokenSource(cl, md, tok, credTokenStore{store: c.Store, server: c.Server, seen: c.onToken})
}

// credTokenStore is the credential store as a siteagent.TokenStore.
// Agents on the login nodes of one cluster usually share a home
// directory, and so the file; a lock next to it makes their refreshes
// take turns.
type credTokenStore struct {
	store  *CredStore
	server string
	// seen hears each refresh token the source uses, when set.
	seen func(token string)
}

func (s credTokenStore) Begin() (string, func(), error) {
	unlock, err := s.store.lock()
	if err != nil {
		return "", nil, err
	}
	e, err := s.store.Load(s.server)
	if err != nil {
		unlock()
		return "", nil, err
	}
	if e == nil {
		unlock()
		return "", nil, ErrCredentialsReplaced
	}
	if s.seen != nil {
		s.seen(e.RefreshToken)
	}
	return e.RefreshToken, unlock, nil
}

func (s credTokenStore) Save(prev, next string) error {
	if err := s.store.Rotate(s.server, prev, next); err != nil {
		return err
	}
	if s.seen != nil {
		s.seen(next)
	}
	return nil
}

// ErrNotEnrolled means there are no credentials for the server.
var ErrNotEnrolled = errors.New("this agent is not enrolled with the server")

// NormalizeServer checks a server URL and returns it in the form the
// credential store keys it by: scheme, host and path, no trailing
// slash. It must be https; plain http is accepted only for a loopback
// host, as in a test, since the agent's tokens travel in it.
func NormalizeServer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("no server given; use --server https://your-access-point")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("the server %q is not a URL: %w", raw, err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		// One server, one key: the scheme's own port goes.
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	switch {
	case u.Host == "":
		return "", fmt.Errorf("the server %q names no host", raw)
	case u.User != nil, u.RawQuery != "", u.Fragment != "":
		return "", fmt.Errorf("the server %q should be only a scheme, host and path", raw)
	case u.Scheme == "https":
	case u.Scheme == "http" && isLoopback(u.Hostname()):
	default:
		return "", fmt.Errorf("the server %q must be an https:// URL", raw)
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.EscapedPath(), "/"), nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sessionIDEnv hands an open session from enroll to the agent it
// starts, so the new process continues the session rather than finding
// its cluster's lease held by its own parent.
const sessionIDEnv = "HTCONDOR_SITE_AGENT_SESSION_ID"

var sessionIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// NewSessionID returns a random session id.
func NewSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// InheritedSessionID returns the session id handed over by enroll, and
// removes it from the environment so it is not passed on further.
func InheritedSessionID() string {
	v := os.Getenv(sessionIDEnv)
	_ = os.Unsetenv(sessionIDEnv)
	if sessionIDPattern.MatchString(v) {
		return v
	}
	return ""
}

// SessionIDEnv returns the environment entry that hands id to a
// started agent.
func SessionIDEnv(id string) string { return sessionIDEnv + "=" + id }

// StateDir is $XDG_STATE_HOME/htcondor-site-agent, or
// ~/.local/state/htcondor-site-agent.
func StateDir() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, appDir), nil
}

// probeCache is the last probe report on disk, and the server it was
// sent to. The report describes this host, whichever server it is for.
type probeCache struct {
	Server string                `json:"server"`
	Report siteagent.ProbeReport `json:"report"`
}

// probeShare is the newest probe report among the runners of one
// process: they share the probe limit, so the one that may not run the
// probes sends the report another ran.
type probeShare struct {
	mu   sync.Mutex
	last *siteagent.ProbeReport
}

func (p *probeShare) put(r *siteagent.ProbeReport) {
	if p == nil || r == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last == nil || r.GeneratedAt.After(p.last.GeneratedAt) {
		p.last = r
	}
}

// newer returns the shared report when it is newer than r.
func (p *probeShare) newer(r *siteagent.ProbeReport) *siteagent.ProbeReport {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.last != nil && (r == nil || p.last.GeneratedAt.After(r.GeneratedAt)) {
		return p.last
	}
	return nil
}

func (c *Config) probeCachePath() string {
	if c.StateDir == "" {
		return ""
	}
	return filepath.Join(c.StateDir, "probe.json")
}

func (c *Config) saveProbeReport(r siteagent.ProbeReport) {
	c.probes.put(&r)
	path := c.probeCachePath()
	if path == "" {
		return
	}
	b, err := json.Marshal(probeCache{Server: c.Server, Report: r})
	if err == nil {
		err = os.MkdirAll(c.StateDir, 0o700)
	}
	if err == nil {
		err = writeFileAtomic(path, b, 0o600)
	}
	if err != nil {
		c.Logger.Warn("could not keep the probe report", "error", err)
	}
}

// loadProbeReport reads the last probe report back, and whether it was
// sent to this server.
func (c *Config) loadProbeReport() (*siteagent.ProbeReport, bool) {
	path := c.probeCachePath()
	if path == "" {
		return nil, false
	}
	b, err := os.ReadFile(path) //nolint:gosec // our own state file
	if err != nil {
		return nil, false
	}
	var pc probeCache
	if json.Unmarshal(b, &pc) != nil || pc.Report.GeneratedAt.IsZero() {
		return nil, false
	}
	return &pc.Report, pc.Server == c.Server
}
