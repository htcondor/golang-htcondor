package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
	"github.com/htcondor/golang-htcondor/webapi/scim"
)

// SCIM at /scim/v2/ (design_notes/AP_SCIM.md): the webapi/scim component,
// over this server's schedd, htcondordb mirror, placementd and AP registry.

// scimBasePath is where SCIM is mounted.
const scimBasePath = "/scim/v2"

// SCIMConfig is htcondor-api's SCIM settings (HTTP_API_SCIM_*).
type SCIMConfig struct {
	// Enable serves /scim/v2/.
	Enable bool
	// UIDDomain is stripped from User to make userName; empty means the
	// server's UID_DOMAIN.
	UIDDomain string
	// MaxResults is the largest page.
	MaxResults int
	// Groups is "auto" (with a placementd at API version 2) or "false".
	Groups string
	// Mirror is "auto" (the HTTP_API_DBMIRROR_* mirror) or "false".
	Mirror string
	// MaxStaleness is the mirror tolerance.
	MaxStaleness time.Duration
	// APIKeyMaxLifetime is the longest an API key carrying a SCIM scope
	// may live; zero means DefaultSCIMAPIKeyMaxLifetime.
	APIKeyMaxLifetime time.Duration
	// ProtectedUsers are glob patterns of accounts SCIM must not change,
	// beyond root, condor, QUEUE_SUPER_USERS and this server's service
	// subjects.
	ProtectedUsers []string
}

// newSCIMHandler builds the SCIM handler, or returns nil when SCIM is off.
func (h *Handler) newSCIMHandler() http.Handler {
	cfg := h.scimConfig
	if !cfg.Enable {
		return nil
	}
	domain := h.scimDomain()
	if domain == "" {
		if h.logger != nil {
			h.logger.Error(logging.DestinationHTTP,
				"SCIM is enabled but neither HTTP_API_SCIM_UID_DOMAIN nor UID_DOMAIN is set; /scim/v2/ is not served")
		}
		return nil
	}
	asDaemon := htcondor.WithDaemonCredential
	var placement scim.Placement
	var groupsServed func(context.Context) bool
	// With the records as the account directory, SCIM writes go to the
	// records only; the placementd's directory is not written.
	if !strings.EqualFold(cfg.Groups, "false") && h.accountDirectory != AccountDirectoryRecords {
		placement = scimPlacement{h: h}
		groupsServed = func(ctx context.Context) bool {
			return h.placementd != nil && h.placementAPIVersion(ctx) >= htcondor.PlacementdAPIVersionDirectory
		}
	}
	var dir scim.Directory
	if h.multi != nil {
		dir = scim.NewMultiAPDirectory(scim.MultiAPConfig{
			Members:      h.scimMembers,
			Domain:       domain,
			Placement:    placement,
			GroupsServed: groupsServed,
			AsDaemon:     asDaemon,
		})
	} else {
		var mirror scim.Mirror
		if !strings.EqualFold(cfg.Mirror, "false") {
			if _, off := h.routingOff(); !off {
				mirror = scimMirror{h: h}
			}
		}
		var access scim.AccessGroups
		if h.access.enabled {
			access = scimAccess{h: h}
		}
		var assign scim.OsUserAssigner
		if h.genericOS.configured() {
			assign = func(ctx context.Context, user string, create func(context.Context, string) error, undo func(context.Context) error) (string, error) {
				os, err := h.assignGenericOSUser(ctx, user, "", create, undo)
				return os, scimPoolError(err)
			}
		}
		records := h.accountDirectory == AccountDirectoryRecords
		var accessGroups scim.AccessGroupDirectory
		if records && h.access.enabled {
			accessGroups = scimAccess{h: h}
		}
		var details scim.ProjectMemberDetails
		if records {
			details = scimProjectDetails{h: h}
		}
		apDir := scim.NewAPDirectory(scim.APDirectoryConfig{
			RecordGroups:  records && !strings.EqualFold(cfg.Groups, "false"),
			AccessGroups:  accessGroups,
			MemberDetails: details,
			AssignOsUser:  assign,
			Access:        access,
			CheckOsUser:   h.scimCheckOsUser,
			Records:       scimRecords{h: h},
			Mirror:        mirror,
			Domain:        domain,
			MaxStaleness:  cfg.MaxStaleness,
			Placement:     placement,
			GroupsServed:  groupsServed,
			AsDaemon:      asDaemon,
		})
		h.scimDir = apDir
		dir = apDir
	}
	if h.logger != nil && !h.webuiAdminGroups.configured() {
		h.logger.Warn(logging.DestinationHTTP,
			"SCIM is enabled but HTTP_API_WEBUI_ADMIN_GROUP is not set; no credential can pass the administrator check, so every request is refused")
	}
	return scim.NewHandler(scim.Config{
		Directory:  dir,
		Authorizer: scimAuthorizer{h: h},
		BasePath:   scimBasePath,
		MaxResults: cfg.MaxResults,
		Audit:      scimAudit{h: h},
		Protected:  h.scimProtected,
		Peer:       func(r *http.Request) string { return clientIP(r, h.trustedProxies) },
		Log: func(r *http.Request, msg string, kv ...any) {
			if h.logger != nil {
				h.logger.Info(logging.DestinationHTTP, msg, append(kv, "path", r.URL.Path)...)
			}
		},
	})
}

// scimMembers is the AP set in multi-AP mode: every member, with why one
// cannot be reached. Members are read from their schedds only.
func (h *Handler) scimMembers() []scim.Member {
	var out []scim.Member
	for _, m := range h.multi.registry.Members() {
		sm := scim.Member{Name: m.Name}
		switch {
		case !m.Present:
			sm.Unavailable = "absent from the collector"
		case m.Untrusted():
			sm.Unavailable = "untrusted"
		case m.Schedd == nil:
			sm.Unavailable = "no address"
		default:
			sm.Records = m.Schedd
		}
		out = append(out, sm)
	}
	return out
}

// scimRecords is the schedd this server fronts, looked up per call: its
// address can change.
type scimRecords struct{ h *Handler }

var errNoSchedd = errors.New("no schedd is available")

// schedd returns the schedd's record calls, with the administrator
// credential when there is one.
func (s scimRecords) schedd() (placementRecordClient, error) {
	if sc := s.h.getSchedd(); sc != nil {
		return s.h.adminRecordsFor(sc), nil
	}
	return nil, errNoSchedd
}

func (s scimRecords) QueryUserRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.QueryUserRecords(ctx, opts)
}

func (s scimRecords) QueryProjectRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.QueryProjectRecords(ctx, opts)
}

// CreateUserRecord creates user's record only when there is none: one
// created meanwhile -- by another replica, by hand -- is a uniqueness
// conflict, and left as it was.
func (s scimRecords) CreateUserRecord(ctx context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	records := s.h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	switch err := createRecordOnce(ctx, records, htcondor.UserRecordOwner, user, enabled, attrs, ""); {
	case errors.Is(err, errRecordExists):
		return nil, &scim.Error{Status: http.StatusConflict, ScimType: scim.ScimTypeUniqueness,
			Detail: fmt.Sprintf("a record for %s was created meanwhile", user)}
	case err != nil:
		return nil, err
	}
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

// CreateProjectRecord creates project name only when there is none, in any
// case: one there already is a uniqueness conflict, left as it was.
func (s scimRecords) CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	records := s.h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	switch err := createRecordOnce(ctx, records, htcondor.UserRecordProject, name, enabled, attrs, ""); {
	case errors.Is(err, errRecordExists):
		return nil, &scim.Error{Status: http.StatusConflict, ScimType: scim.ScimTypeUniqueness,
			Detail: fmt.Sprintf("project %s exists", name)}
	case errors.Is(err, errRecordNotKept):
		return &htcondor.UserRecordActionResult{NumAds: 0}, nil
	case err != nil:
		return nil, err
	}
	return &htcondor.UserRecordActionResult{NumAds: 1}, nil
}

func (s scimRecords) UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	res, err := sc.UpdateUserRecord(ctx, kind, name, enabled, attrs)
	s.wrote(ctx, kind, name, err)
	return res, err
}

func (s scimRecords) DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	res, err := sc.DisableUserRecord(ctx, kind, name, reason)
	s.wrote(ctx, kind, name, err)
	return res, err
}

func (s scimRecords) DeleteUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	res, err := sc.DeleteUserRecord(ctx, kind, name, reason)
	s.wrote(ctx, kind, name, err)
	return res, err
}

// wrote drops a pending retire of a user SCIM has just written: the
// directory's write supersedes it.
func (s scimRecords) wrote(ctx context.Context, kind htcondor.UserRecordKind, name string, err error) {
	if err == nil && kind == htcondor.UserRecordOwner {
		s.h.cancelRetirement(ctx, name, "written through SCIM")
	}
}

func (s scimRecords) EditUserRecordIf(ctx context.Context, kind htcondor.UserRecordKind, name, requirements string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.EditUserRecordIf(ctx, kind, name, requirements, attrs)
}

// scimMirror opens read sessions on the mirror job reads use, through the
// gate. SCIM judges freshness itself, from the syncstatus heartbeat read in
// the same session, so the gate takes no freshness decision; the read is
// this server's own, for an administrator, of records the schedd serves at
// READ.
type scimMirror struct{ h *Handler }

func (m scimMirror) Session(ctx context.Context) (scim.MirrorSession, func(error), error) {
	lease, d := m.h.openMirror(ctx, mirrorRead{
		Name: "scim.records", Table: "users", Fresh: freshUnchecked, Caller: serviceCaller(), Fallback: true,
	})
	if lease == nil {
		return nil, nil, fmt.Errorf("the htcondordb mirror is not available: %s %s", d.Reason, d.Note)
	}
	return lease.DB, func(outcome error) {
		if errors.Is(outcome, scim.ErrMirrorStale) {
			lease.decline(dbmirror.ReasonStale, outcome.Error())
			return
		}
		_ = lease.result(outcome)
	}, nil
}

// scimPlacement is the placementd this server found, looked up per call: it
// is discovered after the handler is built.
type scimPlacement struct{ h *Handler }

var errNoPlacementd = errors.New("no placementd is available")

func (p scimPlacement) Query(ctx context.Context, q htcondor.PlacementQuery) ([]htcondor.PlacementObject, error) {
	if p.h.placementd == nil {
		return nil, errNoPlacementd
	}
	return p.h.placementd.Query(ctx, q)
}

func (p scimPlacement) Edit(ctx context.Context, ops []htcondor.PlacementOp, opts htcondor.PlacementEditOptions) ([]htcondor.PlacementEditResult, error) {
	if p.h.placementd == nil {
		return nil, errNoPlacementd
	}
	return p.h.placementd.Edit(ctx, ops, opts)
}

// scimAudit records SCIM writes in this server's audit journal.
type scimAudit struct{ h *Handler }

func (a scimAudit) RecordApp(ctx context.Context, e audit.AppEvent) { a.h.recordApp(ctx, e) }

// scimAuthorizer authenticates a SCIM request and runs the administrator
// check on it.
//
// A bearer credential only: an API key, or an OAuth2 access token this
// server issued. Browser session cookies are not accepted; the admin pages
// call the Directory code directly. The credential must hold scim:read or
// scim:write, and its holder -- the key's creator, the token's subject --
// must be an administrator now, not only when the key was minted or the
// grant approved. A service key gets no exemption.
type scimAuthorizer struct{ h *Handler }

// scimCredKind is how a SCIM request authenticated.
type scimCredKind int

const (
	scimAPIKey scimCredKind = iota + 1
	scimOAuth2
)

func (a scimAuthorizer) Authorize(r *http.Request) (*scim.Caller, *scim.Error) {
	h := a.h
	raw, err := extractBearerToken(r)
	if err != nil {
		h.auditRefusal(r, "scim_no_credential", map[string]any{"Surface": "scim"})
		return nil, &scim.Error{Status: http.StatusUnauthorized,
			Detail: "SCIM needs a bearer credential: an API key or OAuth2 access token holding scim:read or scim:write"}
	}
	var (
		holder, cred string
		scopes       []string
		verifiedAt   time.Time
		tokenGroups  []string
		keyID        string
		kind         scimCredKind
	)
	if apikey.LooksLikeKey(raw) {
		kind = scimAPIKey
		ctx, err := h.authenticateAPIKey(r, raw)
		if err != nil {
			h.auditRefusal(r, "scim_bad_api_key", map[string]any{"Surface": "scim"})
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the API key was not accepted"}
		}
		set, _ := scopedCredential(ctx)
		for s := range set {
			scopes = append(scopes, s)
		}
		parsed, err := apikey.Parse(raw)
		if err != nil {
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the API key was not accepted"}
		}
		row, err := h.apiKeyStore.LookupActive(r.Context(), parsed.KeyID)
		if err != nil {
			h.auditRefusal(r, "scim_bad_api_key", map[string]any{"Surface": "scim"})
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the API key was not accepted"}
		}
		holder, cred, keyID = row.Creator, "apikey:"+row.KeyID, row.KeyID
		if row.EntitlementsCheckedAt != nil {
			verifiedAt = *row.EntitlementsCheckedAt
		}
		if err := validateSCIMKeyExpiry(scopes, row.CreatedAt, row.ExpiresAt, h.scimKeyMaxLifetime()); err != nil {
			return nil, a.refuse(r, holder, cred, "key_lifetime", err.Error())
		}
	} else {
		kind = scimOAuth2
		if h.oauth2Provider == nil {
			h.auditRefusal(r, "scim_bad_token", map[string]any{"Surface": "scim"})
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the bearer token was not accepted"}
		}
		ar, err := h.oauth2Provider.IntrospectAccessToken(r.Context(), raw)
		if err != nil {
			h.auditRefusal(r, "scim_bad_token", map[string]any{"Surface": "scim"})
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the bearer token was not accepted"}
		}
		holder = h.extractUsernameFromToken(ar)
		if ar.GetClient() != nil {
			cred = "oauth2:" + ar.GetClient().GetID()
		}
		scopes = ar.GetGrantedScopes()
		if sess, ok := sessionFrom(ar); ok {
			tokenGroups = sess.Groups
		}
	}
	read := holdsSCIMScope(scopes)
	write := slices.Contains(scopes, scopeSCIMWrite)
	if !read {
		return nil, a.refuse(r, holder, cred, "no_scim_scope", "this credential holds neither scim:read nor scim:write")
	}
	ok, confirmed, reason := h.scimHolderIsAdmin(r.Context(), kind, holder, verifiedAt, tokenGroups)
	if !ok {
		return nil, a.refuse(r, holder, cred, "not_admin", "the credential's holder is not an administrator: "+reason)
	}
	// Only a live confirmation moves the window; admitting on the
	// window itself must not extend it.
	if confirmed && keyID != "" && h.apiKeyStore != nil {
		h.apiKeyStore.MarkEntitlementsChecked(r.Context(), keyID)
	}
	return &scim.Caller{Holder: holder, Credential: cred, Read: read, Write: write, Constraint: true}, nil
}

// refuse logs and journals a SCIM request refused after its credential was
// identified, at most once an hour per holder and reason, and returns 403.
func (a scimAuthorizer) refuse(r *http.Request, holder, cred, code, detail string) *scim.Error {
	h := a.h
	if h.logger != nil {
		h.logger.Info(logging.DestinationSecurity, "SCIM request refused",
			"holder", holder, "credential", cred, "reason", detail)
	}
	if h.auditThrottle.allow("scim.refused\x00"+holder+"\x00"+cred+"\x00"+code, auditUseEvery, time.Now()) {
		e := h.appEvent(r, audit.AppRequestRefused, holder, audit.OutcomeDenied)
		e.Reason = "scim_" + code
		e.Error = detail
		e.Subject = cred
		e.Details = map[string]any{"Surface": "scim"}
		h.recordApp(r.Context(), e)
	}
	return &scim.Error{Status: http.StatusForbidden, Detail: detail}
}

// scimHolderIsAdmin is the administrator check on use, the decision
// requireAdmin makes for a session, for a credential's holder:
//
//   - where groups come from the system, a live lookup: someone removed from
//     the administrator group loses SCIM on their next request;
//   - otherwise, for an OAuth2 token, the groups its grant was approved
//     with must name the administrator group; a token with none is refused;
//   - otherwise, for an API key, the last live confirmation (its mint, or a
//     request whose live lookup confirmed it) must be within the
//     entitlement window; past it the key is refused until a live source
//     can confirm the creator again.
//
// The revocation oracles are not consulted: they say whether the holder is
// still a user, not whether they are an administrator.
//
// confirmed is set when the system's groups answered.
func (h *Handler) scimHolderIsAdmin(ctx context.Context, kind scimCredKind, holder string, verifiedAt time.Time, tokenGroups []string) (ok, confirmed bool, reason string) {
	if h.webuiAdminGroups == nil || !h.webuiAdminGroups.configured() {
		return false, false, "no administrator group is configured (HTTP_API_WEBUI_ADMIN_GROUP)"
	}
	if holder == "" {
		return false, false, "the credential names no holder"
	}
	if groups, answered := h.liveGroupsFor(ctx, holder); answered {
		if h.webuiAdminGroups.allows(groups) {
			return true, true, ""
		}
		return false, false, "not in the administrator group"
	}
	switch kind {
	case scimOAuth2:
		if tokenGroups == nil {
			return false, false, "no live group source, and the token carries no groups"
		}
		if !h.webuiAdminGroups.allows(tokenGroups) {
			return false, false, "the token's groups name no administrator group"
		}
		return true, false, ""
	case scimAPIKey:
		if !verifiedAt.IsZero() && time.Since(verifiedAt) <= h.entitlementTTL() {
			return true, false, ""
		}
		return false, false, "no live group source has confirmed the key's creator within the entitlement window"
	}
	return false, false, "unknown credential"
}

// scimProtected says why SCIM must not change account id, or "": root,
// condor, QUEUE_SUPER_USERS, this server's service subjects (the
// htcondordb token subject and every OAuth2 client's service subject), and
// HTTP_API_SCIM_PROTECTED_USERS.
func (h *Handler) scimProtected(ctx context.Context, id string) string {
	p := scim.ProtectedAccounts{Domain: h.scimDomain(), Names: []string{"root", "condor"}, Globs: h.scimConfig.ProtectedUsers}
	if h.htcondorConfig != nil {
		if v, ok := h.htcondorConfig.Get("QUEUE_SUPER_USERS"); ok {
			p.Names = append(p.Names, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })...)
		}
	}
	if h.dbMirrorTokenSubject != "" {
		p.Names = append(p.Names, h.dbMirrorTokenSubject)
	}
	if why := p.Why(id); why != "" {
		return why
	}
	if h.oauth2Provider != nil {
		var n int
		err := h.oauth2Provider.GetStorage().GetDB().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM oauth2_clients WHERE service_subject = ? OR service_subject = ?`,
			id, id+"@"+h.scimDomain()).Scan(&n)
		if err != nil {
			return "the service-subject list could not be read"
		}
		if n > 0 {
			return "an OAuth2 client's service subject"
		}
	}
	return ""
}

// scimDomain is the UID domain SCIM ids are qualified with.
func (h *Handler) scimDomain() string {
	if h.scimConfig.UIDDomain != "" {
		return h.scimConfig.UIDDomain
	}
	return h.uidDomain
}

// startSCIMHeartbeat reads the mirror's heartbeat every few seconds while
// the server runs, so the mirror's freshness is known between SCIM requests.
func (h *Handler) startSCIMHeartbeat(ctx context.Context) {
	if h.scimDir == nil {
		return
	}
	go h.scimDir.WatchHeartbeat(ctx, scimHeartbeatEvery)
}

// scimHeartbeatEvery is how often the mirror heartbeat is read.
const scimHeartbeatEvery = 5 * time.Second

// scimCheckOsUser refuses an explicit SCIM osUser this server will not put
// on a record: one osUserRefusal refuses, or an account of the generic
// pool, which is assigned only through "pool".
func (h *Handler) scimCheckOsUser(ctx context.Context, osUser string) error {
	if err := h.osUserRefusal(osUser); err != nil {
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue, Detail: "osUser " + err.Error()}
	}
	if !h.genericOS.configured() {
		return nil
	}
	in, err := h.genericPoolHolds(ctx, osUser)
	if err != nil {
		return fmt.Errorf("checking osUser against the generic account pool: %w", err)
	}
	if in {
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue,
			Detail: fmt.Sprintf("osUser %q is a generic account; ask for %q to be assigned one", osUser, scim.OsUserPool)}
	}
	return nil
}
