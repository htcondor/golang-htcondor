package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// An IDTOKEN handed to the caller: POST /api/v1/idtoken.
//
// The token is the caller's to keep, for HTCondor's own tools to present
// to this access point's schedd -- what `htcondor-api token fetch
// --idtoken` writes to the token directory. It is governed by the
// settings that govern a job's IDTOKEN (job_idtoken.go), since that one
// also ends up readable by its owner.

// userIDTokenPath is the endpoint.
//
//nolint:gosec // G101: a URL path, not a credential
const userIDTokenPath = "/api/v1/idtoken"

// userIDTokenFeature names this mint in a refusal.
//
//nolint:gosec // G101: a phrase for refusals, not a credential
const userIDTokenFeature = "minting an IDTOKEN for you"

// userIDTokenField names the request in a refusal.
const userIDTokenField = "the IDTOKEN"

// DefaultUserIDTokenLifetime is the lifetime of an IDTOKEN asked for
// without one, when HTTP_API_JOB_IDTOKEN_MAX_LIFETIME allows it.
const DefaultUserIDTokenLifetime = 24 * time.Hour

// userIDTokenDefaultLevels are what an IDTOKEN asked for without scopes
// carries, of those the operator allows and the caller holds.
var userIDTokenDefaultLevels = []string{"READ", "WRITE"}

// userIDTokenRequest is the optional JSON body.
type userIDTokenRequest struct {
	// Scopes are HTCondor authorization levels, e.g. "READ".
	Scopes []string `json:"scopes,omitempty"`
	// Lifetime is how long the token is valid, in seconds.
	Lifetime int64 `json:"lifetime,omitempty"`
}

// userIDTokenResponse is the minted token and what it is good for.
type userIDTokenResponse struct {
	Token       string   `json:"token"`
	TrustDomain string   `json:"trust_domain"`
	Subject     string   `json:"subject"`
	Scopes      []string `json:"scopes"`
	ExpiresAt   string   `json:"expires_at"`
}

// handleUserIDToken mints an IDTOKEN for the caller and returns it.
func (h *Handler) handleUserIDToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, err := h.createAuthenticatedContext(r)
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return
	}

	var req userIDTokenRequest
	setBodyLimit(w, r, 64*1024)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		h.writeError(w, http.StatusBadRequest,
			fmt.Sprintf("the body must be empty or JSON of the form {\"scopes\": [...], \"lifetime\": seconds}: %v", err))
		return
	}

	subject, scopes, lifetime, refusal := h.planUserIDToken(ctx, r, req)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	token, jti, exp, err := h.signIDToken(subject, scopes, lifetime)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.logger.Info(logging.DestinationSecurity, "Minted an IDTOKEN for its subject",
		"user", subject,
		"scopes", scopes,
		"lifetime_seconds", int64(lifetime/time.Second),
		"expires_at", exp.UTC().Format(time.RFC3339),
		"jti", jti,
	)
	e := audit.NewAppEvent(audit.AppTokenIssued, subject)
	e.Outcome = audit.OutcomeSuccess
	e.Target = subject
	e.Details = map[string]any{
		"Kind":    "user_idtoken",
		"Scopes":  append([]string(nil), scopes...),
		"Expires": exp.Unix(),
		"Jti":     jti,
	}
	h.recordApp(context.Background(), e)

	w.Header().Set("Cache-Control", "no-store")
	h.writeJSON(w, http.StatusOK, userIDTokenResponse{
		Token:       token,
		TrustDomain: h.trustDomain,
		Subject:     subject,
		Scopes:      scopes,
		ExpiresAt:   exp.UTC().Format(time.RFC3339),
	})
}

// planUserIDToken checks a request against the operator's policy and
// the caller's own credential, and fills in what it left out.
func (h *Handler) planUserIDToken(ctx context.Context, r *http.Request, req userIDTokenRequest) (
	subject string, scopes []string, lifetime time.Duration, refusal *jobIDTokenError) {
	if refusal := h.idTokenPolicy(ctx, r, userIDTokenFeature); refusal != nil {
		return "", nil, 0, refusal
	}

	// An HTCondor token is not exchanged for another: that would renew
	// it, without the refresh token or the sign-in that bound it.
	if bearer, err := extractBearerToken(r); err == nil && !apikey.LooksLikeKey(bearer) {
		if _, scoped := scopedCredential(ctx); !scoped {
			return "", nil, 0, idTokenRefusal(http.StatusForbidden,
				"an HTCondor token cannot be exchanged for another; present an access token from "+
					"htcondor-api token fetch, or sign in to the web interface")
		}
	}

	if len(req.Scopes) > 0 {
		scopes, refusal = h.idTokenScopesFor(ctx, r, req.Scopes, userIDTokenField)
	} else {
		scopes, refusal = h.defaultUserIDTokenScopes(ctx, r)
	}
	if refusal != nil {
		return "", nil, 0, refusal
	}

	maxLifetime := h.idTokenMaxLifetime()
	switch {
	case req.Lifetime < 0:
		return "", nil, 0, idTokenRefusal(http.StatusBadRequest, "lifetime must be positive, in seconds")
	case req.Lifetime == 0:
		lifetime = min(DefaultUserIDTokenLifetime, maxLifetime)
	case req.Lifetime > int64(maxLifetime/time.Second):
		return "", nil, 0, idTokenRefusal(http.StatusBadRequest,
			"lifetime %d exceeds this access point's limit of %d seconds (HTTP_API_JOB_IDTOKEN_MAX_LIFETIME)",
			req.Lifetime, int64(maxLifetime/time.Second)).bySetting(knobs.JobIDTokenMaxLifetime.Name())
	default:
		lifetime = time.Duration(req.Lifetime) * time.Second
	}

	subject, refusal = h.idTokenSubject(ctx, userIDTokenFeature)
	if refusal != nil {
		return "", nil, 0, refusal
	}
	return subject, scopes, lifetime, nil
}

// defaultUserIDTokenScopes is userIDTokenDefaultLevels narrowed to what
// the operator allows and the caller's credential holds.
func (h *Handler) defaultUserIDTokenScopes(ctx context.Context, r *http.Request) ([]string, *jobIDTokenError) {
	held, bounded := h.callerAuthzBound(ctx, r)
	var levels []string
	for _, level := range userIDTokenDefaultLevels {
		if !slices.Contains(h.jobIDTokenScopes, level) {
			continue
		}
		if bounded && !slices.Contains(held, level) {
			continue
		}
		levels = append(levels, level)
	}
	if len(levels) == 0 && !bounded {
		return nil, idTokenRefusal(http.StatusForbidden,
			"this access point grants %s (HTTP_API_JOB_IDTOKEN_SCOPES); name the scopes to ask for",
			describeLevels(h.jobIDTokenScopes)).bySetting(knobs.JobIDTokenScopes.Name())
	}
	if len(levels) == 0 {
		return nil, idTokenRefusal(http.StatusForbidden,
			"nothing to grant: this access point grants %s (HTTP_API_JOB_IDTOKEN_SCOPES), and "+
				"the credential this request was made with holds %s",
			describeLevels(h.jobIDTokenScopes), describeLevels(held))
	}
	return levels, nil
}
