package httpserver

// One file out of a running job's scratch directory, by share URL.
//
// The output share serves the spooled sandbox, which for a running
// vanilla job does not hold the files yet: they are on the execute node.
// The only way to them while the job runs is condor_ssh_to_job, so the
// redeem goes there -- through the same cached transport the terminal
// and the job proxy use -- and streams the file straight from a `cat`
// in the sandbox into the response. Nothing is staged here, so there is
// no storage on this server to bound or expire.
//
// Routes:
//
//	POST /api/v1/jobs/{id}/jobfile/share   mint, as an authenticated owner
//	GET  /api/v1/share/jobfile?t=<token>   redeem, possession is the auth

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/jobfile"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// jobFileHeaderTimeout bounds how long the command in the sandbox may
// take to say whether it will serve the file. It resolves one path and
// stats one file, so anything near this is a wedged execute node.
const jobFileHeaderTimeout = 60 * time.Second

// jobRunningStatus is JobStatus for a running job, the only state with a
// starter to reach.
const jobRunningStatus = 2

// jobFileLimit is the largest file a job-file URL serves.
func (s *Handler) jobFileLimit() int64 {
	if s.jobFileMaxBytes > 0 {
		return s.jobFileMaxBytes
	}
	return jobfile.DefaultMaxBytes
}

// ShareJobFileRequest is the body for POST /api/v1/jobs/{id}/jobfile/share.
type ShareJobFileRequest struct {
	// Path is the file, relative to the job's scratch directory.
	Path       string `json:"path"`
	TTLSeconds int    `json:"ttl_seconds,omitempty"`
}

// ShareJobFileResponse is what a mint returns.
type ShareJobFileResponse struct {
	URL         string    `json:"url"`
	Path        string    `json:"path"`
	ContentType string    `json:"content_type"`
	ExpiresAt   time.Time `json:"expires_at"`
	TTLSeconds  int       `json:"ttl_seconds"`
	Owner       string    `json:"owner"`
}

// handleJobFileShare handles POST /api/v1/jobs/{id}/jobfile/share: mint a
// short-lived URL for one file in the caller's own running job.
//
// The file itself is not looked at here; the redeem resolves it, and says
// so if it is missing, outside the scratch directory or too large. What
// is checked is everything that would make the URL useless or wrong
// whatever the file: the path's shape, that the job is the caller's, and
// that it is running.
func (s *Handler) handleJobFileShare(w http.ResponseWriter, r *http.Request, jobID string) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !s.requireSSHToJob(w) || s.refusePlacementdShare(w, r) {
		return
	}
	if s.signingKeyPath == "" || s.shareSigner == nil {
		s.writeError(w, http.StatusNotImplemented,
			"Share URLs require HTTP_API_SIGNING_KEY (or SEC_TOKEN_POOL_SIGNING_KEY_FILE) to be configured")
		return
	}
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	cluster, proc, err := parseJobID(jobID)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid job ID: %v", err))
		return
	}

	var req ShareJobFileRequest
	if r.Body == nil {
		s.writeError(w, http.StatusBadRequest, `A body naming the file is required: {"path": "..."}`)
		return
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	rel, err := jobfile.CleanPath(req.Path)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	owner := ownerFromActor(htcondor.GetAuthenticatedUserFromContext(ctx))
	if owner == "" {
		s.writeError(w, http.StatusUnauthorized, "Could not determine authenticated user")
		return
	}
	// The caller's own job only, as for the output share: the URL reads
	// as the owner, and a mint for somebody else's job would either fail
	// at the redeem or, on a permissive pool, serve their files under
	// the minter's name.
	status, msg := s.jobFileTarget(ctx, cluster, proc, ownerscope.InProject(ctx, s.ownerClause(owner)))
	if status != http.StatusOK {
		s.writeError(w, status, msg)
		return
	}

	authz, err := shareurl.GrantAuthz(shareurl.KindJobFile, callerToken(ctx))
	if err != nil {
		s.writeError(w, http.StatusForbidden, err.Error())
		return
	}
	ttl := shareurl.ClampTTL(shareurl.KindJobFile, time.Duration(req.TTLSeconds)*time.Second)
	exp := time.Now().Add(ttl)
	tok, err := s.signShareToken(shareurl.Payload{
		Schedd:  routedSchedd(ctx),
		Cluster: cluster,
		Proc:    proc,
		Owner:   owner,
		Exp:     exp.Unix(),
		Kind:    shareurl.KindJobFile,
		Authz:   authz,
		File:    rel,
	})
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Failed to sign token: %v", err))
		return
	}
	ct, _ := jobfile.ContentType(rel)
	s.writeJSON(w, http.StatusOK, ShareJobFileResponse{
		URL:         fmt.Sprintf("%s/api/v1/share/jobfile?t=%s", s.publicBaseURLFor(r), tok),
		Path:        rel,
		ContentType: ct,
		ExpiresAt:   exp,
		TTLSeconds:  int(ttl.Seconds()),
		Owner:       owner,
	})
}

// jobFileTarget checks that the job constraint names exists, can be
// reached through a starter, and is running. It returns 200, or the
// status and message to refuse with.
func (s *Handler) jobFileTarget(ctx context.Context, cluster, proc int, ownerClause string) (int, string) {
	constraint := fmt.Sprintf("ClusterId == %d && ProcId == %d && %s", cluster, proc, ownerClause)
	ads, err := s.queryJobs(ctx, constraint, &htcondor.QueryOptions{
		Projection: []string{"ClusterId", "ProcId", "JobStatus", "JobUniverse"},
		Limit:      1,
	})
	if err != nil {
		s.logger.Info(logging.DestinationHTTP, "Job lookup for a job-file share failed",
			"cluster", cluster, "proc", proc, "error", err)
		return http.StatusBadGateway, fmt.Sprintf("Could not look up job %d.%d at its access point", cluster, proc)
	}
	if len(ads) == 0 {
		// Missing and somebody else's look the same, on purpose.
		return http.StatusNotFound, fmt.Sprintf("Job %d.%d not found; it may have left the queue", cluster, proc)
	}
	if universe, ok := ads[0].EvaluateAttrInt("JobUniverse"); ok && jobUniverseRefusesRemoteAccess(universe) {
		return http.StatusConflict, fmt.Sprintf("Job %d.%d (JobUniverse=%d) runs under no starter, so a file "+
			"cannot be read from it while it runs; fetch its output sandbox instead", cluster, proc, universe)
	}
	if st, _ := ads[0].EvaluateAttrInt("JobStatus"); st != jobRunningStatus {
		return http.StatusConflict, fmt.Sprintf("Job %d.%d is not running (JobStatus=%d). A job-file URL reads "+
			"from the execute node, which only holds the files while the job runs; once it has finished, "+
			"fetch its output sandbox instead", cluster, proc, st)
	}
	return http.StatusOK, ""
}

// handleSharedJobFile handles GET and HEAD /api/v1/share/jobfile?t=<token>.
// Possession of the URL is the only authorization; a session cookie on
// the request is ignored. The token fixes the job and the path, and
// nothing else in the request is read.
func (s *Handler) handleSharedJobFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !s.requireSSHToJob(w) {
		return
	}
	if s.signingKeyPath == "" || s.shareSigner == nil {
		s.writeError(w, http.StatusNotImplemented, "Share URLs are not configured")
		return
	}
	tok := r.URL.Query().Get("t")
	if tok == "" {
		s.writeError(w, http.StatusBadRequest, "Missing token")
		return
	}
	payload, err := s.verifyShareToken(tok, shareurl.KindJobFile)
	if err != nil {
		// Don't leak which check failed (signature vs expiry vs kind).
		s.logger.Info(logging.DestinationHTTP, "Job-file share token rejected", "error", err)
		s.writeError(w, http.StatusUnauthorized, "Invalid or expired token")
		return
	}
	// Checked again although the minter checked it: the token is the
	// minter's word, and a path that escapes is not something to take
	// on anybody's word.
	rel, err := jobfile.CleanPath(payload.File)
	if err != nil {
		s.writeError(w, http.StatusForbidden, "This URL names a path that is not served: "+err.Error())
		return
	}
	// A captured command output has no telling name, so its token
	// carries the type it was minted as -- one of the passive types or
	// a download, never anything a browser would run.
	ct, inline := jobfile.ContentType(rel)
	filename := rel
	if payload.Type != "" {
		var ok bool
		if inline, ok = jobfile.ServedType(payload.Type); !ok {
			s.writeError(w, http.StatusForbidden, "This URL names a content type that is not served")
			return
		}
		ct, filename = payload.Type, jobfile.StdoutFilename(payload.Type)
	}
	authz, err := shareurl.RedeemAuthz(payload)
	if err != nil {
		s.logger.Info(logging.DestinationHTTP, "Share token refused", "job_id", payload.JobID(), "error", err)
		s.writeError(w, http.StatusForbidden, "This URL does not authorize this operation")
		return
	}
	ctx, err := s.redeemContext(r, payload.Owner, authz)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "Failed to build redeem context", "error", err)
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if ctx, err = s.shareRedeemTarget(ctx, payload); err != nil {
		s.writeShareTargetError(w, payload, err)
		return
	}
	if status, msg := s.jobFileTarget(ctx, payload.Cluster, payload.Proc, s.ownerClause(payload.Owner)); status != http.StatusOK {
		s.writeError(w, status, msg)
		return
	}

	done, refused := s.jobFileGate.enter(tok, jobFileGateKey(payload))
	if refused != "" {
		w.Header().Set("Retry-After", "10")
		s.writeError(w, http.StatusTooManyRequests, refused)
		return
	}
	defer done()

	stream := r.Method == http.MethodGet
	limit := s.jobFileLimit()
	file, err := s.openJobFile(ctx, payload.Cluster, payload.Proc, rel, limit, stream)
	if err != nil {
		s.writeJobFileError(w, payload, rel, err)
		return
	}
	defer file.Close()

	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Disposition", jobfile.Disposition(filename, inline))
	h.Set("Content-Length", strconv.FormatInt(file.size, 10))
	// The content is whatever the job wrote. A browser must neither
	// sniff it into something that runs nor run anything in it with
	// this server's origin; an image or text still displays.
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if !stream {
		return
	}
	// The whole download has a time limit, and so does each wait on the
	// job: either ends it, closing the session into the job.
	expired := make(chan struct{})
	rc := http.NewResponseController(w)
	limitTimer := time.AfterFunc(s.jobFileTiming.streamLimit(file.size), func() {
		close(expired)
		_ = rc.SetWriteDeadline(time.Now())
		file.Close()
	})
	defer limitTimer.Stop()
	body := newIdleReader(file.body, s.jobFileTiming.readIdle(), file.Close)
	n, err := io.CopyN(limitedWriter{w: newProgressWriter(w), done: expired}, body, file.size)
	if err != nil {
		select {
		case <-expired:
			err = errJobFileTimeLimit
		default:
		}
		// Headers are gone; all that is left is to say so in the log. A
		// file that shrank mid-read lands here too, as a short body.
		s.logger.Info(logging.DestinationHTTP, "Job-file download ended early",
			"job_id", payload.JobID(), "path", rel, "sent", n, "size", file.size, "error", err)
		return
	}
	s.logger.Info(logging.DestinationHTTP, "Served a job file by share URL",
		"job_id", payload.JobID(), "owner", payload.Owner, "path", rel, "bytes", n)
}

// jobFileStream is an open read of one job file.
type jobFileStream struct {
	size  int64
	body  io.Reader
	close func()
	once  sync.Once
}

// Close ends the read; it may be called more than once, and from
// another goroutine than the one reading.
func (f *jobFileStream) Close() { f.once.Do(f.close) }

// jobFileGateKey names the job a payload reads from.
func jobFileGateKey(p *shareurl.Payload) string {
	return fmt.Sprintf("%s/%d.%d", p.Schedd, p.Cluster, p.Proc)
}

// openJobFile runs the jobfile command in cluster.proc as ctx's caller
// and reads its header. With stream set, body yields the file's bytes.
func (s *Handler) openJobFile(ctx context.Context, cluster, proc int, rel string, limit int64, stream bool) (*jobFileStream, error) {
	cache, err := s.getOrCreateJobSSHCache()
	if err != nil {
		return nil, fmt.Errorf("job transport cache unavailable: %w", err)
	}
	key, err := jobTransportKey(ctx, "", nil, cluster, proc)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, jobProxyDialTimeout)
	sess, release, err := cache.Session(dialCtx, key)
	cancel()
	if err != nil {
		return nil, err
	}
	closeAll := func() {
		_ = sess.Close()
		release()
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("reading from the job: %w", err)
	}
	if err := sess.Start(jobfile.Command(rel, limit, stream)); err != nil {
		closeAll()
		return nil, fmt.Errorf("starting the read in the job: %w", err)
	}

	// A wedged sandbox must not hold the request forever: closing the
	// session unblocks the read below.
	wedged := time.AfterFunc(jobFileHeaderTimeout, func() { _ = sess.Close() })
	br := bufio.NewReader(stdout)
	size, err := jobfile.ReadHeader(br, rel, limit)
	if !wedged.Stop() && err != nil {
		err = fmt.Errorf("the job did not answer within %s: %w", jobFileHeaderTimeout, err)
	}
	if err != nil {
		closeAll()
		return nil, err
	}
	return &jobFileStream{size: size, body: br, close: closeAll}, nil
}

// writeJobFileError answers a redeem whose file could not be opened.
func (s *Handler) writeJobFileError(w http.ResponseWriter, p *shareurl.Payload, rel string, err error) {
	var ref *jobfile.Refusal
	if errors.As(err, &ref) {
		status := http.StatusForbidden
		switch ref.Code {
		case jobfile.CodeNotFound:
			status = http.StatusNotFound
		case jobfile.CodeTooLarge:
			status = http.StatusRequestEntityTooLarge
		case jobfile.CodeNoScratch:
			status = http.StatusBadGateway
		}
		s.writeError(w, status, ref.Error())
		return
	}
	s.logger.Info(logging.DestinationHTTP, "Could not read a job file for a share URL",
		"job_id", p.JobID(), "path", rel, "error", err)
	if errors.Is(err, jobssh.ErrTooManySessions) {
		s.writeError(w, http.StatusServiceUnavailable,
			"The job already has as many open connections as it allows; close a terminal and try again")
		return
	}
	// Whoever holds the URL is not authenticated, so the detail -- which
	// names daemons and addresses -- stays in the log.
	s.writeError(w, http.StatusBadGateway, "Could not reach the job through condor_ssh_to_job; "+
		"it may have just finished, or its execute node cannot be reached right now")
}
