package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ory/fosite"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
)

// DefaultMaxGrantLifetime bounds how long a grant may go UNUSED before it
// must be consented again. It is measured from the grant's last use, so a
// grant refreshed inside the window keeps running indefinitely; see the idle
// cap in reauthorizeGrant and Handler.oauth2MaxGrantLifetime.
const DefaultMaxGrantLifetime = 30 * 24 * time.Hour

// UserStatus is an oracle's verdict on whether a user is still entitled to
// hold a grant issued to them earlier.
type UserStatus int

const (
	// UserStatusUnknown means the oracle has no opinion — it could not
	// reach its backing store, or the backing store has no record of this
	// user. It is NOT a denial: absence of a record is routinely
	// indistinguishable from "this user has simply never been seen here",
	// and denying on it would lock out every user of a fresh pool.
	UserStatusUnknown UserStatus = iota
	// UserStatusActive means the oracle affirmatively vouches for the user.
	UserStatusActive
	// UserStatusRevoked means the oracle affirmatively says this user may
	// no longer hold a grant. Only this verdict revokes.
	UserStatusRevoked
)

func (s UserStatus) String() string {
	switch s {
	case UserStatusActive:
		return "active"
	case UserStatusRevoked:
		return "revoked"
	default:
		return "unknown"
	}
}

// ReauthDecision is what a RevocationOracle reports about one user.
type ReauthDecision struct {
	// Status is the verdict on the user as a whole.
	Status UserStatus
	// Reason is a short operator-facing explanation, surfaced in logs and
	// (for revocations) in the OAuth2 error description. HTCondor's
	// per-user records carry a DisableReason string that lands here.
	Reason string
	// DeniedScopes are scopes the oracle says this user may no longer
	// hold, even when Status is Active. They are removed from the
	// refreshed grant rather than failing it, so a user who loses write
	// access keeps working read-only instead of being logged out.
	DeniedScopes []string
}

// RevocationOracle answers "is this user still entitled to what they were
// granted?" at refresh time.
//
// Implementations must fail OPEN: a backend that is unreachable, slow, or
// simply has no record of the user returns UserStatusUnknown, never
// UserStatusRevoked. A refresh endpoint that hard-denies whenever a
// dependency hiccups is an outage amplifier, and the absolute grant lifetime
// cap is what bounds exposure when every oracle is silent.
type RevocationOracle interface {
	// Name identifies the oracle in log lines.
	Name() string
	// Check reports on username, which is the grant's subject. scopes is
	// the set currently granted, so an oracle can skip work for scopes
	// nobody holds.
	Check(ctx context.Context, username string, scopes []string) (ReauthDecision, error)
}

// grantRevokedError builds the RFC 6749 error returned when a refresh grant
// is rejected outright. invalid_grant is the correct code: it tells a
// conformant client the refresh token is dead and it must start a fresh
// authorization, which is exactly what we want a removed user's client to do.
func grantRevokedError(reason string) error {
	err := fosite.ErrInvalidGrant.WithHint("The grant is no longer valid; re-authorization is required.")
	if reason != "" {
		return err.WithDescription(reason)
	}
	return err
}

// reauthorizeRefreshGrant re-runs the authorization decision for a refresh
// grant before new tokens are minted.
//
// fosite's refresh handler replays a grant verbatim: it clones the stored
// session and re-grants every scope the original grant carried, checking only
// that the *client* is still allowed those scopes. Nothing re-examines the
// user. Left alone that makes a grant immortal — every refresh also resets
// the refresh token's expiry, so a client refreshing on any cadence shorter
// than the refresh lifespan holds its access forever, including across the
// user being removed from the group that authorized it.
//
// This runs after NewAccessRequest (so the session and granted scopes are
// hydrated from storage) and before NewAccessResponse (so narrowing here
// actually shapes the tokens that get minted). It can do three things:
//
//   - revoke the whole grant, when the absolute lifetime cap has passed or an
//     oracle affirmatively says the user is gone;
//   - narrow the granted scopes, when the user's groups no longer justify
//     everything they hold;
//   - do nothing, which is the common case.
//
// A non-nil error means the caller must abandon the request; the grant has
// already been revoked in storage by then.
func (h *Handler) reauthorizeRefreshGrant(ctx context.Context, ar fosite.AccessRequester) error {
	granted, err := h.reauthorizeGrant(ctx, ar)
	if err != nil {
		return err
	}

	// --- apply -----------------------------------------------------------
	// fosite exposes no way to un-grant a scope through the AccessRequester
	// interface, so reach the concrete request to replace the set. If the
	// type ever changes upstream, the assertion fails closed-ish: the grant
	// is not narrowed, which we log rather than silently accept.
	if len(granted) != len(ar.GetGrantedScopes()) {
		username := ar.GetSession().GetSubject()
		req, ok := ar.(*fosite.AccessRequest)
		if !ok {
			h.logger.Error(logging.DestinationHTTP,
				"Cannot narrow refreshed grant: unexpected AccessRequester type",
				"username", username, "request_id", ar.GetID(),
				"type", fmt.Sprintf("%T", ar))
			reason := "unable to apply current authorization policy to this grant"
			h.revokeGrant(ctx, ar.GetID(), username, reason)
			return grantRevokedError(reason)
		}
		req.GrantedScope = fosite.Arguments(granted)
	}

	return nil
}

// reauthorizeCodeGrant is reauthorizeRefreshGrant for the authorization
// code exchange.
//
// fosite grants the code's scopes only when it mints the tokens, from the
// copy stored with the code, so they are read from there to be checked,
// and narrowed scopes are written back to it as well as to the request; a
// code that cannot be narrowed is refused.
func (h *Handler) reauthorizeCodeGrant(ctx context.Context, ar fosite.AccessRequester) error {
	username := ar.GetSession().GetSubject()
	storage := h.oauth2Provider.GetStorage()
	signature := h.oauth2Provider.GetStrategy().AuthorizeCodeSignature(ctx, ar.GetRequestForm().Get("code"))
	stored, err := storage.GetAuthorizeCodeSession(ctx, signature, newEmptySession())
	if err != nil {
		// NewAccessRequest has just read the same code.
		return fosite.ErrInvalidGrant.WithWrap(err).WithDebug(err.Error())
	}
	req, ok := ar.(*fosite.AccessRequest)
	if !ok {
		h.logger.Error(logging.DestinationHTTP,
			"Cannot reauthorize the code exchange: unexpected AccessRequester type",
			"username", username, "request_id", ar.GetID(), "type", fmt.Sprintf("%T", ar))
		return grantRevokedError("unable to apply current authorization policy to this grant")
	}
	req.GrantedScope = slices.Clone(stored.GetGrantedScopes())

	granted, err := h.reauthorizeGrant(ctx, ar)
	if err != nil {
		return err
	}
	if len(granted) == len(req.GrantedScope) {
		return nil
	}
	req.GrantedScope = fosite.Arguments(granted)
	if err := storage.SetAuthorizeCodeGrantedScopes(ctx, signature, granted); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Cannot narrow the authorization code's grant",
			"username", username, "request_id", ar.GetID(), "error", err)
		reason := "unable to apply current authorization policy to this grant"
		h.revokeGrant(ctx, ar.GetID(), username, reason)
		return grantRevokedError(reason)
	}
	return nil
}

// reauthorizeDeviceGrant is reauthorizeRefreshGrant for the device-code
// exchange, which mints outside fosite's pipeline. It answers the request
// itself when the grant may not have its tokens, and reports whether the
// exchange may go on.
//
// Narrowed scopes are applied to the stored request, which is a
// *fosite.Request; one of any other type cannot be narrowed, and the
// exchange is refused rather than issued what it held.
func (h *Handler) reauthorizeDeviceGrant(ctx context.Context, w http.ResponseWriter, request fosite.Requester) bool {
	clientID := ""
	if c := request.GetClient(); c != nil {
		clientID = c.GetID()
	}
	refuse := func(err error) bool {
		description := "The grant is no longer valid; re-authorization is required."
		var rfc *fosite.RFC6749Error
		if errors.As(err, &rfc) && rfc.DescriptionField != "" {
			description = rfc.DescriptionField
		}
		h.logger.Info(logging.DestinationHTTP, "Grant denied on reauthorization",
			"grant_type", deviceCodeGrant, "client_id", clientID, "error", err)
		h.writeOAuthError(w, http.StatusBadRequest, "invalid_grant", description)
		return false
	}
	if request.GetSession() == nil {
		return refuse(errors.New("the device code carries no session"))
	}
	granted, err := h.reauthorizeGrant(ctx, request)
	if err != nil {
		return refuse(err)
	}
	if len(granted) != len(request.GetGrantedScopes()) {
		req, ok := request.(*fosite.Request)
		if !ok {
			reason := "unable to apply current authorization policy to this grant"
			h.revokeGrant(ctx, request.GetID(), request.GetSession().GetSubject(), reason)
			return refuse(fmt.Errorf("%s: unexpected Requester type %T", reason, request))
		}
		req.GrantedScope = fosite.Arguments(granted)
	}
	return true
}

// reauthorizeGrant runs the checks reauthorizeRefreshGrant describes against
// a stored grant and returns the scopes it may still carry, without applying
// them. Token exchange mints from an existing grant just as refresh does, so
// it runs the same checks against the grant behind its subject token.
//
// A non-nil error means the grant has been revoked in storage.
func (h *Handler) reauthorizeGrant(ctx context.Context, ar fosite.Requester) ([]string, error) {
	username := ar.GetSession().GetSubject()
	granted := []string(ar.GetGrantedScopes())

	sess, ok := sessionFrom(ar)
	if !ok {
		// The row was written by a build that predates the Session type.
		// We cannot re-derive its groups or its true auth time, so it gets
		// the cap measured from now — a bounded, one-time grace rather
		// than either an immediate logout or a permanent exemption.
		h.logger.Warn(logging.DestinationHTTP,
			"Refresh grant has a legacy session; reauthorization limited to the lifetime cap",
			"username", username, "request_id", ar.GetID())
		return granted, nil
	}
	ctx = withGrantProjectContext(ctx, sess.ProjectLimit)

	// --- idle cap --------------------------------------------------------
	//
	// Measured from the grant's last use, not from consent. A grant that
	// keeps being exercised lives for as long as it keeps being
	// exercised; what the cap ends is a grant nobody has used for the
	// configured window.
	//
	// That is a deliberate trade and it is worth naming. An absolute cap
	// forces a human back through consent on a fixed schedule, which is
	// the strongest bound available but also breaks every unattended
	// integration on a timer -- a background job that refreshes weekly
	// has nobody to re-consent, and it fails at the cap rather than at
	// anything that went wrong. An idle cap keeps that integration
	// working and still reaps an abandoned grant, leaving the oracles and
	// the admin revoke endpoint as what acts on a grant in active use by
	// someone who should no longer hold it. Those run on EVERY refresh,
	// where the absolute cap ran once; this moves the bound from "when
	// was consent" to "is the user still entitled", which is the question
	// that was always the one worth asking.
	if sess.AuthTime.IsZero() {
		// Same migration case as above, reached when an older row did
		// carry a Session but no auth time. Stamp it so the cap has a
		// clock to run from at all instead of none.
		sess.AuthTime = time.Now().UTC()
		h.logger.Info(logging.DestinationHTTP,
			"Stamping auth time on a grant that predates the lifetime cap",
			"username", username, "request_id", ar.GetID())
	}
	// A grant consented before LastUsed existed, and one consented a
	// moment ago, both have consent as their only recorded use.
	lastUse := sess.LastUsed
	if lastUse.IsZero() {
		lastUse = sess.AuthTime
	}
	if idle := time.Since(lastUse); idle > h.maxGrantLifetime() {
		reason := fmt.Sprintf("grant unused for longer than the maximum of %s (last used %s ago)",
			h.maxGrantLifetime(), idle.Round(time.Minute))
		h.logger.Info(logging.DestinationHTTP, "Revoking refresh grant past its idle cap",
			"username", username, "request_id", ar.GetID(),
			"auth_time", sess.AuthTime, "last_used", lastUse, "idle", idle.Round(time.Minute))
		h.revokeGrant(ctx, ar.GetID(), username, reason)
		return nil, grantRevokedError(reason)
	}
	// Record this use, so the next cap is measured from here. The session
	// mutated here is the one fosite persists with the tokens it is about
	// to mint, which is what makes the stamp durable -- the same mechanism
	// the AuthTime stamp above has always relied on.
	//
	// Token exchange is the exception: it mints from the subject token's
	// grant but stores a session of its own, so a stamp on the parent
	// grant's session may not outlive the call. An exchanged-from grant
	// whose own tokens are never refreshed therefore still idles out.
	sess.LastUsed = time.Now().UTC()

	// A placement grant (one holding the placement scope) is held to the placementd's current answer
	// for its identity, and to nothing else: it carries no scope the group
	// policy or the other oracles speak to. Other grants a placementd-mapped
	// session approved name an identity too, and are re-checked below.
	if isPlacementGrant(granted) {
		reason, err := h.reauthorizeGrantIdentity(ctx, sess.PlacementIdentity)
		if err != nil {
			return nil, fosite.ErrTemporarilyUnavailable.WithHint(err.Error())
		}
		if reason != "" {
			h.revokeGrant(ctx, ar.GetID(), username, reason)
			return nil, grantRevokedError(reason)
		}
		return granted, nil
	}

	// A subject a placementd-mapped session authorized is re-read from
	// the placementd for the identity that approved this grant, never for
	// whichever identity of the account signed in last: unmapped or
	// re-pointed ends the grant. A grant a local sign-in approved names no
	// identity and is held to the account's record instead. One that names
	// an identity that never signed in as the account has nothing to be
	// re-read for and ends too.
	identity := sess.PlacementIdentity
	bound, err := h.placementSubjectBound(ctx, username, identity)
	if errors.Is(err, errPlacementGrantIdentity) {
		reason := err.Error()
		h.revokeGrant(ctx, ar.GetID(), username, reason)
		return nil, grantRevokedError(reason)
	}
	if err != nil {
		return nil, fosite.ErrServerError.WithWrap(err)
	}
	if bound != nil && identity == "" && len(bound.Levels) == 0 {
		reason := "the account is disabled or holds no permission on this access point's jobs"
		h.revokeGrant(ctx, ar.GetID(), username, reason)
		return nil, grantRevokedError(reason)
	}
	if bound != nil && identity != "" {
		ctx = withGrantIdentityContext(ctx, identity)
		reauthorize := h.reauthorizePlacementIdentity
		if bound.Directory == directoryRecords {
			reauthorize = h.reauthorizeUserrecIdentity
		}
		reason, err := reauthorize(ctx, identity, username)
		if err != nil {
			return nil, fosite.ErrTemporarilyUnavailable.WithHint(err.Error())
		}
		if reason != "" {
			h.revokeGrant(ctx, ar.GetID(), username, reason)
			return nil, grantRevokedError(reason)
		}
	}

	granted, reason, err := h.reevaluateSubjectWith(ctx, username, sess.Groups, granted, ar.GetID(), bound != nil && identity != "")
	if err != nil {
		return nil, fosite.ErrTemporarilyUnavailable.WithHint(err.Error())
	}
	if reason != "" {
		h.revokeGrant(ctx, ar.GetID(), username, reason)
		return nil, grantRevokedError(reason)
	}
	return granted, nil
}

// reauthorizeGrantIdentity re-checks a placement grant's identity with the
// directory that maps it: the owner records when HTTP_API_IDENTITY_MAP's
// order gives it to them, the placementd otherwise.
func (h *Handler) reauthorizeGrantIdentity(ctx context.Context, identity string) (string, error) {
	if identity != "" && h.userrecMapping() {
		dir, ok, err := h.directoryForIdentity(ctx, identity)
		if err != nil {
			return "", fmt.Errorf("finding the account directory for %s: %w", identity, err)
		}
		if ok && dir == directoryRecords {
			return h.reauthorizeUserrecIdentity(ctx, identity, "")
		}
		if !ok && !slices.Contains(h.identityOrder(), stepPlacementd) {
			return "the sign-in identity is no longer mapped to an account on this access point", nil
		}
	}
	return h.reauthorizePlacementIdentity(ctx, identity, "")
}

// reauthorizePlacementIdentity re-reads identity from the placementd and
// returns why a grant resting on it must end, or "" when it may continue. With
// wantAccount set, the identity must still map to that account, and the
// stored bound for it is refreshed. The account's schedd user record being
// disabled also ends the grant (the user-record oracle, applied to the
// placementd account rather than a local name). An error means the
// placementd could not be asked; the grant is neither continued nor revoked.
func (h *Handler) reauthorizePlacementIdentity(ctx context.Context, identity, wantAccount string) (string, error) {
	if identity == "" {
		return "this grant names no sign-in identity", nil
	}
	if h.placementd == nil || !h.placementdReady(ctx) {
		return "", errors.New("the placement service is not available")
	}
	pctx := htcondor.WithDaemonCredential(ctx, "placement grant refresh: the grant's own identity")
	m, err := h.placementMappingFor(pctx, identity)
	if err != nil {
		return "", fmt.Errorf("asking the placement service about %s: %w", identity, err)
	}
	switch {
	case m == nil:
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return "the sign-in identity is no longer authorized by the placement service", nil
	case m.expired(time.Now()):
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return "the sign-in identity's access has expired", nil
	case wantAccount != "" && m.Account != wantAccount:
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return "the sign-in identity now maps to a different account", nil
	}
	if wantAccount != "" {
		h.updatePlacementSubject(ctx, wantAccount, identity, &PlacementAccountInfo{
			Account: m.Account, Authorizations: m.Authorizations, MappingExpiresAt: m.ExpiresAt,
		})
	}
	if m.Account != "" {
		oracle := &UserRecordOracle{Lookup: h.placementUserRecordLookup, Logger: h.logger}
		if decision, err := oracle.CheckAccount(ctx, m.Account); err == nil && decision.Status == UserStatusRevoked {
			return decision.Reason, nil
		}
	}
	return "", nil
}

// reevaluateSubject applies the current group policy and the revocation
// oracles to username, holding groups, and returns what is left of granted.
// A non-empty refusal means the subject may hold nothing at all. An error
// means the subject could not be judged: the request is refused, and
// nothing the subject holds is ended for it.
//
// It revokes nothing: a refresh or exchange from a stored grant revokes that
// grant on refusal, while an exchange of an external issuer's token has no
// grant here to revoke. requestID is for the log only and may be empty.
func (h *Handler) reevaluateSubject(ctx context.Context, username string, groups, granted []string, requestID string) (scopes []string, refusal string, err error) {
	return h.reevaluateSubjectWith(ctx, username, groups, granted, requestID, false)
}

// reevaluateSubjectWith is reevaluateSubject; placementdAccount marks a
// subject that is an account the placementd assigned, which has no local
// account for the system-groups oracle to find -- its absence there is not a
// deletion -- and is checked against the placementd instead.
func (h *Handler) reevaluateSubjectWith(ctx context.Context, username string, groups, granted []string, requestID string, placementdAccount bool) (scopes []string, refusal string, err error) {
	// An account whose provisional access ended holds nothing until it is
	// renewed or promoted, whatever the groups stored with the grant say.
	_, ended, err := h.provisionalRead(ctx, username)
	if err != nil {
		return nil, "", fmt.Errorf("reading the provisional access of %s: %w", username, err)
	}
	if ended {
		h.logger.Info(logging.DestinationHTTP, "Refusing grant: the account's provisional access has ended",
			"username", username, "request_id", requestID)
		return nil, "the account's provisional access has ended", nil
	}
	// --- group policy re-evaluation -------------------------------------
	// IMPORTANT: for a stored grant, groups is the session's membership
	// list as of consent, not a live reading. Re-running the policy against it therefore catches
	// POLICY drift — an operator changing HTTP_API_MCP_WRITE_GROUPS, or
	// adding an access gate where there was none — but NOT MEMBERSHIP drift.
	// A user removed from condor-writers upstream still carries
	// "condor-writers" here and still passes.
	//
	// Reading live membership means holding something this server can
	// re-read a user with: the account database, or a live credential to
	// the identity provider. Two oracles below do exactly that, and
	// between them they cover the gap wherever a deployment has either:
	//
	//   - systemGroupOracle (identity_group_oracle.go) re-reads the
	//     account database. Registered when HTTP_API_GROUP_SOURCE names
	//     a local source, which is also what makes those groups
	//     authoritative at login.
	//   - upstreamUserInfoOracle (upstream_oracle.go) asks the provider
	//     itself, with the refresh token it issued at login. Registered
	//     when HTTP_API_UPSTREAM_REFRESH keeps one and the provider
	//     released offline_access.
	//
	// Where neither applies -- token-sourced groups, and a provider that
	// releases no refresh token -- the gap is real and deliberate. It is
	// covered then by the admin revoke endpoint and ultimately by the
	// lifetime cap in reauthorizeGrant, which is the only mechanism that
	// bounds exposure with no cooperation from anything else.
	//
	// A nil list means the user authenticated by a path that asserts no
	// groups (the trusted user header, say), so there is no policy to
	// re-run at all.
	if groups != nil {
		if err := h.validateGroupAccess(username, groups); err != nil {
			h.logger.Info(logging.DestinationHTTP, "Refusing grant on lost group access",
				"username", username, "request_id", requestID, "groups", groups)
			return nil, fmt.Sprintf("user no longer has required group membership: %v", err), nil
		}
		allowed := h.getScopesForGroups(username, groups, granted)
		if narrowed := intersectScopes(granted, allowed); len(narrowed) != len(granted) {
			h.logger.Info(logging.DestinationHTTP, "Narrowing grant to current group policy",
				"username", username, "request_id", requestID,
				"was", granted, "now", narrowed,
				"dropped", subtractScopes(granted, narrowed))
			granted = narrowed
		}
	}

	// --- external oracles -----------------------------------------------
	for _, oracle := range h.revocationOracles {
		if placementdAccount && oracle.Name() == systemGroupOracleName {
			continue
		}
		decision, err := oracle.Check(ctx, username, granted)
		if err != nil {
			// Fail open, loudly. An oracle that cannot answer must not
			// take the token endpoint down with it.
			h.logger.Warn(logging.DestinationHTTP, "Revocation oracle failed; treating as no opinion",
				"oracle", oracle.Name(), "username", username, "error", err)
			continue
		}
		switch decision.Status {
		case UserStatusRevoked:
			reason := decision.Reason
			if reason == "" {
				reason = fmt.Sprintf("access revoked by %s", oracle.Name())
			}
			h.logger.Info(logging.DestinationHTTP, "Refusing grant on oracle verdict",
				"oracle", oracle.Name(), "username", username,
				"request_id", requestID, "reason", reason)
			return nil, reason, nil
		case UserStatusActive, UserStatusUnknown:
			// Fall through to the per-scope denials below; an oracle may
			// vouch for the user while still stripping individual scopes.
		}
		if len(decision.DeniedScopes) > 0 {
			if narrowed := subtractScopes(granted, decision.DeniedScopes); len(narrowed) != len(granted) {
				h.logger.Info(logging.DestinationHTTP, "Narrowing grant on oracle verdict",
					"oracle", oracle.Name(), "username", username,
					"request_id", requestID,
					"denied", decision.DeniedScopes, "now", narrowed,
					"reason", decision.Reason)
				granted = narrowed
			}
		}
	}

	return granted, "", nil
}

// revokeGrant kills every token in a refresh chain. fosite preserves the
// request ID across refreshes (flow_refresh.go calls SetID with the original
// request's ID), so one request ID addresses the whole chain — the token just
// presented, its predecessors, and the access tokens minted alongside them.
//
// Errors are logged rather than returned: the caller is already rejecting the
// request, and a storage failure here must not turn a denial into a 500 that
// a client would retry.
func (h *Handler) revokeGrant(ctx context.Context, requestID, username, reason string) {
	storage := h.oauth2Provider.GetStorage()
	if err := storage.RevokeRefreshToken(ctx, requestID); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to revoke refresh token chain",
			"request_id", requestID, "username", username, "error", err)
	}
	if err := storage.RevokeAccessToken(ctx, requestID); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to revoke access tokens for grant",
			"request_id", requestID, "username", username, "error", err)
	}
	h.logger.Info(logging.DestinationHTTP, "Revoked OAuth2 grant",
		"request_id", requestID, "username", username, "reason", reason)
	h.auditPolicyRevocation(ctx, "oauth2", requestID, username, reason)
}

// auditPolicyRevocation records this server revoking a grant by its own
// policy, when the grant is next used.
func (h *Handler) auditPolicyRevocation(ctx context.Context, provider, requestID, username, reason string) {
	e := audit.NewAppEvent(audit.AppGrantRevoked, "")
	e.Outcome = audit.OutcomeSuccess
	e.Reason = "policy"
	e.Error = reason
	e.Target = username
	e.Details = map[string]any{"Provider": provider, "GrantId": requestID}
	h.recordApp(ctx, e)
}

// maxGrantLifetime returns the configured absolute cap, defaulting when the
// Handler predates the knob.
func (h *Handler) maxGrantLifetime() time.Duration {
	if h.oauth2MaxGrantLifetime > 0 {
		return h.oauth2MaxGrantLifetime
	}
	return DefaultMaxGrantLifetime
}

// intersectScopes returns the members of have that also appear in allow,
// preserving have's order.
func intersectScopes(have, allow []string) []string {
	allowed := make(map[string]bool, len(allow))
	for _, s := range allow {
		allowed[s] = true
	}
	out := make([]string, 0, len(have))
	for _, s := range have {
		if allowed[s] {
			out = append(out, s)
		}
	}
	return out
}

// subtractScopes returns the members of have that do not appear in drop,
// preserving have's order.
func subtractScopes(have, drop []string) []string {
	dropped := make(map[string]bool, len(drop))
	for _, s := range drop {
		dropped[s] = true
	}
	out := make([]string, 0, len(have))
	for _, s := range have {
		if !dropped[s] {
			out = append(out, s)
		}
	}
	return out
}

// reauthorizeIDPRefreshGrant re-checks a refresh grant issued by the built-in
// IDP.
//
// The IDP is its own source of truth for who exists, which makes this a much
// stronger check than the MCP provider's: there is no upstream to be out of
// sync with. handleIDPAuthorize already gates the authorization-code path on
// UserExists, so this closes the matching hole on the refresh path, where
// fosite replays the stored session with no reference to the user table.
//
// It enforces the same absolute lifetime cap as the MCP path, then requires
// that the subject still exists and is not back in the "pending" state that
// AuthenticateUser refuses to log in.
func (h *Handler) reauthorizeIDPRefreshGrant(ctx context.Context, ar fosite.AccessRequester) error {
	username := ar.GetSession().GetSubject()
	if username == "" {
		// Nothing to check against; the grant carries no subject. Let
		// fosite's own validation decide the request's fate.
		return nil
	}

	if sess, ok := sessionFrom(ar); ok {
		if sess.AuthTime.IsZero() {
			sess.AuthTime = time.Now().UTC()
		} else if age := time.Since(sess.AuthTime); age > h.maxGrantLifetime() {
			reason := fmt.Sprintf("grant exceeded the maximum lifetime of %s (authorized %s ago)",
				h.maxGrantLifetime(), age.Round(time.Minute))
			h.logger.Info(logging.DestinationHTTP, "Revoking IDP refresh grant past its lifetime cap",
				"username", username, "request_id", ar.GetID(), "age", age.Round(time.Minute))
			h.revokeIDPGrant(ctx, ar.GetID(), username, reason)
			return grantRevokedError(reason)
		}
	}

	storage := h.idpProvider.GetStorage()
	exists, err := storage.UserExists(ctx, username)
	if err != nil {
		// Fail open on a storage error, consistent with the oracle
		// contract: a DB hiccup must not log every user out.
		h.logger.Warn(logging.DestinationHTTP,
			"Could not verify IDP user on refresh; allowing the grant",
			"username", username, "error", err)
		return nil
	}
	if !exists {
		reason := "the user account no longer exists"
		h.logger.Info(logging.DestinationHTTP, "Revoking IDP refresh grant for a deleted user",
			"username", username, "request_id", ar.GetID())
		h.revokeIDPGrant(ctx, ar.GetID(), username, reason)
		return grantRevokedError(reason)
	}

	state, err := storage.GetUserState(ctx, username)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP,
			"Could not read IDP user state on refresh; allowing the grant",
			"username", username, "error", err)
		return nil
	}
	if state == "pending" {
		// Mirrors AuthenticateUser, which refuses to log in a pending
		// account. An admin resetting a user to pending is deactivating
		// them, and that has to reach existing grants too.
		reason := "the user account is pending activation"
		h.logger.Info(logging.DestinationHTTP, "Revoking IDP refresh grant for a deactivated user",
			"username", username, "request_id", ar.GetID(), "state", state)
		h.revokeIDPGrant(ctx, ar.GetID(), username, reason)
		return grantRevokedError(reason)
	}

	return nil
}

// revokeIDPGrant is revokeGrant for the built-in IDP's separate token tables.
func (h *Handler) revokeIDPGrant(ctx context.Context, requestID, username, reason string) {
	storage := h.idpProvider.GetStorage()
	if err := storage.RevokeRefreshToken(ctx, requestID); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to revoke IDP refresh token chain",
			"request_id", requestID, "username", username, "error", err)
	}
	if err := storage.RevokeAccessToken(ctx, requestID); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to revoke IDP access tokens for grant",
			"request_id", requestID, "username", username, "error", err)
	}
	h.logger.Info(logging.DestinationHTTP, "Revoked IDP grant",
		"request_id", requestID, "username", username, "reason", reason)
	h.auditPolicyRevocation(ctx, "idp", requestID, username, reason)
}
