package httpserver

// A desktop a job serves over VNC on a Unix socket in its sandbox.
//
//	GET /api/v1/jobs/{id}/vnc               is it there, and how to reach it
//	GET /api/v1/jobs/{id}/proxy/rfb/{socket} WebSocket bridged to raw RFB
//
// A job declares the socket with the VNCSocket attribute; see jobvnc.
// Only a job that declares one is probed. A VM-universe job with
// vm_vnc = true declares jobvnc.VMSocketName without saying so, and is
// reached through its VM's own display where its execute point
// publishes no socket (jobvnc's vm.go).

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/gorilla/websocket"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/ratelimit"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
)

// jobVNCDialTimeout bounds reaching the socket for a probe. Shorter
// than the proxy's: a probe is polled.
const jobVNCDialTimeout = 30 * time.Second

// jobVNC states.
const (
	jobVNCNotRunning = "not_running"
	jobVNCWaiting    = "waiting"
	jobVNCReady      = "ready"
	jobVNCInvalid    = "invalid"
)

// jobVNCResponse is GET /api/v1/jobs/{id}/vnc.
type jobVNCResponse struct {
	Declared bool   `json:"declared"`
	Socket   string `json:"socket,omitempty"`
	State    string `json:"state,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	URL      string `json:"url,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// jobVNCProjection is what the probe needs from the ad.
var jobVNCProjection = []string{"ClusterId", "ProcId", "JobStatus", "JobUniverse", "User", jobvnc.Attr, jobvnc.VMConsoleAttr}

// jobVNCTarget is the desktop a job offers.
type jobVNCTarget struct {
	// socket is the declared socket's name.
	socket string
	// vm is set for a VM-universe job: with no socket published, its
	// VM's own display is reached instead.
	vm bool
	// vmName is the name HTCondor gives the job's VM; empty when the ad
	// does not say whose job it is.
	vmName string
}

// jobVNCTargetFromAd reads the desktop a job offers. declared is false
// for a job that offers none; invalid, when not empty, says why what
// it declares cannot be used.
func jobVNCTargetFromAd(ad *classad.ClassAd) (t jobVNCTarget, declared bool, invalid string) {
	universe, _ := ad.EvaluateAttrInt("JobUniverse")
	t.vm = universe == jobvnc.VMUniverse
	if t.vm {
		cluster, _ := ad.EvaluateAttrInt("ClusterId")
		proc, _ := ad.EvaluateAttrInt("ProcId")
		user, _ := ad.EvaluateAttrString("User")
		t.vmName = jobvnc.VMName(user, int(cluster), int(proc))
	}
	if _, present := ad.Lookup(jobvnc.Attr); !present {
		if console, _ := ad.EvaluateAttrBool(jobvnc.VMConsoleAttr); t.vm && console {
			t.socket = jobvnc.VMSocketName
			return t, true, ""
		}
		return t, false, ""
	}
	socket, isString := ad.EvaluateAttrString(jobvnc.Attr)
	if !isString {
		return t, true, jobvnc.Attr + " must be a string naming a socket file"
	}
	if err := jobvnc.ValidateSocket(socket); err != nil {
		return t, true, err.Error()
	}
	t.socket = socket
	return t, true, ""
}

// jobVNCRoute is how one connection reaches a job's desktop.
type jobVNCRoute struct {
	dial jobvnc.Dialer
	// display is the VM's own display, when that is what dial reaches;
	// nil for the declared socket.
	display *jobvnc.Endpoint
}

// resolveJobVNC decides how to reach t now. A job that is not a VM is
// reached on its socket. A VM job is reached on its socket when the
// socket is published in its sandbox, and otherwise on its VM's own
// display, looked up afresh: a display's port is never reused from an
// earlier call, since it can belong to another VM once this one has
// exited.
func resolveJobVNC(ctx context.Context, cache *jobssh.Cache, key jobssh.Key, t jobVNCTarget) (jobVNCRoute, error) {
	unix := func(dctx context.Context) (net.Conn, error) { return cache.DialJobUnix(dctx, key, t.socket) }
	if !t.vm {
		return jobVNCRoute{dial: unix}, nil
	}
	run := jobvnc.SessionRunner(func(sctx context.Context) (jobssh.JobSession, func(), error) {
		return cache.Session(sctx, key)
	})
	found, err := jobvnc.Discover(ctx, run, t.socket)
	if err != nil {
		return jobVNCRoute{}, err
	}
	if found.Published {
		return jobVNCRoute{dial: unix}, nil
	}
	ep, err := found.FindConsole(t.vmName)
	if err != nil {
		return jobVNCRoute{}, err
	}
	return jobVNCRoute{
		dial: func(dctx context.Context) (net.Conn, error) {
			return cache.DialJob(dctx, key, ep.Network, ep.Address)
		},
		display: &ep,
	}, nil
}

// vmDisplayWaitDetail is what a person waiting for a VM's desktop is
// told when its display cannot be reached yet.
func vmDisplayWaitDetail(err error) string {
	var ce *jobvnc.ConsoleError
	switch {
	case errors.Is(err, jobvnc.ErrVMNotStarted), errors.Is(err, jobvnc.ErrVMNoConsole),
		errors.Is(err, jobvnc.ErrVMAmbiguous), errors.As(err, &ce):
		return err.Error()
	default:
		return "the virtual machine's display cannot be looked up yet"
	}
}

// rfbBridgePath is the bridge's URL for a socket in a job.
func rfbBridgePath(job, socket string) string {
	return fmt.Sprintf("/api/v1/jobs/%s/proxy/rfb/%s", job, socket)
}

// handleJobVNC answers whether the job's declared VNC socket is
// serving, and with what.
//
// Scoped to the caller's own job, as the proxy is: reaching a socket
// is a WRITE-level operation at the schedd, so the ad is read with the
// mutate scope rather than the wider read one, and anybody else's job
// is a 404.
func (s *Handler) handleJobVNC(w http.ResponseWriter, r *http.Request, cluster, proc int) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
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
	username := htcondor.GetAuthenticatedUserFromContext(ctx)
	if username == "" {
		s.writeError(w, http.StatusUnauthorized, "Authentication failed: no authenticated identity")
		return
	}
	// The desktop it finds would be refused by the proxy; say so here.
	if refusal := s.refuseJobAppWhileArmed(r, "vnc"); refusal != nil {
		s.writeError(w, http.StatusForbidden, refusal.Error())
		return
	}

	ad, status, msg := s.jobVNCAd(ctx, r, cluster, proc)
	if ad == nil {
		s.writeError(w, status, msg)
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	// Declared or not, from the ad alone: a job that declares nothing
	// is never dialled.
	target, declared, invalid := jobVNCTargetFromAd(ad)
	if !declared {
		s.writeJSON(w, http.StatusOK, jobVNCResponse{Declared: false})
		return
	}
	if invalid != "" {
		s.writeJSON(w, http.StatusOK, jobVNCResponse{Declared: true, State: jobVNCInvalid, Detail: invalid})
		return
	}
	socket := target.socket
	resp := jobVNCResponse{Declared: true, Socket: socket}

	// No starter, no socket to reach: a universe that never has one,
	// or a job that is not running now.
	universe, _ := ad.EvaluateAttrInt("JobUniverse")
	jobStatus, _ := ad.EvaluateAttrInt("JobStatus")
	if jobUniverseRefusesRemoteAccess(universe) || jobStatus != jobStatusRunning {
		resp.State = jobVNCNotRunning
		s.writeJSON(w, http.StatusOK, resp)
		return
	}

	cache, err := s.getOrCreateJobSSHCache()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "job transport cache unavailable")
		return
	}
	key, err := jobTransportKey(ctx, bearerFromRequest(r), nil, cluster, proc)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	lookupCtx, cancelLookup := context.WithTimeout(ctx, jobVNCDialTimeout)
	route, err := resolveJobVNC(lookupCtx, cache, key, target)
	cancelLookup()
	if err != nil {
		// As for a probe that finds no desktop, below.
		cache.CloseWhenIdle(key)
		s.logger.Debug(logging.DestinationHTTP, "VNC probe: no display yet",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
		resp.State = jobVNCWaiting
		resp.Detail = vmDisplayWaitDetail(err)
		s.writeJSON(w, http.StatusOK, resp)
		return
	}
	dial := func(dctx context.Context) (net.Conn, error) {
		dctx, cancel := context.WithTimeout(dctx, jobVNCDialTimeout)
		defer cancel()
		return route.dial(dctx)
	}
	protocol, err := jobvnc.Probe(ctx, dial, jobvnc.ProbeOptions{Host: r.Host, Origin: s.probeOrigin(r)})
	if err == nil && route.display != nil && protocol != jobvnc.RFB {
		// A VM's display is reached only through the RFB bridge.
		err = &jobvnc.NotAnsweringError{Detail: "the virtual machine's display answered, but not with a VNC greeting"}
	}
	if err != nil {
		// No desktop to follow up with, so no reason to keep the
		// transport: while it is open the job cannot finish, and a
		// desktop that has gone away is often a job that is ending,
		// such as a VM that shut down. A later poll opens another.
		cache.CloseWhenIdle(key)
		var na *jobvnc.NotAnsweringError
		detail := "the desktop did not answer"
		if errors.As(err, &na) {
			detail = na.Detail
		}
		s.logger.Debug(logging.DestinationHTTP, "VNC probe: no answer",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
		resp.State = jobVNCWaiting
		resp.Detail = detail
		s.writeJSON(w, http.StatusOK, resp)
		return
	}

	job := s.jobPathID(ctx, cluster, proc)
	resp.State = jobVNCReady
	resp.Protocol = string(protocol)
	if protocol == jobvnc.WebSocket {
		resp.URL = jobProxyPrefix(job, jobProxyTarget{Socket: socket}) + "websockify"
	} else {
		resp.URL = rfbBridgePath(job, socket)
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// jobVNCAd reads what the probe and the bridge need from the caller's
// own job. Scoped as the proxy is: reaching a socket is a WRITE-level
// operation at the schedd, so the mutate scope rather than the wider
// read one, and anybody else's job is not found. With no ad it returns
// the status and message to answer with.
func (s *Handler) jobVNCAd(ctx context.Context, r *http.Request, cluster, proc int) (*classad.ClassAd, int, string) {
	constraint, err := s.jobOwnerScope(ctx, r, cluster, proc, jobScopeMutate)
	if err != nil {
		return nil, http.StatusBadRequest, err.Error()
	}
	ads, err := s.queryJobs(ctx, constraint, &htcondor.QueryOptions{Projection: jobVNCProjection, Limit: 1})
	if err != nil {
		switch {
		case ratelimit.IsRateLimitError(err):
			return nil, http.StatusTooManyRequests, fmt.Sprintf("Rate limit exceeded: %v", err)
		case isAuthenticationError(err):
			return nil, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err)
		default:
			return nil, http.StatusBadGateway, fmt.Sprintf("Query failed: %v", err)
		}
	}
	if len(ads) == 0 {
		return nil, http.StatusNotFound, "Job not found"
	}
	return ads[0], 0, ""
}

// auditJobDesktop records the RFB bridge opening a job's desktop, or
// refusing or failing to. display is the VM display reached in place
// of the socket, if one was.
func (s *Handler) auditJobDesktop(r *http.Request, username string, cluster, proc int, socket string, display *jobvnc.Endpoint, outcome, reason string) {
	e := s.appEvent(r, audit.AppJobDesktop, username, outcome)
	e.Target = username
	e.Subject = fmt.Sprintf("%d.%d", cluster, proc)
	if outcome == audit.OutcomeFailure {
		e.Error = reason
	} else {
		e.Reason = reason
	}
	e.Details = map[string]any{"Socket": socket}
	if display != nil {
		e.Details["VMDisplay"] = display.String()
	}
	s.recordApp(r.Context(), e)
}

// jobStatusRunning is JobStatus for a running job.
const jobStatusRunning = 2

// probeOrigin is the Origin the probe's WebSocket handshake carries:
// the console's own, as the browser's would be.
func (s *Handler) probeOrigin(r *http.Request) string {
	if s.httpBaseURL != "" {
		if u, err := url.Parse(s.httpBaseURL); err == nil && u.Host != "" {
			return u.Scheme + "://" + u.Host
		}
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// handleJobRFBBridge carries a browser's WebSocket to a raw RFB server
// on a socket in the job. Authentication, the armed-session refusal and
// the Origin check are the job proxy's; the schedd decides ownership
// when the transport is opened.
func (s *Handler) handleJobRFBBridge(w http.ResponseWriter, r *http.Request, cluster, proc int, socket string) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}
	username := htcondor.GetAuthenticatedUserFromContext(ctx)
	if username == "" {
		s.writeError(w, http.StatusUnauthorized, "Authentication failed: no authenticated identity")
		return
	}
	if refusal := s.refuseJobAppWhileArmed(r, "rfb-bridge"); refusal != nil {
		s.writeError(w, http.StatusForbidden, refusal.Error())
		return
	}
	if !isWebSocketUpgrade(r) {
		s.writeError(w, http.StatusBadRequest, "the RFB bridge takes a WebSocket upgrade")
		return
	}
	if !s.checkWebSocketOrigin(r) {
		s.logger.Warn(logging.DestinationSecurity,
			"Refusing a WebSocket into a job from another site",
			"user", username, "cluster", cluster, "proc", proc,
			"origin", r.Header.Get("Origin"), "host", r.Host)
		s.writeError(w, http.StatusForbidden, "WebSocket from another origin refused")
		return
	}
	// Only the socket the job declares, read from the caller's own job
	// as the probe reads it. The job proxy reaches any socket in the
	// sandbox; this route is for the one the job offers as a desktop.
	ad, status, msg := s.jobVNCAd(ctx, r, cluster, proc)
	if ad == nil {
		s.writeError(w, status, msg)
		return
	}
	target, declared, invalid := jobVNCTargetFromAd(ad)
	if !declared || invalid != "" || target.socket != socket {
		s.auditJobDesktop(r, username, cluster, proc, socket, nil, audit.OutcomeDenied, "not the declared socket")
		s.writeError(w, http.StatusForbidden,
			fmt.Sprintf("%s is not the VNC socket job %d.%d declares", socket, cluster, proc))
		return
	}
	if universe, _ := ad.EvaluateAttrInt("JobUniverse"); jobUniverseRefusesRemoteAccess(universe) {
		s.writeError(w, http.StatusConflict, remoteAccessRefusalMessage("proxy", cluster, proc, universe))
		return
	}

	cache, err := s.getOrCreateJobSSHCache()
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "job transport cache unavailable")
		return
	}
	key, err := jobTransportKey(ctx, bearerFromRequest(r), nil, cluster, proc)
	if err != nil {
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}

	// Dialled before the upgrade, so a socket that is not there is a
	// 502 rather than a WebSocket that opens and closes at once. Looked
	// up for this connection alone: see resolveJobVNC.
	dctx, cancel := context.WithTimeout(ctx, jobProxyDialTimeout)
	route, err := resolveJobVNC(dctx, cache, key, target)
	var raw net.Conn
	if err == nil {
		raw, err = route.dial(dctx)
	}
	cancel()
	if err != nil {
		cache.CloseWhenIdle(key)
		s.logger.Info(logging.DestinationHTTP, "RFB bridge: could not reach the socket",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
		s.auditJobDesktop(r, username, cluster, proc, socket, route.display, audit.OutcomeFailure, err.Error())
		s.writeError(w, http.StatusBadGateway,
			fmt.Sprintf("could not reach socket %s inside job %d.%d", socket, cluster, proc))
		return
	}

	up := websocket.Upgrader{
		ReadBufferSize:  32 << 10,
		WriteBufferSize: 32 << 10,
		Subprotocols:    []string{"binary"},
		CheckOrigin:     s.checkWebSocketOrigin,
	}
	removeBodyLimit(r)
	// The transport goes with the desktop. A ready probe leaves it
	// cached for this bridge to reuse; once the bridge ends, whichever
	// side ended it, nothing here will come back for it. Left to the
	// cache's idle timer it would be an sshd in the sandbox for up to
	// a quarter of an hour, and the starter finishes no job and
	// transfers no output while one is running: a VM that shuts down
	// under an open viewer, or just after one closed, would sit with
	// its output unsent until then.
	defer cache.CloseWhenIdle(key)
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		_ = raw.Close()
		return
	}
	s.logger.Debug(logging.DestinationHTTP, "RFB bridge open",
		"user", username, "cluster", cluster, "proc", proc, "socket", socket, "vm_display", route.display)
	s.auditJobDesktop(r, username, cluster, proc, socket, route.display, audit.OutcomeSuccess, "")
	if err := jobvnc.Bridge(ws, raw, jobvnc.BridgeOptions{}); err != nil {
		s.logger.Debug(logging.DestinationHTTP, "RFB bridge ended",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
	}
}

// desktopLookupTimeout bounds the ad lookup closeDesktopTransport makes
// once a WebSocket through the job proxy has ended.
const desktopLookupTimeout = 15 * time.Second

// closeDesktopTransport closes the transport behind a WebSocket the job
// proxy carried to socket, once nothing is using it, if socket is the
// desktop the job declares. Called when that WebSocket has ended.
//
// A server that speaks WebSocket itself, websockify or TurboVNC, is
// reached through the job proxy rather than the RFB bridge, and its
// transport must go with the desktop for the same reason: an open one
// keeps the job from finishing. Only the declared socket: an editor's
// WebSocket ends whenever a tab is reloaded, and its transport is worth
// keeping for the idle timeout.
func (s *Handler) closeDesktopTransport(ctx context.Context, r *http.Request, cache *jobssh.Cache, key jobssh.Key, cluster, proc int, socket string) {
	// The request's own context is no guide once its connection has
	// been hijacked and closed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), desktopLookupTimeout)
	defer cancel()
	ad, _, _ := s.jobVNCAd(ctx, r, cluster, proc)
	if ad == nil {
		return
	}
	if declared, _ := ad.EvaluateAttrString(jobvnc.Attr); declared == "" || declared != socket {
		return
	}
	cache.CloseWhenIdle(key)
}

// parseRFBBridgeSocket reads the socket name in /proxy/rfb/{socket},
// allowing one trailing slash and nothing after it.
func parseRFBBridgeSocket(segments []string) (string, error) {
	if len(segments) == 0 || segments[0] == "" {
		return "", errors.New("rfb needs a socket name: /proxy/rfb/{name}")
	}
	if len(segments) > 2 || (len(segments) == 2 && segments[1] != "") {
		return "", errors.New("nothing follows the socket name in /proxy/rfb/{name}")
	}
	if err := jobssh.ValidateSocketName(segments[0]); err != nil {
		return "", err
	}
	return segments[0], nil
}
