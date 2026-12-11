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

package httpserver

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// app.api.request: one event per authenticated /api/v1 request.
//
// Recorded: method, route template (never the raw path or query), status,
// duration, how the caller authenticated, and the client. A job id in the
// path goes in Subject. Never a header, cookie, query string or body.
//
// Not recorded: anything outside /api/v1 (the SPA, static assets, health,
// metrics, sign-in redirects, MCP -- which has its own events), and a
// request nobody was identified on. Of those, a 401 or 403 is recorded as
// app.request.refused, unless a refusal was already recorded for it.
//
// Polling: the web UI re-reads its pages every few seconds. A GET or HEAD
// is recorded at most once a minute per caller, client, route, job, peer
// and status; the next one recorded carries Details.Repeats, the number
// held back since. Every other method is recorded every time.

// auditReadEvery is how often one repeated read is recorded.
const auditReadEvery = time.Minute

// Authentication methods on a request event.
const (
	authViaSessionCookie = "session_cookie"
	authViaOAuth         = "oauth"
	authViaAPIKey        = "api_key"
	authViaHTCondorToken = "htcondor_token"
	authViaUserHeader    = "user_header"
	authViaNone          = "none"
)

// maxAuditSubject bounds a path segment recorded as Subject.
const maxAuditSubject = 128

// auditRESTRequest records one finished /api/v1 request.
func (h *Handler) auditRESTRequest(r *http.Request, call *restCall, status int, d time.Duration) {
	actor, client := call.read()
	route := h.apiRoute(r)
	method := normalizeMethod(r.Method)
	via := h.requestAuthVia(r, client)
	if actor == "" {
		// Nobody was identified. A success here is a public endpoint;
		// a refusal is recorded once, as app.request.refused.
		if (status == http.StatusUnauthorized || status == http.StatusForbidden) && !call.wasRefused() {
			h.auditRefusal(r, "unauthenticated", map[string]any{
				"Method": method, "Route": route, "Auth": via, "Status": status,
			})
		}
		return
	}
	subject := auditRouteSubject(route, r.URL.Path)
	peer := clientIP(r, h.trustedProxies)
	repeats := 0
	if method == http.MethodGet || method == http.MethodHead {
		key := strings.Join([]string{actor, via, client, method, route, subject, peer, strconv.Itoa(status)}, "\x00")
		ok, n := h.auditReads.admit(key, auditReadEvery, time.Now())
		if !ok {
			return
		}
		repeats = n
	}
	e := h.appEvent(r, audit.AppAPIRequest, actor, restAuditOutcome(status))
	e.Subject = subject
	e.Details = map[string]any{
		"Method":     method,
		"Route":      route,
		"Status":     status,
		"DurationMs": d.Milliseconds(),
		"Auth":       via,
	}
	if client != "" {
		e.Details["Client"] = client
	}
	if id, ok := strings.CutPrefix(client, restClientOAuthPrefix); ok {
		e.Details["ClientID"] = id
	}
	if repeats > 0 {
		e.Details["Repeats"] = repeats
	}
	h.recordApp(r.Context(), e)
}

// restAuditOutcome maps a status code onto the audit outcomes.
func restAuditOutcome(status int) string {
	switch {
	case status < 400:
		return audit.OutcomeSuccess
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return audit.OutcomeDenied
	default:
		return audit.OutcomeFailure
	}
}

// requestAuthVia names how r authenticated, from which credential it
// carries (never the credential) and the client the authentication path
// recorded. A bearer that is not this server's OAuth2 grant is a forwarded
// HTCondor token.
func (h *Handler) requestAuthVia(r *http.Request, client string) string {
	switch h.authMethodOf(r) {
	case "api_key":
		return authViaAPIKey
	case "bearer":
		if strings.HasPrefix(client, restClientOAuthPrefix) {
			return authViaOAuth
		}
		return authViaHTCondorToken
	case "session_cookie":
		return authViaSessionCookie
	case "user_header":
		return authViaUserHeader
	}
	return authViaNone
}

// apiRoute is the route template an /api/v1 request is counted and
// audited under: the metrics template where one is defined, else the
// /api/v1 pattern it was routed by. Both are bounded sets; the raw path
// is not. A path no /api/v1 pattern serves falls to the SPA's "/", and
// is named by its "<other>" template rather than by that.
func (h *Handler) apiRoute(r *http.Request) string {
	route := classifyRoute(r.URL.Path)
	if !strings.HasSuffix(route, "<other>") {
		return route
	}
	if isJobProxyPath(r.URL.Path) {
		return "/api/v1/jobs/{id}/proxy/*"
	}
	if h.mux != nil {
		if _, pattern := h.mux.Handler(r); strings.HasPrefix(pattern, "/api/v1/") {
			return pattern
		}
	}
	return route
}

// auditRouteSubject is the job id in a job route's path, or "".
func auditRouteSubject(route, path string) string {
	var rest string
	switch {
	case strings.HasPrefix(route, "/api/v1/jobs/{id}"):
		rest = strings.TrimPrefix(path, "/api/v1/jobs/")
	case strings.HasPrefix(route, "/api/v1/utilization/for-job/{id}"):
		rest = strings.TrimPrefix(path, "/api/v1/utilization/for-job/")
	default:
		return ""
	}
	id, _, _ := strings.Cut(rest, "/")
	if len(id) > maxAuditSubject {
		id = id[:maxAuditSubject]
	}
	return id
}

// auditCoalescer admits an event once per key per interval and counts
// the ones it holds back.
type auditCoalescer struct {
	mu sync.Mutex
	m  map[string]*coalesced
}

type coalesced struct {
	until time.Time
	held  int
}

// admit reports whether an event for key may be recorded now, and how
// many were held back since the last one admitted. Past auditThrottleMax
// keys, expired ones are swept and their counts dropped.
func (c *auditCoalescer) admit(key string, every time.Duration, now time.Time) (ok bool, held int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, found := c.m[key]; found {
		if now.Before(e.until) {
			e.held++
			return false, 0
		}
		held = e.held
		e.until, e.held = now.Add(every), 0
		return true, held
	}
	if c.m == nil {
		c.m = make(map[string]*coalesced)
	}
	if len(c.m) >= auditThrottleMax {
		for k, e := range c.m {
			if !now.Before(e.until) {
				delete(c.m, k)
			}
		}
		if len(c.m) >= auditThrottleMax {
			clear(c.m)
		}
	}
	c.m[key] = &coalesced{until: now.Add(every)}
	return true, 0
}
