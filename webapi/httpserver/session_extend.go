package httpserver

import (
	"context"
	"fmt"

	"github.com/htcondor/golang-htcondor/logging"
)

// extendSessionIfDue extends a browser session that requests are still
// using, re-checking the user first, and returns the session the request
// should proceed with: sd itself, sd with its new expiry, or nil when the
// re-check ended it.
//
// The re-check (recheckBrowserSession) runs only when an extension is due
// -- at most once per extensionStep per session -- so a session in steady
// use costs one oracle round a step, not one per request.
func (s *Handler) extendSessionIfDue(ctx context.Context, sessionID string, sd *SessionData) *SessionData {
	store := s.sessionStore
	to, due := store.extensionDue(sd, store.clock())
	if !due {
		return sd
	}
	// The single-page app sends requests in parallel. One of them does the
	// re-check and the write; the rest go on with the session as it is,
	// which is still live.
	key := sessionKey(sessionID)
	if _, busy := s.sessionExtending.LoadOrStore(key, struct{}{}); busy {
		return sd
	}
	defer s.sessionExtending.Delete(key)

	if refusal := s.recheckBrowserSession(ctx, sd); refusal != "" {
		s.logger.Info(logging.DestinationHTTP, "Ending browser session on re-check",
			"username", sd.Username, "session", sessionLogID(sessionID), "reason", refusal)
		store.Delete(sessionID)
		return nil
	}
	if err := store.Extend(sessionID, to); err != nil {
		// The session is still valid until its current expiry; the next
		// request tries again.
		s.logger.Warn(logging.DestinationHTTP, "Could not extend browser session",
			"username", sd.Username, "session", sessionLogID(sessionID), "error", err)
		return sd
	}
	out := cloneSessionData(sd)
	out.ExpiresAt = to
	return out
}

// recheckBrowserSession decides whether sd may be extended, returning why
// not or "". It is the sign-in's own gate, validateWebUIAccess, re-run
// against the session's groups -- which catches the policy changing,
// though not the user leaving a group upstream, since the groups are the
// ones the sign-in brought -- and then the revocation oracles a refresh
// grant is put to, which do see membership where they read it live. An
// oracle that cannot answer is no opinion, as it is for a refresh.
//
// Two oracles judge live membership against an access gate. Asked as for a
// refresh they would apply the MCP gate, and sign out a user the web
// interface admits but MCP does not; they are given the web interface's
// gate instead (gatedOracle).
func (s *Handler) recheckBrowserSession(ctx context.Context, sd *SessionData) string {
	if err := s.validateWebUIAccess(sd.Username, sd.Groups); err != nil {
		return fmt.Sprintf("no longer admitted to the web interface: %v", err)
	}
	for _, oracle := range s.revocationOracles {
		var decision ReauthDecision
		var err error
		if g, ok := oracle.(gatedOracle); ok {
			decision, err = g.CheckGate(ctx, sd.Username, s.validateWebUIAccess)
		} else {
			decision, err = oracle.Check(ctx, sd.Username, nil)
		}
		if err != nil {
			s.logger.Warn(logging.DestinationHTTP, "Revocation oracle failed; treating as no opinion",
				"oracle", oracle.Name(), "username", sd.Username, "error", err)
			continue
		}
		if decision.Status == UserStatusRevoked {
			if decision.Reason == "" {
				return "access revoked by " + oracle.Name()
			}
			return decision.Reason
		}
	}
	return ""
}

// gatedOracle is a revocation oracle that re-reads a user's group
// membership and judges it against an access gate. CheckGate applies the
// gate it is given where Check applies the MCP one.
type gatedOracle interface {
	CheckGate(ctx context.Context, username string, gate func(actor string, groups []string) error) (ReauthDecision, error)
}

var (
	_ gatedOracle = (*systemGroupOracle)(nil)
	_ gatedOracle = (*upstreamUserInfoOracle)(nil)
)
