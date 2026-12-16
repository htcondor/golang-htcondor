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
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
)

// Application events for the audit journal.
//
// A security decision, or an action this server takes on somebody's
// behalf, is recorded twice: as a log line on the security destination,
// for an operator reading the log, and as an app.* event in the daemon's
// audit journal, which verbosity settings cannot silence. The event
// types are listed in the audit package.

// auditHolder holds the recorder events go to. The daemon that owns the
// journal is built after this server, so the recorder is installed late
// and read concurrently.
type auditHolder struct {
	p atomic.Pointer[audit.AppRecorder]
}

func (a *auditHolder) set(r audit.AppRecorder) {
	if r == nil {
		a.p.Store(nil)
		return
	}
	a.p.Store(&r)
}

func (a *auditHolder) get() audit.AppRecorder {
	if p := a.p.Load(); p != nil {
		return *p
	}
	return nil
}

// SetAuditRecorder installs the recorder for this server's application
// events, and for the MCP server and the site-app library it holds. nil
// records nothing.
func (h *Handler) SetAuditRecorder(r audit.AppRecorder) {
	h.auditRec.set(r)
	if h.mcpServer != nil {
		h.mcpServer.SetAuditRecorder(r)
	}
	if h.siteAppJournal != nil {
		h.siteAppJournal.SetRecorder(r)
	}
}

// recordApp records an application event. Safe on a nil Handler and with
// no recorder installed.
func (h *Handler) recordApp(ctx context.Context, e audit.AppEvent) {
	if h == nil {
		return
	}
	r := h.auditRec.get()
	if r == nil {
		return
	}
	r.RecordApp(ctx, e)
}

// appEvent starts an event of typ for a request: the actor, the client
// address and the outcome. A nil request leaves the peer empty.
func (h *Handler) appEvent(r *http.Request, typ, actor, outcome string) audit.AppEvent {
	e := audit.NewAppEvent(typ, actor)
	e.Outcome = outcome
	if r != nil {
		e.Peer = clientIP(r, h.trustedProxies)
	}
	return e
}

// outcomeOf is success for a nil error and failure otherwise.
func outcomeOf(err error) string {
	if err != nil {
		return audit.OutcomeFailure
	}
	return audit.OutcomeSuccess
}

// errText is err's text, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// contextActor is the authenticated user on ctx, or "".
func contextActor(ctx context.Context) string {
	return htcondor.GetAuthenticatedUserFromContext(ctx)
}

// auditThrottle limits an event to one per key per interval. It is for
// events a caller can repeat at will -- an API key's every use, a
// refusal an unauthenticated peer can provoke -- where the first in a
// while says everything the rest would.
type auditThrottle struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// auditThrottleMax bounds the keys remembered. Past it, expired keys are
// swept, and if that is not enough the map starts again: the cost is a
// repeated event, never a lost first one.
const auditThrottleMax = 10000

// allow reports whether an event for key may be recorded now, and if so
// holds the next one off for every.
func (t *auditThrottle) allow(key string, every time.Duration, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if until, ok := t.until[key]; ok && now.Before(until) {
		return false
	}
	if t.until == nil {
		t.until = make(map[string]time.Time)
	}
	if len(t.until) >= auditThrottleMax {
		for k, until := range t.until {
			if !now.Before(until) {
				delete(t.until, k)
			}
		}
		if len(t.until) >= auditThrottleMax {
			clear(t.until)
		}
	}
	t.until[key] = now.Add(every)
	return true
}

// Intervals for throttled events.
const (
	// auditUseEvery is how often one API key's use from one address is
	// recorded.
	auditUseEvery = time.Hour
	// auditRefusalEvery is how often one kind of refusal of one address
	// is recorded.
	auditRefusalEvery = time.Minute
)

// Flows on an app.consent event.
const (
	consentAuthorize       = "authorize"        // OAuth2 authorization-code consent
	consentDevice          = "device"           // OAuth2 device-code approval
	consentPlacementDevice = "placement_device" // a placement token's device approval
	consentSSHLogin        = "ssh_login"        // the SSH gateway's login approval
)

// Reasons on an app.consent event the server refused.
const (
	consentRateLimited = "rate_limited"
	consentStaleForm   = "stale_form"
)

// auditConsent records a person approving or denying a client's request
// for access (Outcome success or denied), or the server refusing the
// attempt (failure, with reason). Never the user code: it is the handle
// that approves a pending request.
func (h *Handler) auditConsent(r *http.Request, actor, flow, outcome, reason, clientID string, scopes []string) {
	if outcome == audit.OutcomeFailure {
		// A refusal is something a caller can repeat at will.
		key := "consent\x00" + flow + "\x00" + reason + "\x00" + clientIP(r, h.trustedProxies)
		if !h.auditThrottle.allow(key, auditRefusalEvery, time.Now()) {
			return
		}
	}
	e := h.appEvent(r, audit.AppConsent, actor, outcome)
	e.Reason = reason
	e.Target = actor
	e.Subject = clientID
	e.Details = map[string]any{"Flow": flow}
	if scopes != nil {
		e.Details["Scopes"] = append([]string(nil), scopes...)
	}
	h.recordApp(r.Context(), e)
}

// auditConsentGranted records an approval, and the project its approver
// limited it to, if any.
func (h *Handler) auditConsentGranted(r *http.Request, actor, flow, clientID string, scopes []string, project string) {
	e := h.appEvent(r, audit.AppConsent, actor, audit.OutcomeSuccess)
	e.Target = actor
	e.Subject = clientID
	e.Details = map[string]any{"Flow": flow, "Scopes": append([]string(nil), scopes...)}
	if project != "" {
		e.Details["ProjectLimit"] = project
	}
	h.recordApp(r.Context(), e)
}

// auditRefusal records a request refused before anybody was identified:
// once a minute per reason and client address, since the client can
// repeat it at will. The claimed user is never recorded; an unverified
// claim is not an actor.
func (h *Handler) auditRefusal(r *http.Request, reason string, details map[string]any) {
	// The request event leaves a refused request to this one, recorded
	// or throttled.
	restCallFrom(r.Context()).markRefused()
	peer := clientIP(r, h.trustedProxies)
	if !h.auditThrottle.allow("refused\x00"+reason+"\x00"+peer, auditRefusalEvery, time.Now()) {
		return
	}
	e := h.appEvent(r, audit.AppRequestRefused, "", audit.OutcomeDenied)
	e.Reason = reason
	e.Details = details
	h.recordApp(r.Context(), e)
}

// auditStreamEnded records a long-lived stream ended because the caller
// may no longer read what it carries.
func (h *Handler) auditStreamEnded(ctx context.Context, r *http.Request, stream, subject, reason string) {
	actor := contextActor(ctx)
	if actor == "" && r != nil {
		if sess, ok := h.getSessionFromRequest(r); ok {
			actor = sess.Username
		}
	}
	e := h.appEvent(r, audit.AppStreamEnded, actor, audit.OutcomeDenied)
	e.Reason = "privilege_lapsed"
	e.Error = reason
	e.Subject = subject
	e.Details = map[string]any{"Stream": stream}
	h.recordApp(ctx, e)
}
