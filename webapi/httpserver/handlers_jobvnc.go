package httpserver

// A desktop a job serves over VNC on a Unix socket in its sandbox.
//
//	GET /api/v1/jobs/{id}/vnc               is it there, and how to reach it
//	GET /api/v1/jobs/{id}/proxy/rfb/{socket} WebSocket bridged to raw RFB
//
// A job declares the socket with the VNCSocket attribute; see jobvnc.
// Only a job that declares one is probed.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/gorilla/websocket"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/ratelimit"
	"github.com/htcondor/golang-htcondor/webapi/jobssh"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
)

// jobVNCDialTimeout bounds reaching the socket for a probe. Shorter
// than the proxy's: a probe is polled, and the next poll reuses the
// transport this one started opening.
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
var jobVNCProjection = []string{"ClusterId", "ProcId", "JobStatus", "JobUniverse", jobvnc.Attr}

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

	constraint, err := s.jobOwnerScope(ctx, r, cluster, proc, jobScopeMutate)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ads, err := s.queryJobs(ctx, constraint, &htcondor.QueryOptions{Projection: jobVNCProjection, Limit: 1})
	if err != nil {
		switch {
		case ratelimit.IsRateLimitError(err):
			s.writeError(w, http.StatusTooManyRequests, fmt.Sprintf("Rate limit exceeded: %v", err))
		case isAuthenticationError(err):
			s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		default:
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Query failed: %v", err))
		}
		return
	}
	if len(ads) == 0 {
		s.writeError(w, http.StatusNotFound, "Job not found")
		return
	}
	ad := ads[0]
	w.Header().Set("Cache-Control", "no-store")

	// Declared or not, from the ad alone: a job that declares nothing
	// is never dialled.
	if _, present := ad.Lookup(jobvnc.Attr); !present {
		s.writeJSON(w, http.StatusOK, jobVNCResponse{Declared: false})
		return
	}
	socket, isString := ad.EvaluateAttrString(jobvnc.Attr)
	if !isString {
		s.writeJSON(w, http.StatusOK, jobVNCResponse{Declared: true, State: jobVNCInvalid,
			Detail: jobvnc.Attr + " must be a string naming a socket file"})
		return
	}
	if err := jobvnc.ValidateSocket(socket); err != nil {
		s.writeJSON(w, http.StatusOK, jobVNCResponse{Declared: true, State: jobVNCInvalid, Detail: err.Error()})
		return
	}
	resp := jobVNCResponse{Declared: true, Socket: socket}

	// No starter, no socket to reach: a universe that never has one,
	// or a job that is not running now.
	universe, _ := ad.EvaluateAttrInt("JobUniverse")
	status, _ := ad.EvaluateAttrInt("JobStatus")
	if jobUniverseRefusesRemoteAccess(universe) || status != jobStatusRunning {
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
	dial := func(dctx context.Context) (net.Conn, error) {
		dctx, cancel := context.WithTimeout(dctx, jobVNCDialTimeout)
		defer cancel()
		return cache.DialJobUnix(dctx, key, socket)
	}
	protocol, err := jobvnc.Probe(ctx, dial, jobvnc.ProbeOptions{Host: r.Host, Origin: s.probeOrigin(r)})
	if err != nil {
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
	if msg, refuse := s.refuseRemoteAccessByUniverse(ctx, "proxy", cluster, proc); refuse {
		s.writeError(w, http.StatusConflict, msg)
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
	// 502 rather than a WebSocket that opens and closes at once.
	dctx, cancel := context.WithTimeout(ctx, jobProxyDialTimeout)
	raw, err := cache.DialJobUnix(dctx, key, socket)
	cancel()
	if err != nil {
		s.logger.Info(logging.DestinationHTTP, "RFB bridge: could not reach the socket",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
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
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		_ = raw.Close()
		return
	}
	s.logger.Debug(logging.DestinationHTTP, "RFB bridge open",
		"user", username, "cluster", cluster, "proc", proc, "socket", socket)
	if err := jobvnc.Bridge(ws, raw, jobvnc.BridgeOptions{}); err != nil {
		s.logger.Debug(logging.DestinationHTTP, "RFB bridge ended",
			"user", username, "cluster", cluster, "proc", proc, "socket", socket, "error", err)
	}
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
