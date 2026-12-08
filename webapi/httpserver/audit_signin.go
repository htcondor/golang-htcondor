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
	"net/url"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// Sign-in flows on an app.session.signin event.
const (
	signInBrowser   = "browser"   // the web UI's own sign-in
	signInAuthorize = "authorize" // a sign-in for an OAuth2 client's authorization
)

// Sessions a successful sign-in gets.
const (
	signInSessionFull      = "full"
	signInSessionPlacement = "placement_only"
)

// Reasons on an app.session.signin event.
const (
	signInNotConfigured     = "sso_not_configured"
	signInIDPRefused        = "idp_refused"
	signInIncomplete        = "incomplete_callback"
	signInInvalidState      = "invalid_state"
	signInOtherBrowser      = "browser_mismatch"
	signInCodeExchange      = "code_exchange_failed"
	signInUserInfo          = "userinfo_failed"
	signInRequirements      = "login_requirements"
	signInNoSubject         = "no_subject"
	signInUnmapped          = "unmapped_identity"
	signInMappingFailed     = "mapping_failed"
	signInGroupPolicy       = "group_policy"
	signInSessionFailed     = "session_failed"
	signInPlacementdMapping = "placementd"
)

// signInAudit is what an app.session.signin event says about the sign-in
// beyond its actor and outcome.
type signInAudit struct {
	flow     string
	clientID string // the OAuth2 client an authorize sign-in is for
	// issuer and idpSubject are the provider's identity for the person,
	// before any local mapping; idpSubject is empty until the provider
	// has answered.
	issuer, idpSubject string
	session            string
	placementIdentity  string
	mapping            string
	idpError           string
}

// signIn is the audit view of a sign-in the provider has answered.
func (li loginIdentity) signIn() signInAudit {
	si := signInAudit{
		flow: signInAuthorize, clientID: li.clientID,
		issuer: li.issuer, idpSubject: li.subject, placementIdentity: li.placementID,
	}
	if li.browser {
		si.flow = signInBrowser
	}
	return si
}

// auditSignIn records the end of one SSO callback. actor is the local
// account the sign-in maps to, "" when it maps to none. A failure before
// the provider named anybody is something any client can provoke, so it
// is recorded once a minute per reason and address.
func (s *Handler) auditSignIn(r *http.Request, si signInAudit, actor, outcome, reason string) {
	if si.idpSubject == "" && outcome != audit.OutcomeSuccess {
		key := "signin\x00" + reason + "\x00" + clientIP(r, s.trustedProxies)
		if !s.auditThrottle.allow(key, auditRefusalEvery, time.Now()) {
			return
		}
	}
	e := s.appEvent(r, audit.AppSessionSignIn, actor, outcome)
	e.Reason = reason
	e.Subject = si.clientID
	e.Details = map[string]any{}
	for k, v := range map[string]string{
		"Flow":              si.flow,
		"Issuer":            si.issuer,
		"IdPSubject":        si.idpSubject,
		"Session":           si.session,
		"PlacementIdentity": si.placementIdentity,
		"Mapping":           si.mapping,
		"IdPError":          si.idpError,
	} {
		if v != "" {
			e.Details[k] = v
		}
	}
	s.recordApp(r.Context(), e)
}

// ssoIssuer names the identity provider: the userinfo's "iss" claim when
// it sent one, else the host of its authorization endpoint.
func (s *Handler) ssoIssuer(claims map[string]any) string {
	if iss, ok := claims["iss"].(string); ok && iss != "" {
		return boundAuditText(iss)
	}
	if s.oauth2Config == nil {
		return ""
	}
	if u, err := url.Parse(s.oauth2Config.Endpoint.AuthURL); err == nil {
		return u.Host
	}
	return ""
}

// idpErrorCode is an OAuth2 error code from the callback's query, kept
// only when it has the form of one ([a-z_], RFC 6749 section 4.1.2.1);
// the description is free text and is not recorded.
func idpErrorCode(code string) string {
	if code == "" || len(code) > 64 {
		return "other"
	}
	for _, c := range code {
		if (c < 'a' || c > 'z') && c != '_' {
			return "other"
		}
	}
	return code
}

// boundAuditText bounds a provider-supplied string recorded in an event.
func boundAuditText(v string) string {
	const maxLen = 256
	if len(v) > maxLen {
		return v[:maxLen]
	}
	return v
}

// auditSignOut records a session ended by its holder.
func (s *Handler) auditSignOut(r *http.Request, sd *SessionData) {
	if sd == nil {
		return
	}
	e := s.appEvent(r, audit.AppSessionSignOut, sd.Username, audit.OutcomeSuccess)
	if sd.PlacementIdentity != "" {
		e.Details = map[string]any{"PlacementIdentity": sd.PlacementIdentity}
	}
	s.recordApp(r.Context(), e)
}
