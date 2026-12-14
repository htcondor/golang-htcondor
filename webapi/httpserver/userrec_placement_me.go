package httpserver

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"context"

	"github.com/htcondor/golang-htcondor/logging"
)

// The placement token endpoints (/api/v1/placement/me, /me/token) for an
// identity the schedd's owner records map. Their names and wire format are
// the placementd's; the token is minted here, with the pool signing key,
// for the record's account: its levels (narrowed by what was asked), the
// chosen project when the account is a member of it, and a lifetime of
// HTTP_API_PLACEMENT_TOKEN_LIFETIME capped at the account's mapping expiry.
// The record is read for every request.

// placementMeDirectory is the directory that answers /me and /me/token for
// session: the one that mapped it, or for a session or bearer with only an
// identity, the one HTTP_API_IDENTITY_MAP's order gives it to.
func (s *Handler) placementMeDirectory(ctx context.Context, session *SessionData) (string, error) {
	switch {
	case session.IsUserrec():
		return directoryRecords, nil
	case session.IsPlacementd():
		return "", nil
	case !s.userrecTokensEnabled() || session.PlacementIdentity == "":
		return "", nil
	}
	dir, ok, err := s.directoryForIdentity(ctx, session.PlacementIdentity)
	if err != nil {
		return "", err
	}
	if ok && dir == directoryRecords {
		return directoryRecords, nil
	}
	return "", nil
}

// handleUserrecPlacementMe is GET /api/v1/placement/me for a records
// identity.
func (s *Handler) handleUserrecPlacementMe(w http.ResponseWriter, r *http.Request, session *SessionData) {
	resp := placementMeResponse{
		Identity:         session.PlacementIdentity,
		DisplayName:      session.DisplayName,
		Authorizations:   []placementMeAuthorization{},
		Projects:         []placementMeProject{},
		AccountEnabled:   true,
		RecordsAvailable: true,
	}
	info, err := s.lookupUserrecAccount(r.Context(), session.PlacementIdentity)
	var refusal *userrecRefusal
	switch {
	case errors.As(err, &refusal):
		resp.Account = refusal.account
		resp.AccountEnabled = !refusal.disabled
		s.writeJSON(w, http.StatusOK, resp)
		return
	case userrecUnanswered(err):
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read your account record: %v", err))
		return
	case err != nil:
		s.writeJSON(w, http.StatusOK, resp)
		return
	}
	resp.Authorized = true
	resp.Account = info.Account
	resp.MappingExpiration = optionalTime(info.MappingExpiresAt)
	for _, l := range info.Levels() {
		resp.Authorizations = append(resp.Authorizations, placementMeAuthorization{Name: l})
	}
	for i, p := range info.Projects {
		resp.Projects = append(resp.Projects, placementMeProject{Name: p, Default: i == 0, Enabled: true})
	}
	s.writeJSON(w, http.StatusOK, resp)
}

// issueUserrecPlacementToken mints a placement token for a records identity
// and delivers it (deliverPlacementToken).
func (s *Handler) issueUserrecPlacementToken(w http.ResponseWriter, r *http.Request, identity, project string,
	wanted []string, userCode string) {
	info, err := s.lookupUserrecAccount(r.Context(), identity)
	switch {
	case userrecUnanswered(err):
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read your account record: %v", err))
		return
	case err != nil:
		s.writeError(w, http.StatusForbidden, "Your identity is not authorized to receive a token on this access point.")
		return
	}
	levels := info.Levels()
	authz := make([]string, 0, len(wanted))
	for _, want := range wanted {
		found := ""
		for _, l := range levels {
			if strings.EqualFold(l, strings.TrimSpace(want)) {
				found = l
			}
		}
		if found == "" {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("The permission %q is not available to you.", want))
			return
		}
		if !containsFold(authz, found) {
			authz = append(authz, found)
		}
	}
	chosen := ""
	for _, p := range info.Projects {
		if strings.EqualFold(p, project) {
			chosen = p
		}
	}
	switch {
	case project != "" && chosen == "":
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("%q is not one of your projects.", project))
		return
	case project == "" && len(info.Projects) > 0:
		s.writeError(w, http.StatusBadRequest, "Select a project.")
		return
	}
	// The project is checked again at the mint, and a token with none is
	// refused where every token must name one.
	if chosen, err = s.tokenProject(r.Context(), info.Account, chosen); err != nil {
		s.writeProjectRefusal(w, err)
		return
	}
	if s.trustDomain == "" || s.signingKeyPath == "" {
		s.writeError(w, http.StatusServiceUnavailable, "Token issuance is not configured on this server.")
		return
	}
	now := time.Now()
	exp := now.Add(s.placementTokenLifetime)
	if !info.MappingExpiresAt.IsZero() && info.MappingExpiresAt.Before(exp) {
		exp = info.MappingExpiresAt
	}
	// A provisional account's token never outlives its access.
	exp, err = s.provisionalCap(r.Context(), info.Account, exp)
	if err != nil {
		s.writeError(w, http.StatusForbidden, "Your provisional access has ended.")
		return
	}
	token, jti, err := mintPoolJWT(poolJWTRequest{
		keyDir:      filepath.Dir(s.signingKeyPath),
		keyID:       filepath.Base(s.signingKeyPath),
		subject:     info.Account,
		issuer:      s.trustDomain,
		issuedAt:    now.Unix(),
		expiration:  exp.Unix(),
		authzLimits: authz,
		extraClaims: placementProjectClaim(chosen),
	})
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "Failed to mint a placement token", "account", info.Account, "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not issue the token.")
		return
	}
	iat, expT := now.UTC().Truncate(time.Second), exp.UTC().Truncate(time.Second)
	resp := placementMeTokenResponse{
		APUserID:       info.Account,
		Project:        chosen,
		Authorizations: authz,
		UserConfig:     s.placementUserConfig(),
		IssuedAt:       &iat,
		ExpiresAt:      &expT,
	}
	s.deliverPlacementToken(w, r, identity, token, jti, exp.Unix(), userCode, &resp)
}
