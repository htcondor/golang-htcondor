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

// Package gahp is the site agent's GAHP: a golang-gahp blah.Backend
// that runs the gridmanager's `grid_resource = batch site` jobs on the
// clusters its user's site agents serve, through the HTCondor API
// server.
//
// Submit translates the job (jobspec.go), records its manifest in the
// state directory and creates the remote job on the API server the job
// names (servers.go), waiting up to a minute for the agent's verdict. Inputs go out in the background, answering
// the server's transfers/wanted long-poll with only the files the
// manifest lists. Status answers from one bulk call per server per cycle; once
// the remote job has finished, the outputs are fetched into the job's
// Iwd, its memory use is given to the schedd, and only then does the
// job report 4. Cancel deletes the remote job.
package gahp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/bbockelm/golang-gahp/blah"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// UsageSetter gives the schedd a job's memory use, which the gridmanager
// does not copy from the status ad: ResidentSetSize and ImageSize, in
// KiB, set on job clusterID.procID as its owner.
type UsageSetter interface {
	SetUsage(ctx context.Context, clusterID, procID int, residentSetSizeKiB, imageSizeKiB int64) error
}

// Config configures a Backend.
type Config struct {
	// Servers call the API servers a job may name in SiteServer, as the
	// job owner; a job that names none goes to the first. Each one's
	// BaseURL is its server's URL, which siteagent.NormalizeServerURL
	// accepts.
	Servers []*siteagent.UserClient
	// StateDir holds the job records and the digest cache.
	StateDir string
	// Usage, when set, receives each finished job's memory use.
	Usage UsageSetter
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// SubmitWait is how long a submit waits for the agent's verdict
	// (default 60 s); CancelWait likewise for a cancel.
	SubmitWait time.Duration
	CancelWait time.Duration
	// WantedWait is how long each transfers/wanted poll waits (default
	// 60 s).
	WantedWait time.Duration
	// StatusTimeout bounds each server's answer to a bulk status query
	// or a ping (default 60 s).
	StatusTimeout time.Duration
	// MaxTransfers bounds inputs sent and outputs fetched at once
	// (default 4).
	MaxTransfers int
	// FileMode is the mode of outputs written to the Iwd (default 0644).
	FileMode os.FileMode
	// KeepRecords is how long a job record unchanged is kept (default
	// 30 days).
	KeepRecords time.Duration
	// Unavailable, when set, says why this GAHP cannot reach a server:
	// every submit fails with it, so the jobs are held with the reason.
	Unavailable error
}

// Defaults.
const (
	DefaultSubmitWait    = 60 * time.Second
	DefaultCancelWait    = 60 * time.Second
	DefaultWantedWait    = 60 * time.Second
	DefaultStatusTimeout = 60 * time.Second
	DefaultMaxTransfers  = 4
	// awaitingFor is how long a job's inputs are offered for after its
	// submit, whatever its status says.
	awaitingFor = 48 * time.Hour
	// maxFetchFailures is how many times an output fetch may fail
	// before the job is held.
	maxFetchFailures = 5
	// maxGenerations bounds the remote jobs one HTCondor job may make.
	maxGenerations = 1000
)

// Backend is the GAHP's blah.Backend, blah.BulkStatuser and blah.Holder.
type Backend struct {
	cfg     Config
	servers []*server
	byHost  map[string]*server
	log     *slog.Logger
	store   recordStore
	digests *digestCache

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	sem    chan struct{}

	// wantedExitHook, for tests, runs when a wanted loop has found
	// nothing awaiting, before it returns.
	wantedExitHook func(*server)

	mu       sync.Mutex
	records  map[string]*jobRecord // by GridJobID
	fetching map[string]bool
	cleaning map[string]bool
	sending  map[string]bool
}

var (
	_ blah.Backend      = (*Backend)(nil)
	_ blah.BulkStatuser = (*Backend)(nil)
	_ blah.Holder       = (*Backend)(nil)
)

// New returns a Backend, reading the records a GAHP before it left in
// the state directory. A job whose inputs may still be wanted has them
// offered again.
func New(cfg Config) (*Backend, error) {
	if len(cfg.Servers) == 0 && cfg.Unavailable == nil {
		return nil, errors.New("gahp: no server client")
	}
	if cfg.StateDir == "" {
		return nil, errors.New("gahp: no state directory")
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("gahp: state directory: %w", err)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.SubmitWait <= 0 {
		cfg.SubmitWait = DefaultSubmitWait
	}
	if cfg.CancelWait <= 0 {
		cfg.CancelWait = DefaultCancelWait
	}
	if cfg.WantedWait <= 0 {
		cfg.WantedWait = DefaultWantedWait
	}
	if cfg.StatusTimeout <= 0 {
		cfg.StatusTimeout = DefaultStatusTimeout
	}
	if cfg.MaxTransfers <= 0 {
		cfg.MaxTransfers = DefaultMaxTransfers
	}
	if cfg.FileMode == 0 {
		cfg.FileMode = 0o644
	}
	if cfg.KeepRecords <= 0 {
		cfg.KeepRecords = 30 * 24 * time.Hour
	}
	ctx, cancel := context.WithCancel(context.Background())
	b := &Backend{
		cfg:      cfg,
		byHost:   map[string]*server{},
		log:      cfg.Logger,
		store:    recordStore{dir: cfg.StateDir},
		digests:  &digestCache{path: filepath.Join(cfg.StateDir, "digests.json")},
		ctx:      ctx,
		cancel:   cancel,
		sem:      make(chan struct{}, cfg.MaxTransfers),
		fetching: map[string]bool{},
		cleaning: map[string]bool{},
		sending:  map[string]bool{},
	}
	for _, c := range cfg.Servers {
		u, err := siteagent.NormalizeServerURL(c.BaseURL)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("gahp: server: %w", err)
		}
		srv := &server{url: u, host: siteagent.ServerHost(u), c: c, wantedNudge: make(chan struct{}, 1)}
		if b.byHost[srv.host] != nil {
			cancel()
			return nil, fmt.Errorf("gahp: two servers have the host %s", srv.host)
		}
		b.byHost[srv.host] = srv
		b.servers = append(b.servers, srv)
	}
	defaultHost := ""
	if len(b.servers) > 0 {
		defaultHost = b.servers[0].host
	}
	records, errs := b.store.loadAll(time.Now().Add(-cfg.KeepRecords), defaultHost)
	for _, err := range errs {
		b.log.Warn("reading the GAHP's state", "err", err)
	}
	b.records = records
	for _, srv := range b.servers {
		b.startWanted(srv)
	}
	return b, nil
}

// Close stops the background work and waits for it.
func (b *Backend) Close() {
	b.cancel()
	b.wg.Wait()
	if err := b.digests.Save(); err != nil {
		b.log.Warn("saving the digest cache", "err", err)
	}
}

// guard keeps a panic in background work from ending the process: a
// GAHP that exits takes the gridmanager down.
func (b *Backend) guard(what string) {
	if r := recover(); r != nil {
		b.log.Error("background work panicked", "what", what, "panic", r, "stack", string(debug.Stack()))
	}
}

func (b *Backend) saveLocked(r *jobRecord) {
	if err := b.store.save(r); err != nil {
		b.log.Warn("saving a job record", "job", r.id(), "err", err)
	}
}

// ---- servers ----

// jobRef is a job id resolved: the job's server, its cluster and key,
// and the id its record is under.
type jobRef struct {
	srv          *server
	cluster, key string
	id           string
}

// route resolves a job id. An id from before ids named the server is
// the first server's; an id naming a server not listed is refused.
func (b *Backend) route(id string) (jobRef, error) {
	host, cluster, key, ok := siteagent.ParseGridJobID(id)
	if !ok {
		return jobRef{}, blah.Errorf(2, "Malformed job id %q", id)
	}
	var srv *server
	switch {
	case len(b.servers) == 0:
		return jobRef{}, fmt.Errorf("the site GAHP is not set up: %w", b.cfg.Unavailable)
	case host == "":
		srv = b.servers[0]
	default:
		if srv = b.byHost[host]; srv == nil {
			return jobRef{}, fmt.Errorf("job %s is on the server %s, which is not one of this access point's site servers (SITE_GAHP_SERVERS)", id, host)
		}
	}
	return jobRef{srv: srv, cluster: cluster, key: key, id: siteagent.GridJobID(srv.host, cluster, key)}, nil
}

// serverFor is the server a job's SiteServer names, the first when it
// names none. A job may name only a listed server.
func (b *Backend) serverFor(named string) (*server, error) {
	if len(b.servers) == 0 {
		return nil, submitError("The site GAHP is not set up: no servers")
	}
	if named == "" {
		return b.servers[0], nil
	}
	if u, err := siteagent.NormalizeServerURL(named); err == nil {
		for _, srv := range b.servers {
			if srv.url == u {
				return srv, nil
			}
		}
	}
	urls := make([]string, len(b.servers))
	for i, srv := range b.servers {
		urls[i] = srv.url
	}
	return nil, submitError("SiteServer %q is not one of this access point's site servers (SITE_GAHP_SERVERS: %s)",
		named, strings.Join(urls, ", "))
}

// client calls the server with host[:port] host, or is nil.
func (b *Backend) client(host string) *siteagent.UserClient {
	if srv := b.byHost[host]; srv != nil {
		return srv.c
	}
	return nil
}

// ---- submit ----

// Submit creates the remote job for the gridmanager's submit ad.
func (b *Backend) Submit(ctx context.Context, ad *classad.ClassAd) (string, error) {
	if b.cfg.Unavailable != nil {
		return "", submitError("The site GAHP is not set up: %v", b.cfg.Unavailable)
	}
	spec, err := Parse(ad)
	if err != nil {
		return "", err
	}
	srv, err := b.serverFor(spec.Server)
	if err != nil {
		return "", err
	}
	_, hash, ok := blah.SubmitKey(ad)
	if !ok {
		return "", submitError("The submit ad has no JobDirectory, which names the remote job")
	}
	if err := b.digest(spec); err != nil {
		return "", err
	}
	if err := spec.Description.Validate(); err != nil {
		return "", submitError("The job cannot run remotely: %v", err)
	}

	for attempt := 0; ; attempt++ {
		gen, err := b.pickGeneration(ctx, srv, spec.Cluster, hash)
		if err != nil {
			return "", submitError("Reaching the HTCondor API server %s: %v", srv.url, err)
		}
		rec := newRecord(spec, srv.host, hash, gen)
		b.mu.Lock()
		old := b.records[rec.id()]
		if old != nil {
			rec.legacy = old.legacy
		}
		if old != nil && !old.Cancelled {
			// The same job submitted again: keep what was done for it.
			rec.Created, rec.Fetched, rec.OutputsDone, rec.Final = old.Created, old.Fetched, old.OutputsDone, old.Final
			rec.CleanupRequested, rec.OutputError, rec.FetchFailures = old.CleanupRequested, old.OutputError, old.FetchFailures
		}
		b.records[rec.id()] = rec
		b.saveLocked(rec)
		b.mu.Unlock()
		b.startWanted(srv)

		v, err := b.create(ctx, srv, spec, rec.Key)
		if siteagent.StatusOf(err) == http.StatusConflict && attempt == 0 {
			// The key names a live job with another description (an
			// input changed while the gridmanager was away). It is
			// not this job any more: cancel it and make a new one.
			b.log.Warn("a remote job with this key has another description; replacing it", "job", rec.id())
			b.markCancelled(rec.id())
			_, _ = srv.c.DeleteJob(ctx, spec.Cluster, rec.Key, 0)
			continue
		}
		if err != nil {
			b.setAwaiting(rec.id(), false)
			return "", submitError("Creating the job on cluster %q: %v", spec.Cluster, err)
		}
		if v.State == siteagent.JobRefused {
			b.markCancelled(rec.id())
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				defer b.guard("cleanup of a refused job")
				ctx, cancel := context.WithTimeout(b.ctx, 2*time.Minute)
				defer cancel()
				_, _ = srv.c.DeleteJob(ctx, spec.Cluster, rec.Key, 0)
			}()
			reason := v.Ad.HoldReason
			if reason == "" {
				reason = v.Error
			}
			return "", submitError("Cluster %q refused the job: %s", spec.Cluster, reason)
		}
		b.log.Info("submitted", "job", rec.id(), "state", v.State, "batch_job_id", v.Ad.BatchJobID)
		return rec.id(), nil
	}
}

func newRecord(spec *Spec, server, hash string, gen int) *jobRecord {
	r := &jobRecord{
		Server: server, Cluster: spec.Cluster, Key: jobKey(hash, gen), SubmitHash: hash, Generation: gen,
		Iwd: spec.Iwd, Executable: spec.Executable, Outputs: spec.Outputs, Remaps: spec.Remaps,
		NewFiles:  spec.Description.Outputs.NewFiles,
		ClusterID: spec.ClusterID, ProcID: spec.ProcID, HaveProcID: spec.HaveProcID,
		Created: time.Now().UTC(), Fetched: map[string]string{},
	}
	for i, in := range spec.Description.Inputs {
		r.Inputs = append(r.Inputs, recordInput{Name: in.Name, Path: spec.InputPaths[i], Size: in.Size, SHA256: in.SHA256, URL: in.URL})
		if in.URL == "" {
			r.AwaitingInputs = true
		}
	}
	return r
}

// digest fills in each local input's size, digest and mode.
func (b *Backend) digest(spec *Spec) error {
	defer func() {
		if err := b.digests.Save(); err != nil {
			b.log.Warn("saving the digest cache", "err", err)
		}
	}()
	for i := range spec.Description.Inputs {
		in := &spec.Description.Inputs[i]
		if in.URL != "" {
			continue
		}
		size, mode, sum, err := b.digests.Sum(spec.InputPaths[i])
		if err != nil {
			return submitError("Reading input %s: %v", spec.InputPaths[i], err)
		}
		in.Size, in.SHA256 = size, sum
		if in.Mode == 0 || spec.InputPaths[i] == spec.Executable {
			in.Mode = uint32(mode) | in.Mode
		}
	}
	return nil
}

// adoptable says whether a remote job in this state can be this
// submit's: one still alive, never one cancelled, refused or cleaned
// up, which a submit after a hold and release must replace.
func adoptable(state string) bool {
	switch state {
	case siteagent.JobCreated, siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning,
		siteagent.JobHeld, siteagent.JobFinished, siteagent.JobCompleted:
		return true
	}
	return false
}

// pickGeneration finds the generation of the remote job this submit
// is: the newest one this GAHP knows of that is still alive, else the
// next one that the server does not have.
func (b *Backend) pickGeneration(ctx context.Context, srv *server, cluster, hash string) (int, error) {
	gen := 1
	b.mu.Lock()
	for _, r := range b.records {
		if r.SubmitHash == hash && r.Server == srv.host && r.Cluster == cluster && r.Generation > gen {
			gen = r.Generation
		}
	}
	b.mu.Unlock()
	for ; gen <= maxGenerations; gen++ {
		key := jobKey(hash, gen)
		b.mu.Lock()
		r := b.records[siteagent.GridJobID(srv.host, cluster, key)]
		cancelled := r != nil && r.Cancelled
		b.mu.Unlock()
		if cancelled {
			continue
		}
		v, err := srv.c.Job(ctx, cluster, key)
		switch {
		case siteagent.StatusOf(err) == http.StatusNotFound:
			return gen, nil
		case err != nil:
			return 0, err
		case adoptable(v.State):
			return gen, nil
		}
	}
	return 0, fmt.Errorf("the job was submitted more than %d times", maxGenerations)
}

// create creates the job and waits for the agent's verdict, retrying
// a server that is briefly unavailable or asks to slow down.
func (b *Backend) create(ctx context.Context, srv *server, spec *Spec, key string) (*siteagent.JobView, error) {
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		v, err := srv.c.CreateJob(ctx, spec.Cluster, key, spec.Description, b.cfg.SubmitWait)
		if err == nil {
			return v, nil
		}
		lastErr = err
		if !transient(err) || ctx.Err() != nil {
			return nil, err
		}
		wait := siteagent.RetryAfterOf(err)
		if wait <= 0 {
			wait = time.Duration(1<<attempt) * time.Second
		}
		if err := siteagent.Sleep(ctx, min(wait, 15*time.Second)); err != nil {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

// transient says whether a request may succeed if sent again.
func transient(err error) bool {
	switch siteagent.StatusOf(err) {
	case 0:
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (b *Backend) markCancelled(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.records[id]; r != nil && (!r.Cancelled || r.AwaitingInputs) {
		r.Cancelled, r.AwaitingInputs = true, false
		b.saveLocked(r)
	}
}

func (b *Backend) setAwaiting(id string, on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.records[id]; r != nil && r.AwaitingInputs != on {
		r.AwaitingInputs = on
		b.saveLocked(r)
	}
}

// ---- inputs ----

// awaitingLocked says whether a job on server host may want inputs.
func (b *Backend) awaitingLocked(host string) bool {
	cutoff := time.Now().Add(-awaitingFor)
	for _, r := range b.records {
		if r.Server == host && r.AwaitingInputs && !r.Cancelled && r.Created.After(cutoff) {
			return true
		}
	}
	return false
}

// startWanted starts a server's wanted loop if a job there may want
// inputs, or nudges the running one.
func (b *Backend) startWanted(srv *server) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if srv.wantedRuns {
		select {
		case srv.wantedNudge <- struct{}{}:
		default:
		}
		return
	}
	if !b.awaitingLocked(srv.host) || b.ctx.Err() != nil {
		return
	}
	srv.wantedRuns = true
	srv.wantedLoops++
	b.wg.Add(1)
	go b.wantedLoop(srv)
}

// wantedLoop polls a server's transfers/wanted while any job there may
// still want its inputs, and sends each one asked for that its manifest
// lists.
func (b *Backend) wantedLoop(srv *server) {
	defer b.wg.Done()
	// wantedRuns is cleared once: on finding nothing awaiting, under the
	// lock of that check, or else here. A loop started after that clear
	// is another's.
	exited := false
	defer func() {
		b.mu.Lock()
		srv.wantedLoops--
		if !exited {
			srv.wantedRuns = false
		}
		b.mu.Unlock()
	}()
	defer b.guard("the transfers/wanted loop")
	backoff := time.Second
	for {
		b.mu.Lock()
		more := b.awaitingLocked(srv.host)
		if !more || b.ctx.Err() != nil {
			srv.wantedRuns, exited = false, true
			b.mu.Unlock()
			if b.wantedExitHook != nil {
				b.wantedExitHook(srv)
			}
			return
		}
		b.mu.Unlock()
		// The server answers within the wait; a connection that does
		// not is given up on.
		pctx, cancel := context.WithTimeout(b.ctx, b.cfg.WantedWait+time.Minute)
		wanted, err := srv.c.Wanted(pctx, b.cfg.WantedWait)
		cancel()
		if err != nil {
			if b.ctx.Err() != nil {
				return
			}
			wait := max(siteagent.RetryAfterOf(err), backoff)
			b.log.Warn("asking the server which inputs are wanted", "server", srv.url, "err", err, "retry_in", wait)
			backoff = min(2*backoff, time.Minute)
			select {
			case <-b.ctx.Done():
				return
			case <-time.After(wait):
			case <-srv.wantedNudge:
			}
			continue
		}
		backoff = time.Second
		for _, w := range wanted {
			// Transfer ids are the server's own.
			tid := srv.host + " " + w.Transfer
			b.mu.Lock()
			busy := b.sending[tid]
			if !busy {
				b.sending[tid] = true
			}
			b.mu.Unlock()
			if busy {
				continue
			}
			b.wg.Add(1)
			go func() {
				defer b.wg.Done()
				defer func() {
					b.mu.Lock()
					delete(b.sending, tid)
					b.mu.Unlock()
				}()
				defer b.guard("sending an input")
				b.sendInput(srv, w)
			}()
		}
	}
}

// errNotOurs refuses a wanted input of a job this GAHP did not submit:
// another of the user's GAHPs (another schedd) may have.
var errNotOurs = errors.New("not a job this GAHP submitted")

// InputPath is the local file to send for an input the server with
// host[:port] server wants, or why it must not be sent: only a file in
// the manifest of the job on that server, matching it, inside the
// job's Iwd (or its executable).
func (b *Backend) InputPath(server string, w siteagent.WantedInput) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.records[siteagent.GridJobID(server, w.Cluster, w.Key)]
	switch {
	case r == nil:
		return "", errNotOurs
	case r.Cancelled:
		return "", errors.New("the job was cancelled")
	case w.N < 0 || w.N >= len(r.Inputs):
		return "", fmt.Errorf("input %d is not in the job's manifest of %d", w.N, len(r.Inputs))
	}
	in := r.Inputs[w.N]
	switch {
	case in.URL != "" || in.Path == "":
		return "", errors.New("the manifest lists that input as a URL, which the agent fetches itself")
	case in.Name != w.Name || in.Size != w.Size || in.SHA256 != w.SHA256:
		return "", fmt.Errorf("the request (%q, %d bytes, %s) does not match the manifest (%q, %d bytes, %s)",
			w.Name, w.Size, w.SHA256, in.Name, in.Size, in.SHA256)
	case !filepath.IsAbs(in.Path) || (in.Path != r.Executable && !within(r.Iwd, in.Path)):
		return "", fmt.Errorf("%s is outside the job's directory %s", in.Path, r.Iwd)
	}
	return in.Path, nil
}

// sendInput sends one input a server wants, if the manifest allows it.
func (b *Backend) sendInput(srv *server, w siteagent.WantedInput) {
	id := siteagent.GridJobID(srv.host, w.Cluster, w.Key)
	p, err := b.InputPath(srv.host, w)
	if errors.Is(err, errNotOurs) {
		b.log.Debug("an input of another GAHP's job is wanted", "job", id, "n", w.N)
		return
	}
	if err != nil {
		b.log.Warn("refused to send an input", "job", id, "n", w.N, "name", w.Name, "why", err)
		return
	}
	select {
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	case <-b.ctx.Done():
		return
	}
	f, err := os.Open(p) //nolint:gosec // checked against the job's manifest
	if err != nil {
		b.log.Warn("opening an input", "job", id, "path", p, "err", err)
		return
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || fi.Size() != w.Size {
		b.log.Warn("an input changed after the job was submitted; not sending it",
			"job", id, "path", p)
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Minute+time.Duration(w.Size/(256<<10))*time.Second)
	defer cancel()
	if err := srv.c.SendInput(ctx, w, f); err != nil {
		if b.ctx.Err() == nil {
			b.log.Warn("sending an input", "job", id, "path", p, "err", err)
		}
		return
	}
	b.log.Debug("sent an input", "job", id, "path", p, "bytes", w.Size)
}

// ---- status ----

// Status reads one job.
func (b *Backend) Status(ctx context.Context, id string) (*classad.ClassAd, error) {
	ref, err := b.route(id)
	if err != nil {
		return nil, err
	}
	v, err := ref.srv.c.Job(ctx, ref.cluster, ref.key)
	if siteagent.StatusOf(err) == http.StatusNotFound {
		if ad := b.finalAd(ref.id); ad != nil {
			return ad, nil
		}
		return nil, fmt.Errorf("the server has no job %s", id)
	}
	if err != nil {
		return nil, err
	}
	return b.statusAd(ref.id, v), nil
}

// StatusMany reads many jobs in one call per server per thousand, the
// servers at once. The jobs of a server that fails are left out, for
// Status to answer; the error is returned only when every server
// failed.
func (b *Backend) StatusMany(ctx context.Context, ids []string) (map[string]*classad.ClassAd, error) {
	type asked struct {
		record string   // the record's id
		ids    []string // the ids asked for
	}
	type group struct {
		serverIDs []string // the server's ids, in order
		asked     map[string]*asked
	}
	groups := map[*server]*group{}
	for _, id := range ids {
		ref, err := b.route(id)
		if err != nil {
			continue
		}
		g := groups[ref.srv]
		if g == nil {
			g = &group{asked: map[string]*asked{}}
			groups[ref.srv] = g
		}
		sid := siteagent.JobID(ref.cluster, ref.key)
		a := g.asked[sid]
		if a == nil {
			a = &asked{record: ref.id}
			g.asked[sid] = a
			g.serverIDs = append(g.serverIDs, sid)
		}
		a.ids = append(a.ids, id)
	}
	out := map[string]*classad.ClassAd{}
	var (
		mu       sync.Mutex
		failed   error
		answered bool
		wg       sync.WaitGroup
	)
	for _, srv := range b.servers {
		g := groups[srv]
		if g == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer b.guard("a bulk status query")
			for chunk := range slices.Chunk(g.serverIDs, siteagent.MaxBulkStatus) {
				qctx, cancel := context.WithTimeout(ctx, b.cfg.StatusTimeout)
				resp, err := srv.c.JobsStatus(qctx, chunk)
				cancel()
				if err != nil {
					b.log.Warn("asking a server for its jobs' status", "server", srv.url, "err", err)
					mu.Lock()
					failed = err
					mu.Unlock()
					return
				}
				ads := map[string]*classad.ClassAd{}
				for i := range resp.Jobs {
					if a := g.asked[resp.Jobs[i].ID]; a != nil {
						ad := b.statusAd(a.record, &resp.Jobs[i])
						for _, id := range a.ids {
							ads[id] = ad
						}
					}
				}
				for _, sid := range resp.Missing {
					if a := g.asked[sid]; a != nil {
						if ad := b.finalAd(a.record); ad != nil {
							for _, id := range a.ids {
								ads[id] = ad
							}
						}
					}
				}
				mu.Lock()
				answered = true
				maps.Copy(out, ads)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if failed != nil && !answered {
		return out, failed
	}
	return out, nil
}

func (b *Backend) finalAd(id string) *classad.ClassAd {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r := b.records[id]; r != nil && r.Final != nil {
		return toClassAd(*r.Final)
	}
	return nil
}

// statusAd is the status the gridmanager gets for the job whose record
// is under id, starting the output fetch or the clean-up the job's
// state calls for.
func (b *Backend) statusAd(id string, v *siteagent.JobView) *classad.ClassAd {
	ad := v.Ad
	b.mu.Lock()
	r := b.records[id]
	if r != nil && r.AwaitingInputs && v.State != siteagent.JobCreated && v.State != siteagent.JobSubmitting {
		r.AwaitingInputs = false
		b.saveLocked(r)
	}
	b.mu.Unlock()

	exit := false
	switch v.State {
	case siteagent.JobCreated, siteagent.JobSubmitting, siteagent.JobQueued:
		ad.JobStatus = siteagent.StatusIdle
	case siteagent.JobRunning:
		ad.JobStatus = siteagent.StatusRunning
	case siteagent.JobHeld, siteagent.JobRefused:
		ad.JobStatus = siteagent.StatusHeld
	case siteagent.JobCancelRequested, siteagent.JobCancelled, siteagent.JobRemoved:
		ad.JobStatus = siteagent.StatusRemoved
	case siteagent.JobFinished, siteagent.JobCompleted, siteagent.JobCleaning, siteagent.JobCleaned:
		ended := v.State == siteagent.JobFinished || v.State == siteagent.JobCompleted
		if !ended && v.Ad.JobStatus != siteagent.StatusCompleted {
			ad.JobStatus = siteagent.StatusRemoved
			break
		}
		b.mu.Lock()
		switch {
		case r == nil:
			ad = outputHold(v.Ad, "This GAHP has no record of where the job's outputs go (its state directory was lost)")
		case r.OutputError != "":
			ad = outputHold(v.Ad, r.OutputError)
		case r.OutputsDone:
			ad.JobStatus, exit = siteagent.StatusCompleted, true
			if r.Final == nil {
				final := ad
				r.Final = &final
				b.saveLocked(r)
			}
			b.cleanupLocked(r)
		case !ended:
			ad = outputHold(v.Ad, "The job's directory on the cluster was removed before its outputs were fetched")
		default:
			ad.JobStatus = siteagent.StatusRunning
			b.fetchLocked(r, v)
		}
		b.mu.Unlock()
	default:
		if ad.JobStatus == 0 {
			ad.JobStatus = siteagent.StatusRunning
		}
	}
	if ad.JobStatus != siteagent.StatusHeld {
		ad.HoldReason, ad.HoldReasonCode, ad.HoldReasonSubCode = "", 0, 0
	}
	if !exit {
		ad.ExitCode, ad.ExitBySignal, ad.ExitSignal, ad.ExitReason = nil, nil, nil, ""
	}
	return toClassAd(ad)
}

func outputHold(ad siteagent.StatusAd, reason string) siteagent.StatusAd {
	ad.JobStatus = siteagent.StatusHeld
	ad.HoldReason, ad.HoldReasonCode, ad.HoldReasonSubCode = reason, siteagent.HoldCodeTransferOutputError, 0
	return ad
}

// toClassAd is a status ad as the gridmanager reads it.
func toClassAd(s siteagent.StatusAd) *classad.ClassAd {
	ad := classad.New()
	_ = ad.Set("JobStatus", int64(s.JobStatus))
	setStr := func(name, v string) {
		if v != "" {
			_ = ad.Set(name, v)
		}
	}
	setInt := func(name string, v int64) {
		if v != 0 {
			_ = ad.Set(name, v)
		}
	}
	setStr("BatchJobId", s.BatchJobID)
	setStr("WorkerNode", s.WorkerNode)
	if s.ExitCode != nil {
		_ = ad.Set("ExitCode", int64(*s.ExitCode))
	}
	if s.ExitBySignal != nil {
		_ = ad.Set("ExitBySignal", *s.ExitBySignal)
	}
	if s.ExitSignal != nil {
		_ = ad.Set("ExitSignal", int64(*s.ExitSignal))
	}
	setStr("ExitReason", s.ExitReason)
	if s.JobStatus == siteagent.StatusHeld {
		reason := s.HoldReason
		if reason == "" {
			reason = "Held on the cluster with no reason given"
		}
		_ = ad.Set("HoldReason", reason)
		_ = ad.Set("HoldReasonCode", int64(s.HoldReasonCode))
		_ = ad.Set("HoldReasonSubCode", int64(s.HoldReasonSubCode))
	}
	for _, f := range []struct {
		name string
		v    *float64
	}{{"RemoteWallClockTime", s.WallClock}, {"RemoteUserCpu", s.UserCPU}, {"RemoteSysCpu", s.SysCPU}} {
		if f.v != nil {
			_ = ad.Set(f.name, *f.v)
		}
	}
	setInt("CpusProvisioned", int64(s.CpusProvisioned))
	setInt("MemoryProvisioned", s.MemoryProvisioned)
	setInt("ResidentSetSize", s.ResidentSetSize)
	setInt("ImageSize", s.ImageSize)
	return ad
}

// ---- outputs ----

// fetchLocked starts fetching a finished job's outputs, unless that
// is under way.
func (b *Backend) fetchLocked(r *jobRecord, v *siteagent.JobView) {
	if b.fetching[r.id()] || b.ctx.Err() != nil {
		return
	}
	b.fetching[r.id()] = true
	snap := *r
	snap.Fetched = maps.Clone(r.Fetched)
	view := *v
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer func() {
			b.mu.Lock()
			delete(b.fetching, snap.id())
			b.mu.Unlock()
		}()
		defer b.guard("fetching outputs")
		b.fetchOutputs(&snap, &view)
	}()
}

// OutputPath is where output name of job r goes, or why it must not be
// written: only an output the job declared (or, with no
// transfer_output_files, a new top-level file), after remaps, inside
// its Iwd.
func (r *jobRecord) OutputPath(name string) (string, error) {
	local, ok := r.Outputs[name]
	if !ok && r.NewFiles {
		local, ok = r.spec().NewFileLocal(name)
	}
	if !ok {
		return "", fmt.Errorf("the job did not declare an output %q", name)
	}
	if !filepath.IsAbs(local) || !within(r.Iwd, local) || filepath.Clean(local) == filepath.Clean(r.Iwd) {
		return "", fmt.Errorf("%s is outside the job's directory %s", local, r.Iwd)
	}
	return local, nil
}

// fetchOutputs brings a finished job's outputs into its Iwd, gives its
// usage to the schedd, and marks it done.
func (b *Backend) fetchOutputs(r *jobRecord, v *siteagent.JobView) {
	listed := map[string]bool{}
	for _, o := range v.Outputs {
		listed[o.Name] = true
	}
	for name := range r.Outputs {
		if name != StdoutName && name != StderrName && !listed[name] {
			b.failOutputs(r.id(), fmt.Sprintf("The job did not create %q, which transfer_output_files names", name), true)
			return
		}
	}
	for _, o := range v.Outputs {
		local, err := r.OutputPath(o.Name)
		if err != nil {
			b.log.Warn("refused to write an output", "job", r.id(), "name", o.Name, "why", err)
			continue
		}
		if r.Fetched[o.Name] == o.SHA256 {
			continue
		}
		if err := b.fetchOne(r, o, local); err != nil {
			b.log.Warn("fetching an output", "job", r.id(), "name", o.Name, "err", err)
			b.failOutputs(r.id(), fmt.Sprintf("Fetching output %q: %v", o.Name, err), false)
			return
		}
		b.mu.Lock()
		if cur := b.records[r.id()]; cur != nil {
			if cur.Fetched == nil {
				cur.Fetched = map[string]string{}
			}
			cur.Fetched[o.Name] = o.SHA256
			b.saveLocked(cur)
		}
		b.mu.Unlock()
	}
	if r.HaveProcID && b.cfg.Usage != nil && (v.Ad.ResidentSetSize > 0 || v.Ad.ImageSize > 0) {
		img := v.Ad.ImageSize
		if img == 0 {
			img = v.Ad.ResidentSetSize
		}
		if err := b.cfg.Usage.SetUsage(b.ctx, r.ClusterID, r.ProcID, v.Ad.ResidentSetSize, img); err != nil {
			b.log.Warn("setting the job's memory use in the schedd", "job", r.id(),
				"schedd_job", fmt.Sprintf("%d.%d", r.ClusterID, r.ProcID), "err", err)
		}
	}
	b.mu.Lock()
	if cur := b.records[r.id()]; cur != nil {
		cur.OutputsDone, cur.FetchFailures = true, 0
		b.saveLocked(cur)
	}
	b.mu.Unlock()
	b.log.Info("outputs in place", "job", r.id(), "files", len(v.Outputs))
}

// failOutputs counts a failed fetch; the job is held once they are
// too many, or at once when final.
func (b *Backend) failOutputs(id, why string, final bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.records[id]
	if r == nil {
		return
	}
	r.FetchFailures++
	if final || r.FetchFailures >= maxFetchFailures {
		r.OutputError = why
	}
	b.saveLocked(r)
}

// fetchOne fetches output o to local, through a temporary file beside
// it, checking its size and digest.
func (b *Backend) fetchOne(r *jobRecord, o siteagent.OutputFile, local string) error {
	select {
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	case <-b.ctx.Done():
		return b.ctx.Err()
	}
	dir := filepath.Dir(local)
	if !within(r.Iwd, dir) {
		return fmt.Errorf("%s is outside the job's directory", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // inside the job's own Iwd
		return err
	}
	// The server waits up to two minutes for the agent to start
	// sending; after that, allow the file 256 KiB/s.
	ctx, cancel := context.WithTimeout(b.ctx, 5*time.Minute+time.Duration(o.Size/(256<<10))*time.Second)
	defer cancel()
	c := b.client(r.Server)
	if c == nil {
		return fmt.Errorf("the server %s is not one of this access point's site servers (SITE_GAHP_SERVERS)", r.Server)
	}
	body, _, err := c.FetchOutput(ctx, r.Cluster, r.Key, o.N)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	f, err := os.CreateTemp(dir, "."+filepath.Base(local)+".siteagent*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, o.Size+1))
	if err != nil {
		return err
	}
	if n != o.Size || hex.EncodeToString(h.Sum(nil)) != o.SHA256 {
		return fmt.Errorf("received %d bytes that do not match the listing (%d bytes, %s)", n, o.Size, o.SHA256)
	}
	if err := f.Chmod(b.cfg.FileMode); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, local); err != nil {
		return err
	}
	ok = true
	return nil
}

// cleanupLocked asks the server once to remove a completed job's
// directory on the cluster.
func (b *Backend) cleanupLocked(r *jobRecord) {
	c := b.client(r.Server)
	if r.CleanupRequested || b.cleaning[r.id()] || c == nil || b.ctx.Err() != nil {
		return
	}
	b.cleaning[r.id()] = true
	cluster, key, id := r.Cluster, r.Key, r.id()
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		defer b.guard("cleaning up a job")
		ctx, cancel := context.WithTimeout(b.ctx, 2*time.Minute)
		_, err := c.DeleteJob(ctx, cluster, key, 0)
		cancel()
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.cleaning, id)
		if err != nil && siteagent.StatusOf(err) != http.StatusNotFound {
			b.log.Warn("cleaning up a completed job", "job", id, "err", err)
			return
		}
		if cur := b.records[id]; cur != nil {
			cur.CleanupRequested = true
			b.saveLocked(cur)
		}
	}()
}

// ---- cancel, hold, release, ping ----

// Cancel deletes the remote job: cancels it if it is active, and
// removes its directory on the cluster.
func (b *Backend) Cancel(ctx context.Context, id string) error {
	ref, err := b.route(id)
	if err != nil {
		return err
	}
	b.markCancelled(ref.id)
	_, err = ref.srv.c.DeleteJob(ctx, ref.cluster, ref.key, b.cfg.CancelWait)
	if err != nil && siteagent.StatusOf(err) != http.StatusNotFound {
		return fmt.Errorf("cancelling %s: %w", id, err)
	}
	b.log.Info("cancelled", "job", ref.id)
	return nil
}

// Hold holds the job in the batch system.
func (b *Backend) Hold(ctx context.Context, id string) error {
	return b.action(ctx, id, (*siteagent.UserClient).Hold)
}

// Resume releases it.
func (b *Backend) Resume(ctx context.Context, id string) error {
	return b.action(ctx, id, (*siteagent.UserClient).Release)
}

func (b *Backend) action(ctx context.Context, id string,
	do func(*siteagent.UserClient, context.Context, string, string, time.Duration) (*siteagent.JobView, error)) error {
	ref, err := b.route(id)
	if err != nil {
		return err
	}
	v, err := do(ref.srv.c, ctx, ref.cluster, ref.key, b.cfg.CancelWait)
	if err != nil {
		return err
	}
	if v.Error != "" {
		return errors.New(v.Error)
	}
	return nil
}

// Ping succeeds when a server answers this GAHP's credential, the
// servers asked at once. Every server and cluster shares the one
// resource, so a server or a cluster's agent that is away does not
// fail it; its jobs say so.
func (b *Backend) Ping(ctx context.Context, _ string) error {
	if b.cfg.Unavailable != nil || len(b.servers) == 0 {
		// Let the submits fail, so the jobs are held with the reason.
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(b.servers))
	for _, srv := range b.servers {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					errs <- fmt.Errorf("pinging %s: %v", srv.url, r)
				}
			}()
			pctx, pcancel := context.WithTimeout(ctx, b.cfg.StatusTimeout)
			defer pcancel()
			_, err := srv.c.JobsStatus(pctx, []string{})
			errs <- err
		}()
	}
	var err error
	for range b.servers {
		if err = <-errs; err == nil {
			return nil
		}
	}
	return err
}
