package httpserver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// The schedd administrator credential: what this server presents to its own
// schedd when it reads or writes user and project records, and when it reads
// the access point's configuration.
//
// It is not the daemon credential. The daemon credential is whatever
// SEC_TOKEN_DIRECTORY holds -- on a containerised access point, usually a
// pool token the central manager issued for another daemon -- and the schedd
// has no reason to grant that identity READ, let alone the ADMINISTRATOR
// that ENABLE_USERREC, EDIT_USERREC and DISABLE_USERREC are registered at.
// This server holds the access point's signing key, so it mints a
// short-lived token for an identity the schedd already administers:
// condor@<UID_DOMAIN> unless HTTP_API_SCHEDD_ADMIN_IDENTITY names another.
// The token carries READ and ADMINISTRATOR and nothing else.
//
// Who may do what to a record is decided in this server before the call;
// the schedd only has to accept the server's write.

// scheddAdminSubject is the identity's user part when the operator has not
// chosen one.
const scheddAdminSubject = "condor"

// scheddAdminTokenLifetime is short: the token authenticates this server's
// connections and is never handed to anyone.
const scheddAdminTokenLifetime = 10 * time.Minute

// scheddAdminTokenRefresh reuses a minted token for half its lifetime, so
// cedar can resume the session it negotiated with it.
const scheddAdminTokenRefresh = scheddAdminTokenLifetime / 2

// scheddAdminTokenScopes are the authorization levels the token is limited
// to: READ for the record queries, ADMINISTRATOR for the record commands.
var scheddAdminTokenScopes = []string{"READ", "ADMINISTRATOR"}

// scheddAdminCredential mints the administrator token.
type scheddAdminCredential struct {
	identity string
	token    func(context.Context) (string, error)
}

// scheddAdminIdentity resolves the identity the credential asserts:
// configured, with UID_DOMAIN appended when it has no domain, or
// condor@<UID_DOMAIN>. Empty when there is no UID_DOMAIN to complete it.
func scheddAdminIdentity(configured, uidDomain string) string {
	id := strings.TrimSpace(configured)
	if id == "" {
		id = scheddAdminSubject
	}
	if strings.Contains(id, "@") {
		return id
	}
	if uidDomain == "" {
		return ""
	}
	return id + "@" + uidDomain
}

// initScheddAdminCredential sets up the administrator credential, or leaves
// it nil -- and the record calls on the credential their callers chose --
// when this server cannot mint one.
func (h *Handler) initScheddAdminCredential(configured string) {
	if h.multi != nil {
		return
	}
	if h.signingKeyPath == "" || h.trustDomain == "" {
		if h.accountDirectory == AccountDirectoryRecords && h.logger != nil {
			h.logger.Warn(logging.DestinationHTTP,
				"No signing key or TRUST_DOMAIN to mint the schedd administrator credential; user and project records are read and written with the daemon's own credential, which the schedd must grant READ and ADMINISTRATOR",
				"signing_key_configured", h.signingKeyPath != "", "trust_domain_configured", h.trustDomain != "")
		}
		return
	}
	identity := scheddAdminIdentity(configured, h.uidDomain)
	if identity == "" {
		if h.logger != nil {
			h.logger.Warn(logging.DestinationHTTP,
				"No UID_DOMAIN to complete the schedd administrator identity; set UID_DOMAIN or HTTP_API_SCHEDD_ADMIN_IDENTITY. User and project records are read and written with the daemon's own credential",
				"configured", configured)
		}
		return
	}
	keyDir := filepath.Dir(h.signingKeyPath)
	keyID := filepath.Base(h.signingKeyPath)
	trustDomain := h.trustDomain
	mint := func(now time.Time) (string, error) {
		// generateMCPAccessJWT backdates nbf to absorb clock skew between
		// this pod and the schedd.
		token, err := generateMCPAccessJWT(keyDir, keyID, identity, trustDomain,
			now.Unix(), now.Add(scheddAdminTokenLifetime).Unix(), scheddAdminTokenScopes)
		if err != nil {
			return "", fmt.Errorf("minting the schedd administrator credential for %s: %w", identity, err)
		}
		return token, nil
	}
	h.scheddAdmin = &scheddAdminCredential{
		identity: identity,
		token:    cachedTokenSource(mint, scheddAdminTokenRefresh, time.Now),
	}
	if h.logger != nil {
		h.logger.Info(logging.DestinationHTTP,
			"User and project records are read and written as the schedd administrator identity, with a token this server mints",
			"identity", identity, "scopes", scheddAdminTokenScopes)
	}
}

// scheddAdminContext returns ctx carrying the administrator credential and
// nothing else: the caller's own credential, or the daemon's, is not offered
// in its place. Without an administrator credential it returns ctx as it
// was.
func (h *Handler) scheddAdminContext(ctx context.Context, reason string) (context.Context, error) {
	if h.scheddAdmin == nil {
		return ctx, nil
	}
	token, err := h.scheddAdmin.token(ctx)
	if err != nil {
		return nil, err
	}
	sec, err := htcondor.NewClientSecurityConfigWithConfig(ctx, h.clientConfig, token, "", 0, "CLIENT", nil)
	if err != nil {
		return nil, fmt.Errorf("building the schedd administrator credential's security configuration: %w", err)
	}
	// Marked as acting for someone other than this daemon, which is what
	// makes the token the only credential the connection may present: if
	// the schedd refuses it, the call fails rather than retrying as the
	// daemon.
	ctx = htcondor.WithUserRequest(ctx, "schedd administrator credential: "+reason)
	return htcondor.WithSecurityConfig(ctx, sec), nil
}

// scheddConfigContext returns ctx for reading the access point's
// configuration from the schedd (DC_CONFIG_VAL, at READ): the
// administrator credential when there is one, as scheddAdminContext gives
// it, else the daemon's own.
func (h *Handler) scheddConfigContext(ctx context.Context, reason string) (context.Context, error) {
	if h.scheddAdmin == nil {
		return htcondor.WithDaemonCredential(ctx, reason), nil
	}
	return h.scheddAdminContext(ctx, reason)
}

// adminRecords wraps the user and project record calls so each one goes to
// the schedd with the administrator credential.
type adminRecords struct {
	h  *Handler
	rc placementRecordClient
}

// adminRecordsFor wraps rc, or returns it as it is when there is no
// administrator credential to present.
func (h *Handler) adminRecordsFor(rc placementRecordClient) placementRecordClient {
	if rc == nil || h.scheddAdmin == nil {
		return rc
	}
	return adminRecords{h: h, rc: rc}
}

func (a adminRecords) QueryUserRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "query user records")
	if err != nil {
		return nil, err
	}
	return a.rc.QueryUserRecords(ctx, opts)
}

func (a adminRecords) QueryProjectRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "query project records")
	if err != nil {
		return nil, err
	}
	return a.rc.QueryProjectRecords(ctx, opts)
}

func (a adminRecords) EnableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "enable record")
	if err != nil {
		return nil, err
	}
	return a.rc.EnableUserRecord(ctx, kind, name)
}

func (a adminRecords) DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "disable record")
	if err != nil {
		return nil, err
	}
	return a.rc.DisableUserRecord(ctx, kind, name, reason)
}

func (a adminRecords) EditUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "edit record")
	if err != nil {
		return nil, err
	}
	return a.rc.EditUserRecord(ctx, kind, name, attrs)
}

func (a adminRecords) UpdateUserRecordIf(ctx context.Context, kind htcondor.UserRecordKind, name, requirements string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "update record")
	if err != nil {
		return nil, err
	}
	return a.rc.UpdateUserRecordIf(ctx, kind, name, requirements, enabled, attrs)
}

func (a adminRecords) EditUserRecordIf(ctx context.Context, kind htcondor.UserRecordKind, name, requirements string, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "edit record")
	if err != nil {
		return nil, err
	}
	return a.rc.EditUserRecordIf(ctx, kind, name, requirements, attrs)
}

func (a adminRecords) UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "update record")
	if err != nil {
		return nil, err
	}
	return a.rc.UpdateUserRecord(ctx, kind, name, enabled, attrs)
}

func (a adminRecords) CreateUserRecord(ctx context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "create user record")
	if err != nil {
		return nil, err
	}
	return a.rc.CreateUserRecord(ctx, user, enabled, attrs)
}

func (a adminRecords) CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "create project record")
	if err != nil {
		return nil, err
	}
	return a.rc.CreateProjectRecord(ctx, name, enabled, attrs)
}

func (a adminRecords) DeleteUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "delete record")
	if err != nil {
		return nil, err
	}
	return a.rc.DeleteUserRecord(ctx, kind, name, reason)
}

// adminUserRecordLookup is the single-record read the revocation oracle
// makes, with the administrator credential.
type adminUserRecordLookup struct {
	h *Handler
	s *htcondor.Schedd
}

func (a adminUserRecordLookup) GetUserRecord(ctx context.Context, user string) (*htcondor.UserRecord, error) {
	ctx, err := a.h.scheddAdminContext(ctx, "read user record")
	if err != nil {
		return nil, err
	}
	return a.s.GetUserRecord(ctx, user)
}
