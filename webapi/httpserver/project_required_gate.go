package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/logging"
)

// With HTTP_API_TOKEN_REQUIRE_PROJECT, a browser session with no project to
// name -- an account with two or more projects and no default, before the
// person selects one -- cannot mint the token its requests present. Left to
// the handlers, that refusal is a 401, which the web UI reads as signed out
// and answers by sending the person to log in again, round and round. This
// gate answers such a session's API requests 409 with the error
// project_required instead, except the ones the UI needs to show the
// session and select a project.

// projectRequiredErrorCode is the error a session that must select a
// project is answered with.
const projectRequiredErrorCode = "project_required"

// projectRequiredOpenPaths are the API paths such a session still reaches.
var projectRequiredOpenPaths = map[string]bool{
	"/api/v1/auth/me":      true,
	"/api/v1/auth/logout":  true,
	"/api/v1/me/project":   true,
	"/api/v1/me/access":    true,
	"/api/v1/placement/me": true,
	brandingPath:           true,
}

// projectRequiredOpenPrefixes are the API subtrees such a session still
// reaches: the placement form, and share links, which carry their own
// authority and mint nothing from the session.
var projectRequiredOpenPrefixes = []string{"/api/v1/placement/me/", "/api/v1/share/"}

// projectRequiredGate answers r, and reports true, when it is an API request
// of a browser session that must select a project first.
func (h *Handler) projectRequiredGate(w http.ResponseWriter, r *http.Request) bool {
	p := r.URL.Path
	if !h.tokenRequireProject || !strings.HasPrefix(p, "/api/") || projectRequiredOpenPaths[p] {
		return false
	}
	for _, prefix := range projectRequiredOpenPrefixes {
		if strings.HasPrefix(p, prefix) {
			return false
		}
	}
	if tok, err := extractBearerToken(r); err == nil && tok != "" {
		return false
	}
	session, ok := h.getSessionFromRequest(r)
	if !ok || !h.sessionNeedsProject(r.Context(), session) {
		return false
	}
	h.writeProjectRequired(w)
	return true
}

// sessionNeedsProject reports whether session has no project its tokens
// could name: none selected, and none for its account to fall back on (a
// records or local account; the placementd's sessions have no fallback). A
// record that cannot be read is left to the mint to report.
func (h *Handler) sessionNeedsProject(ctx context.Context, session *SessionData) bool {
	if session.IsDirectoryMapped() {
		if session.Placement.Project != "" {
			return false
		}
		if session.IsPlacementd() {
			return true
		}
	}
	account := session.Username
	if session.IsDirectoryMapped() {
		account = session.Placement.Account
	}
	if !strings.Contains(account, "@") {
		if h.uidDomain == "" {
			return false
		}
		account += "@" + h.uidDomain
	}
	project, err := h.requiredProjectName(ctx, h.accessAccount(account))
	return err == nil && project == ""
}

// writeProjectRequired answers a session that must select a project.
func (h *Handler) writeProjectRequired(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	if err := json.NewEncoder(w).Encode(ErrorResponse{
		Error:   projectRequiredErrorCode,
		Message: capitalize(errProjectRequired.Error()) + ".",
		Code:    http.StatusConflict,
	}); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to encode error response", "error", err)
	}
}
