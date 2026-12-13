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

// One agent process serves every server it is enrolled with: Serve
// runs a runner (Run) per server in the credential store, and watches
// the store, so enroll adds a server to a running agent and remove
// takes one away. The runners share the Limiter, the input cache and
// the probe report; each has its own session, jobs directory and
// failures.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// A runner's states, as the status file shows them.
const (
	stateConnecting = "connecting"
	stateUp         = "up"
	stateOutdated   = "outdated" // the session is open; the agent waits to update
	stateRetrying   = "retrying"
	stateWaiting    = "waiting"  // another agent holds the cluster
	stateStopped    = "stopped"  // the server refused the agent; enroll again
	stateStopping   = "stopping" // removed; the runner is finishing
)

// storePoll is how often Serve reads the credential store for servers
// added or removed.
const storePoll = 5 * time.Second

// Bounds on the wait before a runner whose cluster another agent holds
// tries again: the other agent's lease, within these.
const (
	minConflictWait = 10 * time.Second
	maxConflictWait = 10 * time.Minute
)

// ServeOptions are what Serve adds to the runners' shared Config.
type ServeOptions struct {
	// Only, when set, is the one server to serve (run --server).
	Only string
	// Sessions are sessions to continue, by server, as handed over by
	// enroll or a restart (InheritedSessions). The key "" is a session
	// an older build handed over: Only's, or the store's current
	// server's.
	Sessions map[string]string

	// WaitEnrolled waits, while no server is enrolled, for one to be,
	// rather than failing: an agent in a pod is enrolled with kubectl
	// exec once it runs.
	WaitEnrolled bool

	// poll and minConflictWait override storePoll and minConflictWait.
	// Only tests set them.
	poll            time.Duration
	minConflictWait time.Duration
}

// serveStatus is the status file: what the agent on this host serves.
type serveStatus struct {
	PID     int                     `json:"pid"`
	Version string                  `json:"version"`
	Only    string                  `json:"only,omitempty"`
	Updated time.Time               `json:"updated"`
	Servers map[string]serverStatus `json:"servers"`
}

type serverStatus struct {
	State   string    `json:"state"`
	Error   string    `json:"error,omitempty"`
	Since   time.Time `json:"since"`
	Session string    `json:"session,omitempty"`
	JobsDir string    `json:"jobs_dir,omitempty"`
}

func statusPath(dir string) string { return filepath.Join(dir, "servers."+hostTag()+".json") }

// readStatus reads a status file.
func readStatus(path string) (*serveStatus, error) {
	b, err := os.ReadFile(path) //nolint:gosec // our own state file
	if err != nil {
		return nil, err
	}
	var st serveStatus
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// serverDirName is the name of a server's jobs directory under the
// jobs directory: its host, with "_<port>" for a port other than its
// scheme's, "http_" before it for plain http, and a hash of its path
// when it has one. A host name has dots, or the agent's record or
// marker is absent, either of which tells it from a job directory left
// there by an older agent. A name that is no safe directory name is a
// hash of the URL.
func serverDirName(server string) string {
	if n, err := NormalizeServer(server); err == nil {
		server = n
	}
	byHash := func() string {
		sum := sha256.Sum256([]byte(server))
		return "server-" + hex.EncodeToString(sum[:6])
	}
	u, err := url.Parse(server)
	if err != nil || u.Host == "" {
		return byHash()
	}
	name := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			return r
		}
		return '_'
	}, u.Host)
	if strings.Trim(name, "._-") == "" || strings.HasPrefix(name, ".") {
		return byHash()
	}
	if u.Scheme != "https" {
		name = u.Scheme + "_" + name
	}
	if p := strings.TrimRight(u.EscapedPath(), "/"); p != "" {
		sum := sha256.Sum256([]byte(p))
		name += "-" + hex.EncodeToString(sum[:4])
	}
	return name
}

// legacyJobsServer returns the server whose jobs an older agent, which
// served one server, kept directly in the jobs directory: the one it
// was enrolled with, which is only when the agent runs with --server
// for one, else the current one. It is recorded in the state directory
// the first time, before an enroll makes another server the current
// one.
func legacyJobsServer(stateDir string, store *CredStore, only string) string {
	path := ""
	if stateDir != "" {
		path = filepath.Join(stateDir, "legacy-jobs-server")
		if b, err := os.ReadFile(path); err == nil { //nolint:gosec // our own state file
			return strings.TrimSpace(string(b))
		}
	}
	cur := only
	if cur == "" {
		var err error
		if cur, err = store.Current(); err != nil {
			return ""
		}
	}
	if path != "" {
		if err := os.MkdirAll(stateDir, 0o700); err == nil {
			_ = writeFileAtomic(path, []byte(cur+"\n"), 0o600)
		}
	}
	return cur
}

// sessionsEnv hands sessions, by server, to the agent started next.
const sessionsEnv = "HTCONDOR_SITE_AGENT_SESSIONS"

// SessionsEnv returns the environment entry that hands sessions to a
// started agent.
func SessionsEnv(sessions map[string]string) string {
	b, _ := json.Marshal(sessions)
	return sessionsEnv + "=" + string(b)
}

// InheritedSessions returns the sessions handed over by enroll or a
// restart, by server, and removes them from the environment. A bare
// session id from an older build is under "".
func InheritedSessions() map[string]string {
	out := map[string]string{}
	if v := InheritedSessionID(); v != "" {
		out[""] = v
	}
	raw := os.Getenv(sessionsEnv)
	_ = os.Unsetenv(sessionsEnv)
	var m map[string]string
	if raw != "" && json.Unmarshal([]byte(raw), &m) == nil {
		for s, id := range m {
			if sessionIDPattern.MatchString(id) {
				out[s] = id
			}
		}
	}
	return out
}

// supervisor runs the runners of one Serve.
type supervisor struct {
	cfg    Config
	opts   ServeOptions
	log    *slog.Logger
	base   string
	legacy string
	status string

	exits chan runnerExit

	mu      sync.Mutex
	runners map[string]*serverRunner
	entries map[string]CredEntry

	updateMu  sync.Mutex
	updatedTo string
	// drain is closed to have the runners finish for a restart.
	drain     chan struct{}
	drainOnce sync.Once
}

// serverRunner is one server's runner, or the record of why it is not
// running.
type serverRunner struct {
	server  string
	session string
	jobsDir string
	cancel  context.CancelFunc
	running bool
	removed bool

	state   string
	err     string
	since   time.Time
	lastErr error
	// lastToken is the refresh token the runner last used. stoppedToken
	// is the one the server refused: the runner starts again when the
	// store holds another. anyEntry starts it again while the store
	// holds the server at all: its credentials were replaced under it.
	// retryAt is when a runner waiting out another agent's lease tries
	// again.
	lastToken    string
	stoppedToken string
	anyEntry     bool
	retryAt      time.Time
	// standbyRetry marks a runner started again after waiting out another
	// agent's lease. Until that attempt has an outcome it still shows as
	// waiting, with the reason, rather than as connecting with none.
	standbyRetry bool
}

type runnerExit struct {
	server string
	err    error
}

// Serve runs the agent for every server enrolled in cfg.Store (or
// opts.Only), until ctx is done (nil) or no server can be served. A
// server that refuses the agent, or whose cluster another agent holds,
// stops or pauses its own runner and no other. Servers enrolled while
// it runs are served within storePoll; removed ones are let go. After a
// self-update it returns a *RestartError carrying every session.
func Serve(ctx context.Context, cfg Config, opts ServeOptions) error {
	s, err := newSupervisor(cfg, opts)
	if err != nil {
		return err
	}
	s.log.Info("agent serving", "servers", len(s.entries), "version", ReportedVersion(), "jobs_dir", s.base)
	return s.run(ctx)
}

// newSupervisor sets up what the runners share, and reads the servers
// to serve.
func newSupervisor(cfg Config, opts ServeOptions) (*supervisor, error) {
	cfg.defaults()
	if opts.poll <= 0 {
		opts.poll = storePoll
	}
	if opts.minConflictWait <= 0 {
		opts.minConflictWait = minConflictWait
	}
	s := &supervisor{
		cfg:     cfg,
		opts:    opts,
		log:     cfg.Logger,
		exits:   make(chan runnerExit),
		drain:   make(chan struct{}),
		runners: map[string]*serverRunner{},
	}
	if cfg.StateDir != "" {
		s.status = statusPath(cfg.StateDir)
	}
	s.legacy = legacyJobsServer(cfg.StateDir, cfg.Store, opts.Only)
	s.base = cfg.JobsDir
	if s.base == "" {
		var err error
		if s.base, err = DefaultJobsDir(cfg.Prober.LookupEnv); err != nil {
			return nil, err
		}
	}
	if s.cfg.cache == nil {
		dir := cfg.CacheDir
		if dir == "" {
			var err error
			if dir, err = CacheDir(); err != nil {
				s.log.Warn("no input cache: cannot find a cache directory", "error", err)
			}
		}
		if dir != "" {
			s.cfg.cache = NewCache(dir, cfg.CacheLimit, s.log)
		}
	}
	if s.cfg.probes == nil {
		s.cfg.probes = &probeShare{}
	}
	if s.cfg.squeue == nil {
		s.cfg.squeue = newQueueShare()
	}
	if s.cfg.local == nil && s.cfg.Prober != nil && s.cfg.Prober.BatchSystem == siteagent.BatchSystemLocal {
		host, _ := s.cfg.Prober.Hostname()
		s.cfg.local = s.cfg.newLocalHost(context.Background(), host, s.log)
	}
	if err := s.readEntries(); err != nil {
		return nil, err
	}
	if len(s.entries) == 0 && opts.WaitEnrolled && opts.Only == "" {
		s.log.Info("the agent is enrolled with no server yet; waiting. Enroll it with: " + commandName +
			" enroll --server URL")
	} else if len(s.entries) == 0 {
		if opts.Only != "" {
			return nil, fmt.Errorf("%w (%s); run: %s enroll --server %s", ErrNotEnrolled, opts.Only, commandName, opts.Only)
		}
		return nil, fmt.Errorf("%w: it is enrolled with no server; run: %s enroll --server URL", ErrNotEnrolled, commandName)
	}
	if opts.Only == "" && opts.Sessions[""] != "" {
		// An older build's session is the current server's.
		if cur, err := cfg.Store.Current(); err == nil && cur != "" {
			if _, ok := opts.Sessions[cur]; !ok {
				opts.Sessions[cur] = opts.Sessions[""]
			}
		}
		s.opts = opts
	}
	return s, nil
}

// run runs the runners until ctx is done or no server can be served.
func (s *supervisor) run(ctx context.Context) error {
	tick := time.NewTicker(s.opts.poll)
	defer tick.Stop()
	var restart *RestartError
	for {
		if restart == nil {
			s.reconcile(ctx)
		}
		if n := s.active(); n == 0 {
			if restart != nil {
				restart.Sessions = s.sessions()
				s.writeStatus()
				return restart
			}
			if ctx.Err() != nil {
				s.log.Info("agent stopping")
				s.writeStatus()
				return nil
			}
			if !s.waiting() && (!s.opts.WaitEnrolled || len(s.entries) > 0) {
				s.writeStatus()
				return s.result()
			}
		}
		select {
		case ex := <-s.exits:
			var re *RestartError
			if s.exited(ex) && errors.As(ex.err, &re) && restart == nil {
				// The others finish their job tasks, then stop.
				restart = re
				s.drainOnce.Do(func() { close(s.drain) })
			}
		case <-tick.C:
			if restart == nil && ctx.Err() == nil {
				if err := s.readEntries(); err != nil {
					s.log.Warn("could not read the credential store; serving the servers already known", "error", err)
				}
			}
		case <-ctx.Done():
			s.stopAll()
			// The runners stop with ctx; wait for their exits.
			for s.active() > 0 {
				s.exited(<-s.exits)
			}
			s.log.Info("agent stopping")
			s.writeStatus()
			return nil
		}
	}
}

// readEntries reads the servers to serve from the store.
func (s *supervisor) readEntries() error {
	all, err := s.cfg.Store.List()
	if err != nil {
		return err
	}
	if s.opts.Only != "" {
		e, ok := all[s.opts.Only]
		all = map[string]CredEntry{}
		if ok {
			all[s.opts.Only] = e
		}
	}
	s.mu.Lock()
	s.entries = all
	s.mu.Unlock()
	return nil
}

// reconcile starts the runners of servers that should run and stops
// those of servers no longer enrolled.
func (s *supervisor) reconcile(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	now := time.Now()
	for server, r := range s.runners {
		if _, ok := s.entries[server]; ok {
			continue
		}
		if r.running {
			if !r.removed {
				s.log.Info("no longer enrolled with the server; letting it go", "server", server)
				r.removed = true
				r.state, r.err, r.since = stateStopping, "", now
				r.cancel()
				changed = true
			}
			continue
		}
		delete(s.runners, server)
		changed = true
	}
	servers := make([]string, 0, len(s.entries))
	for server := range s.entries {
		servers = append(servers, server)
	}
	slices.Sort(servers)
	for _, server := range servers {
		e := s.entries[server]
		r := s.runners[server]
		switch {
		case r == nil:
			r = &serverRunner{server: server, session: s.sessionFor(server), jobsDir: filepath.Join(s.base, serverDirName(server))}
			s.runners[server] = r
		case r.running:
			continue
		case r.state == stateWaiting && !now.Before(r.retryAt):
		case s.restartStopped(r, e, now):
			s.log.Info("the server's credentials changed; serving it again", "server", server)
		default:
			continue
		}
		s.startLocked(ctx, r)
		changed = true
	}
	if changed {
		s.writeStatusLocked()
	}
}

// restartStopped reports whether a runner that stopped for good starts
// again, given the server's entry now: for new credentials. One whose
// credentials were replaced under it waits a poll first, so credentials
// replaced again and again do not spin it.
func (s *supervisor) restartStopped(r *serverRunner, e CredEntry, now time.Time) bool {
	switch {
	case r.state != stateStopped:
		return false
	case r.anyEntry:
		return now.Sub(r.since) >= s.opts.poll
	}
	return e.RefreshToken != r.stoppedToken
}

// sessionFor is the session a server's first runner continues.
func (s *supervisor) sessionFor(server string) string {
	if id := s.opts.Sessions[server]; id != "" {
		return id
	}
	if id := s.opts.Sessions[""]; id != "" && server == s.opts.Only {
		return id
	}
	return NewSessionID()
}

func (s *supervisor) startLocked(ctx context.Context, r *serverRunner) {
	rctx, cancel := context.WithCancel(ctx)
	r.cancel, r.running, r.removed = cancel, true, false
	r.standbyRetry = r.state == stateWaiting
	if !r.standbyRetry {
		r.state, r.err, r.since = stateConnecting, "", time.Now()
	}
	r.lastToken, r.stoppedToken, r.anyEntry = "", "", false
	cfg := s.cfg
	cfg.Server = r.server
	cfg.JobsDir = r.jobsDir
	cfg.LegacyJobsDir = ""
	if r.server == s.legacy {
		cfg.LegacyJobsDir = s.base
	}
	cfg.Logger = s.log.With("server", r.server)
	cfg.updater = s.update
	cfg.drain = s.drain
	server := r.server
	cfg.onState = func(state string, err error) { s.setState(server, state, err) }
	cfg.onToken = func(token string) { s.setToken(server, token) }
	session := r.session
	go func() {
		err := Run(rctx, cfg, session)
		s.exits <- runnerExit{server: server, err: err}
	}()
}

// setState records a runner's state and writes the status file.
func (s *supervisor) setState(server, state string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runners[server]
	if r == nil || r.removed {
		return
	}
	if r.standbyRetry && state == stateConnecting && err == nil {
		return
	}
	r.standbyRetry = false
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if r.state == state && r.err == msg {
		return
	}
	r.state, r.err, r.since = state, msg, time.Now()
	s.writeStatusLocked()
}

// setToken records the refresh token a runner used.
func (s *supervisor) setToken(server, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runners[server]; r != nil {
		r.lastToken = token
	}
}

// exited records a runner's end, and reports whether it was running.
func (s *supervisor) exited(ex runnerExit) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runners[ex.server]
	if r == nil || !r.running {
		return false
	}
	r.running, r.standbyRetry = false, false
	r.cancel()
	r.lastErr = ex.err
	defer s.writeStatusLocked()
	log := s.log.With("server", ex.server)
	var (
		ce *ConflictError
		re *RestartError
	)
	switch {
	case r.removed:
		delete(s.runners, ex.server)
	case ex.err == nil:
		r.state, r.err = stateStopped, ""
	case errors.As(ex.err, &re):
		r.state, r.err = stateStopped, ex.err.Error()
	case errors.As(ex.err, &ce):
		wait := time.Until(ce.Conflict.Expires)
		wait = min(max(wait, s.opts.minConflictWait), maxConflictWait)
		r.state, r.err, r.retryAt = stateWaiting, ex.err.Error(), time.Now().Add(wait)
		log.Warn("another agent serves this server's cluster; trying again later", "error", ex.err, "retry_in", wait.Round(time.Second))
	default:
		r.state, r.err = stateStopped, ex.err.Error()
		// The token refused is the one the runner used, not whatever
		// the store holds by now: an enroll may have saved the next.
		r.anyEntry = errors.Is(ex.err, ErrCredentialsReplaced)
		r.stoppedToken = r.lastToken
		if r.stoppedToken == "" {
			if e, err := s.cfg.Store.Load(ex.server); err == nil && e != nil {
				r.stoppedToken = e.RefreshToken
			}
		}
		msg := "stopped serving the server"
		if fatal(ex.err) {
			msg += "; enroll again to serve it: " + commandName + " enroll --server " + ex.server
		}
		log.Error(msg, "error", ex.err)
	}
	r.since = time.Now()
	return true
}

// stopAll stops every runner.
func (s *supervisor) stopAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runners {
		if r.running {
			r.cancel()
		}
	}
}

func (s *supervisor) active() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.runners {
		if r.running {
			n++
		}
	}
	return n
}

// waiting reports whether a runner waits out another agent's lease.
func (s *supervisor) waiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runners {
		if !r.running && r.state == stateWaiting {
			return true
		}
	}
	return false
}

// result is Serve's error once no server can be served: nil when none
// is enrolled any more, else why each stopped.
func (s *supervisor) result() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		s.log.Info("enrolled with no server any more; stopping")
		return nil
	}
	servers := make([]string, 0, len(s.runners))
	for server := range s.runners {
		servers = append(servers, server)
	}
	slices.Sort(servers)
	var errs []error
	for _, server := range servers {
		if r := s.runners[server]; r.lastErr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, r.lastErr))
		}
	}
	if len(errs) == 1 {
		return errors.Unwrap(errs[0])
	}
	return errors.Join(errs...)
}

func (s *supervisor) sessions() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for server, r := range s.runners {
		out[server] = r.session
	}
	return out
}

func (s *supervisor) writeStatus() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeStatusLocked()
}

func (s *supervisor) writeStatusLocked() {
	if s.status == "" {
		return
	}
	st := serveStatus{PID: os.Getpid(), Version: ReportedVersion(), Only: s.opts.Only, Updated: time.Now().UTC(),
		Servers: map[string]serverStatus{}}
	for server, r := range s.runners {
		st.Servers[server] = serverStatus{State: r.state, Error: r.err, Since: r.since.UTC(), Session: r.session, JobsDir: r.jobsDir}
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	if err := os.MkdirAll(filepath.Dir(s.status), 0o700); err == nil {
		err = writeFileAtomic(s.status, b, 0o600)
		if err != nil {
			s.log.Warn("could not write the status file", "error", err)
		}
	}
}

// update is the runners' self-update: the first runner to need one
// installs the newest build any enrolled server offers; the others,
// finding it in place, restart with it.
func (s *supervisor) update(ctx context.Context, cl *siteagent.Client, exe, platform, minimum string) (string, error) {
	s.updateMu.Lock()
	defer s.updateMu.Unlock()
	if s.updatedTo != "" {
		return s.updatedTo, nil
	}
	s.mu.Lock()
	others := make([]*siteagent.Client, 0, len(s.entries))
	for server := range s.entries {
		if server == cl.BaseURL {
			continue
		}
		c := s.cfg
		c.Server = server
		others = append(others, c.client())
	}
	s.mu.Unlock()
	v, err := selfUpdateNewest(ctx, cl, others, exe, platform, minimum)
	if err == nil {
		s.updatedTo = v
	}
	return v, err
}
