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
}

// newSCIMHandler builds the SCIM handler, or returns nil when SCIM is off.
func (h *Handler) newSCIMHandler() http.Handler {
	cfg := h.scimConfig
	if !cfg.Enable {
		return nil
	}
	domain := cfg.UIDDomain
	if domain == "" {
		domain = h.uidDomain
	}
	asDaemon := htcondor.WithDaemonCredential
	var placement scim.Placement
	var groupsServed func(context.Context) bool
	if !strings.EqualFold(cfg.Groups, "false") {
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
		dir = scim.NewAPDirectory(scim.APDirectoryConfig{
			Records:      scimRecords{h: h},
			Mirror:       mirror,
			Domain:       domain,
			MaxStaleness: cfg.MaxStaleness,
			Placement:    placement,
			GroupsServed: groupsServed,
			AsDaemon:     asDaemon,
		})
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
		Peer:       func(r *http.Request) string { return clientIP(r, h.trustedProxies) },
		Log: func(r *http.Request, msg string, kv ...any) {
			if h.logger != nil {
				h.logger.Info(logging.DestinationHTTP, msg, append(kv, "path", r.URL.Path)...)
			}
		},
	})
}

// scimMembers is the AP set in multi-AP mode: every trusted, present
// member's schedd. Members are read from the schedd only.
func (h *Handler) scimMembers() []scim.Member {
	var out []scim.Member
	for _, m := range h.multi.registry.Members() {
		if !m.Present || m.Untrusted() || m.Schedd == nil {
			continue
		}
		out = append(out, scim.Member{Name: m.Name, Records: m.Schedd})
	}
	return out
}

// scimRecords is the schedd this server fronts, looked up per call: its
// address can change.
type scimRecords struct{ h *Handler }

var errNoSchedd = errors.New("no schedd is available")

func (s scimRecords) schedd() (*htcondor.Schedd, error) {
	if sc := s.h.getSchedd(); sc != nil {
		return sc, nil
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

func (s scimRecords) CreateUserRecord(ctx context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.CreateUserRecord(ctx, user, enabled, attrs)
}

func (s scimRecords) CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.CreateProjectRecord(ctx, name, enabled, attrs)
}

func (s scimRecords) UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.UpdateUserRecord(ctx, kind, name, enabled, attrs)
}

func (s scimRecords) DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.DisableUserRecord(ctx, kind, name, reason)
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

func (a scimAuthorizer) Authorize(r *http.Request) (*scim.Caller, *scim.Error) {
	h := a.h
	raw, err := extractBearerToken(r)
	if err != nil {
		return nil, &scim.Error{Status: http.StatusUnauthorized,
			Detail: "SCIM needs a bearer credential: an API key or OAuth2 access token holding scim:read or scim:write"}
	}
	var (
		holder, cred string
		scopes       []string
		verifiedAt   time.Time
		tokenGroups  []string
		keyID        string
	)
	if apikey.LooksLikeKey(raw) {
		ctx, err := h.authenticateAPIKey(r, raw)
		if err != nil {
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
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the API key was not accepted"}
		}
		holder, cred, keyID = row.Creator, "apikey:"+row.KeyID, row.KeyID
		if row.EntitlementsCheckedAt != nil {
			verifiedAt = *row.EntitlementsCheckedAt
		}
	} else {
		if h.oauth2Provider == nil {
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the bearer token was not accepted"}
		}
		ar, err := h.oauth2Provider.IntrospectAccessToken(r.Context(), raw)
		if err != nil {
			return nil, &scim.Error{Status: http.StatusUnauthorized, Detail: "the bearer token was not accepted"}
		}
		holder = h.extractUsernameFromToken(ar)
		if ar.GetClient() != nil {
			cred = "oauth2:" + ar.GetClient().GetID()
		}
		scopes = ar.GetGrantedScopes()
		// The access token was minted by consent or by a refresh, both
		// of which re-ran the grant policy that admits SCIM scopes only
		// for an administrator.
		verifiedAt = ar.GetRequestedAt()
		if sess, ok := sessionFrom(ar); ok {
			tokenGroups = sess.Groups
		}
	}
	read := slices.Contains(scopes, scopeSCIMRead) || slices.Contains(scopes, scopeSCIMWrite)
	write := slices.Contains(scopes, scopeSCIMWrite)
	if !read {
		return nil, &scim.Error{Status: http.StatusForbidden, Detail: "this credential holds neither scim:read nor scim:write"}
	}
	ok, confirmed, reason := h.scimHolderIsAdmin(r.Context(), holder, verifiedAt, tokenGroups)
	if !ok {
		if h.logger != nil {
			h.logger.Info(logging.DestinationSecurity, "SCIM refused: the credential's holder is not an administrator",
				"holder", holder, "credential", cred, "reason", reason)
		}
		return nil, &scim.Error{Status: http.StatusForbidden, Detail: "the credential's holder is not an administrator: " + reason}
	}
	// Only a live confirmation moves the window; admitting on the
	// window itself must not extend it.
	if confirmed && keyID != "" && h.apiKeyStore != nil {
		h.apiKeyStore.MarkEntitlementsChecked(r.Context(), keyID)
	}
	return &scim.Caller{Holder: holder, Credential: cred, Read: read, Write: write, Constraint: true}, nil
}

// scimHolderIsAdmin is the administrator check on use, the decision
// requireAdmin makes for a session, for a credential's holder:
//
//   - where groups come from the system, a live lookup: someone removed from
//     the administrator group loses SCIM on their next request;
//   - where they came from the login token, verifyEntitlement's rule: the
//     token's own groups must still name an administrator group, and the
//     last verification must be within the staleness window, or the
//     revocation oracles must vouch for the holder.
//
// verifiedAt is when the holder was last shown to be an administrator: an
// API key's mint or last confirmed use, an access token's issue.
//
// confirmed is set when a live source (the system's groups, an oracle)
// answered, rather than the staleness window.
func (h *Handler) scimHolderIsAdmin(ctx context.Context, holder string, verifiedAt time.Time, tokenGroups []string) (ok, confirmed bool, reason string) {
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
	if tokenGroups != nil && !h.webuiAdminGroups.allows(tokenGroups) {
		return false, false, "the token's groups name no administrator group"
	}
	if !verifiedAt.IsZero() && time.Since(verifiedAt) <= h.entitlementTTL() {
		return true, false, ""
	}
	switch verdict, why := h.askOracles(ctx, holder); verdict {
	case entitlementConfirmed:
		return true, true, ""
	case entitlementDenied:
		return false, false, why
	default:
		return false, false, "nothing could confirm it within the staleness window"
	}
}
