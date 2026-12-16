package httpserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/proxyscrub"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// SessionData represents the data stored in a session.
//
// Note: this struct used to carry a Token field that was reserved for
// per-session HTCondor token storage. The column was never written
// to and the field is gone — the schema migration in
// 0002_envelope_encryption.sql drops `http_sessions.token` to remove
// the unused secret-shaped column. Per-user tokens, when needed,
// flow through the OAuth2 / IDP storage tables instead.
type SessionData struct {
	Username  string    // Authenticated username
	Groups    []string  // User groups from IDP (for scope filtering)
	CreatedAt time.Time // When the session was created
	ExpiresAt time.Time // When the session expires
	// PlacementIdentity is the identity this session presents to
	// condor_placementd, derived from the provider's claims at login
	// (placement_identity.go). Empty when none could be derived. It is
	// the ONLY identity the user-facing placement endpoints ever send.
	PlacementIdentity string
	// DisplayName is what the provider called the person, for greeting.
	DisplayName string
	// Email is the address the provider gave at sign-in, kept for a
	// session with a placement identity: it goes on an access request,
	// for the administrators deciding it.
	Email string
	// SignInClaims are the provider's identity claims named in
	// signInClaimNames, kept like Email: they go on an access request for
	// the administrators deciding it. Nothing matches on them.
	SignInClaims map[string]string
	// Scope is sessionScopeFull for an ordinary session, or
	// sessionScopePlacement for one whose person maps to no local
	// account. A placement session has an empty Username and reaches only
	// the placement onboarding pages; see placement_session_gate.go.
	Scope string
	// IdentitySource is identitySourcePlacementd when the session's
	// HTCondor identity is the account condor_placementd assigned to
	// PlacementIdentity (HTTP_API_IDENTITY_MAP = placementd), and
	// identitySourceUserrec when it is the schedd owner record listing
	// PlacementIdentity (userrec). Username is then that account,
	// verbatim, and Placement describes it.
	IdentitySource string
	// Placement is the account behind the session for either source;
	// nil otherwise.
	Placement *PlacementAccountInfo
	// AccessGroups are the database access groups (access:<name>) the
	// sign-in passed the web interface's access check with; empty when
	// its site groups were enough. While it is set, every lookup checks
	// that the account still passes, and ends the session when it does
	// not (access_groups.go).
	AccessGroups []string
	// IDPSubject is the provider's subject for the sign-in, kept on a
	// placement-only session so the sign-in's identity mapping can be
	// re-run for it (placement_session_upgrade.go). Empty on other
	// sessions.
	IDPSubject string
}

const (
	// identitySourcePlacementd marks a session mapped through
	// condor_placementd.
	identitySourcePlacementd = "placementd"
	// identitySourceUserrec marks a session mapped through the schedd's
	// owner records (HTTP_API_IDENTITY_MAP = userrec).
	identitySourceUserrec = "userrec"
)

// isDirectorySource reports whether src is an account directory: an
// identity source whose account comes with bounds this server mints within.
func isDirectorySource(src string) bool {
	return src == identitySourcePlacementd || src == identitySourceUserrec
}

// IsDirectoryMapped reports whether the session's HTCondor identity is an
// account an account directory assigned -- condor_placementd or the
// schedd's owner records -- rather than a local account this server looked
// up. Such an account is held to what the directory grants it, and has no
// local account behind it for features that act as one.
func (sd *SessionData) IsDirectoryMapped() bool {
	return sd != nil && isDirectorySource(sd.IdentitySource) && sd.Placement != nil
}

// IsPlacementd reports whether the session's account came from
// condor_placementd.
func (sd *SessionData) IsPlacementd() bool {
	return sd.IsDirectoryMapped() && sd.IdentitySource == identitySourcePlacementd
}

// IsUserrec reports whether the session's account came from the schedd's
// owner records.
func (sd *SessionData) IsUserrec() bool {
	return sd.IsDirectoryMapped() && sd.IdentitySource == identitySourceUserrec
}

const (
	// sessionScopeFull is an ordinary browser session.
	sessionScopeFull = ""
	// sessionScopePlacement is a session that reaches only placement
	// onboarding.
	sessionScopePlacement = "placement"
)

// placementSessionPrefix starts every placement-only session's cookie value.
// It lets the request gate recognize such a session without a database read
// on every request. It cannot be forged: the stored key is the hash of the
// whole value, so editing the prefix in or out yields no session at all.
const placementSessionPrefix = "p."

// IsPlacementOnly reports whether the session is restricted to placement
// onboarding.
func (sd *SessionData) IsPlacementOnly() bool {
	return sd != nil && sd.Scope == sessionScopePlacement
}

// DefaultSessionIdleTimeout is how long a browser session lasts without a
// request, when HTTP_API_SESSION_IDLE_TIMEOUT is unset.
const DefaultSessionIdleTimeout = 7 * 24 * time.Hour

// DefaultSessionMaxLifetime is how long a browser session lasts from
// sign-in however it is used, when HTTP_API_SESSION_MAX_LIFETIME is unset.
const DefaultSessionMaxLifetime = 30 * 24 * time.Hour

// SessionStore manages HTTP sessions with SQLite persistence.
//
// A session expires ttl after its last extension, and never later than
// maxLifetime after it was created. Requests extend it (see extensionDue);
// a placement-only or placementd session keeps the expiry it was created
// with, because its bound comes from elsewhere.
//
// Lookups are cached in memory for up to sessionCacheTTL; see there for
// what that does and does not delay. Every write through the store drops
// the cached copy, so a session this server ends is gone at once.
type SessionStore struct {
	db          *sql.DB       // Database connection (shared with OAuth2Storage)
	ttl         time.Duration // Idle timeout: how long a session lasts without an extension
	maxLifetime time.Duration // Cap on a session's expiry, measured from creation
	cache       sessionCache
	// now is the clock, time.Now when nil. A test sets it to move time
	// without waiting.
	now func() time.Time
	// afterRead, when set, runs between a lookup's database read and its
	// cache store. Tests only: it is where a concurrent sign-out has to
	// land to show the store does not undo it.
	afterRead func()
}

// clock is the time a lookup is judged at.
func (s *SessionStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// NewSessionStore creates a new session store with database persistence.
// The db parameter should be the same database connection used by
// OAuth2Storage. ttl is the idle timeout, DefaultSessionIdleTimeout when
// zero; the lifetime cap is DefaultSessionMaxLifetime until
// SetMaxLifetime changes it.
func NewSessionStore(db *sql.DB, ttl time.Duration) (*SessionStore, error) {
	if ttl == 0 {
		ttl = DefaultSessionIdleTimeout
	}

	store := &SessionStore{
		db:          db,
		ttl:         ttl,
		maxLifetime: DefaultSessionMaxLifetime,
	}

	// Create sessions table if it doesn't exist
	if err := store.createTable(); err != nil {
		return nil, fmt.Errorf("failed to create sessions table: %w", err)
	}

	return store, nil
}

// createTable creates the sessions table in the database. This is
// a fallback for callers who construct a SessionStore against a DB
// that hasn't been put through goose migrations (e.g., a test
// fixture using sql.Open directly). In production the unified
// migration in 0001_init.sql + 0002_envelope_encryption.sql is
// authoritative; this CREATE TABLE IF NOT EXISTS just keeps the
// out-of-band test path working.
func (s *SessionStore) createTable() error {
	schema := `
	CREATE TABLE IF NOT EXISTS http_sessions (
		session_id TEXT PRIMARY KEY,
		username TEXT NOT NULL,
		created_at TIMESTAMP NOT NULL,
		expires_at TIMESTAMP NOT NULL,
		groups_json TEXT,
		updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	);

	CREATE INDEX IF NOT EXISTS idx_sessions_expires ON http_sessions(expires_at);
	CREATE INDEX IF NOT EXISTS idx_sessions_username ON http_sessions(username);
	`

	ctx := context.Background()
	_, err := s.db.ExecContext(ctx, schema)
	if err != nil {
		return err
	}

	// Migrate existing tables: add groups_json column if it doesn't exist
	_, _ = s.db.ExecContext(ctx, `ALTER TABLE http_sessions ADD COLUMN groups_json TEXT`)
	// And the placement identity columns (migrations 0023, 0025, 0026 and 0060).
	for _, col := range []string{"placement_identity", "display_name", "scope", "identity_source", "placement_json", "idp_subject", "email", "access_groups_json", "sign_in_claims"} {
		_, _ = s.db.ExecContext(ctx, `ALTER TABLE http_sessions ADD COLUMN `+col+` TEXT NOT NULL DEFAULT ''`)
	}

	return nil
}

// generateSessionID generates a cryptographically secure random session ID
func generateSessionID() (string, error) {
	b := make([]byte, 32) // 256 bits
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate session ID: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sessionKey is what http_sessions.session_id and idp_sessions.session_id
// store for a session ID, and oauth2_device_codes.device_code for a
// device code: its SHA-256, hex-encoded. Each is a bearer value the
// client presents (a cookie, a token-endpoint parameter), so storing it
// as is would let anyone who can read the database (a backup, a copy, a
// file left world-readable) present it. Every query on those columns
// goes through this.
func sessionKey(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:])
}

// sessionLogID identifies a session in log lines: a prefix of its
// stored sessionKey, which matches the http_sessions row without
// putting any part of the cookie value in the log.
func sessionLogID(sessionID string) string {
	return sessionKey(sessionID)[:12]
}

// Create creates a new session for the given username and groups
func (s *SessionStore) Create(username string, groups ...[]string) (string, *SessionData, error) {
	data := SessionData{Username: username}
	if len(groups) > 0 {
		data.Groups = groups[0]
	}
	return s.CreateSession(data)
}

// CreateSession stores a new session carrying data's Username, Groups,
// PlacementIdentity, DisplayName, Email, Scope and IDPSubject; the times are set
// here. A non-zero data.ExpiresAt caps the expiry. A placement-only session
// must have no Username: it is not a local user, and nothing may mistake it
// for one.
func (s *SessionStore) CreateSession(data SessionData) (string, *SessionData, error) {
	sessionID, session, args, err := s.newSession(data)
	if err != nil {
		return "", nil, err
	}
	if _, err := s.db.ExecContext(context.Background(), insertSessionSQL, args...); err != nil {
		return "", nil, fmt.Errorf("failed to store session in database: %w", err)
	}
	return sessionID, session, nil
}

// Rotate replaces the placement-only session oldID with a new session
// carrying data, under a new id: the new row is stored and the old one
// deleted in one transaction, so exactly one of them exists afterwards.
// It fails, storing nothing, when oldID is not a placement-only session --
// including when a concurrent Rotate already replaced it.
func (s *SessionStore) Rotate(oldID string, data SessionData) (string, *SessionData, error) {
	sessionID, session, args, err := s.newSession(data)
	if err != nil {
		return "", nil, err
	}
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("rotating the session: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	defer s.cache.invalidate(sessionKey(oldID))
	res, err := tx.ExecContext(ctx, `DELETE FROM http_sessions WHERE session_id = ? AND scope = ? AND expires_at > ?`,
		sessionKey(oldID), sessionScopePlacement, time.Now())
	if err != nil {
		return "", nil, fmt.Errorf("rotating the session: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return "", nil, fmt.Errorf("rotating the session: the placement-only session is gone")
	}
	if _, err := tx.ExecContext(ctx, insertSessionSQL, args...); err != nil {
		return "", nil, fmt.Errorf("rotating the session: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("rotating the session: %w", err)
	}
	return sessionID, session, nil
}

const insertSessionSQL = `INSERT INTO http_sessions (session_id, username, created_at, expires_at, groups_json,
	placement_identity, display_name, scope, identity_source, placement_json, idp_subject, email, access_groups_json,
	sign_in_claims)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// newSession checks data and makes the session to store: its id, the
// session, and the arguments to insertSessionSQL.
func (s *SessionStore) newSession(data SessionData) (string, *SessionData, []any, error) {
	if data.Scope == sessionScopePlacement && data.Username != "" {
		return "", nil, nil, fmt.Errorf("a placement-only session cannot carry a username")
	}
	if data.Scope != sessionScopeFull && data.Scope != sessionScopePlacement {
		return "", nil, nil, fmt.Errorf("unknown session scope %q", data.Scope)
	}
	if isDirectorySource(data.IdentitySource) &&
		(data.Placement == nil || data.Placement.Account == "" || data.Username != data.Placement.Account) {
		return "", nil, nil, fmt.Errorf("a %s session's username must be its account", data.IdentitySource)
	}
	sessionID, err := generateSessionID()
	if err != nil {
		return "", nil, nil, err
	}
	if data.Scope == sessionScopePlacement {
		sessionID = placementSessionPrefix + sessionID
	}

	now := s.clock()
	session := &SessionData{
		Username:          data.Username,
		Groups:            data.Groups,
		CreatedAt:         now,
		ExpiresAt:         now.Add(min(s.ttl, s.maxLifetime)),
		PlacementIdentity: data.PlacementIdentity,
		DisplayName:       data.DisplayName,
		Email:             data.Email,
		SignInClaims:      data.SignInClaims,
		Scope:             data.Scope,
		IdentitySource:    data.IdentitySource,
		Placement:         data.Placement,
		IDPSubject:        data.IDPSubject,
		AccessGroups:      data.AccessGroups,
	}
	if !data.ExpiresAt.IsZero() && data.ExpiresAt.Before(session.ExpiresAt) {
		session.ExpiresAt = data.ExpiresAt
	}
	// A placementd account is honored no longer than its mapping.
	if session.IsDirectoryMapped() && !session.Placement.MappingExpiresAt.IsZero() &&
		session.Placement.MappingExpiresAt.Before(session.ExpiresAt) {
		session.ExpiresAt = session.Placement.MappingExpiresAt
	}
	placementJSON, err := encodePlacementAccount(session.Placement)
	if err != nil {
		return "", nil, nil, err
	}

	// Serialize groups as JSON
	var groupsJSON sql.NullString
	if len(session.Groups) > 0 {
		data, err := json.Marshal(session.Groups)
		if err != nil {
			return "", nil, nil, fmt.Errorf("failed to serialize groups: %w", err)
		}
		groupsJSON = sql.NullString{String: string(data), Valid: true}
	}

	// The `token` column was dropped in migration 0002 — the field was
	// reserved but never populated, and an unused secret-shaped column on
	// disk was a footgun.
	accessJSON := ""
	if len(session.AccessGroups) > 0 {
		raw, err := json.Marshal(session.AccessGroups)
		if err != nil {
			return "", nil, nil, fmt.Errorf("failed to serialize access groups: %w", err)
		}
		accessJSON = string(raw)
	}
	claimsJSON := ""
	if len(session.SignInClaims) > 0 {
		raw, err := json.Marshal(session.SignInClaims)
		if err != nil {
			return "", nil, nil, fmt.Errorf("failed to serialize sign-in claims: %w", err)
		}
		claimsJSON = string(raw)
	}
	args := []any{sessionKey(sessionID), session.Username, session.CreatedAt, session.ExpiresAt, groupsJSON,
		session.PlacementIdentity, session.DisplayName, session.Scope, session.IdentitySource, placementJSON,
		session.IDPSubject, session.Email, accessJSON, claimsJSON}
	return sessionID, session, args, nil
}

// Get retrieves a session by ID
// Returns nil if session doesn't exist or has expired
//
// A session read in the last sessionCacheTTL is answered from memory,
// still checked against its expiry. GetFresh always reads the database.
func (s *SessionStore) Get(sessionID string) *SessionData {
	now := s.clock()
	if sd, ok := s.cache.get(sessionKey(sessionID), now); ok {
		return sd
	}
	return s.GetFresh(sessionID)
}

// GetFresh is Get reading the database whatever the cache holds, and
// caching what it reads. For a check that decides whether work already
// under way may go on, which runs rarely enough that exactness is free.
func (s *SessionStore) GetFresh(sessionID string) *SessionData {
	ctx := context.Background()
	key := sessionKey(sessionID)
	gen := s.cache.generation()
	now := s.clock()

	var session SessionData
	var groupsJSON sql.NullString
	var placementJSON, accessJSON, claimsJSON string

	err := s.db.QueryRowContext(ctx,
		`SELECT username, created_at, expires_at, groups_json,
		        placement_identity, display_name, scope, identity_source, placement_json, idp_subject, email,
		        access_groups_json, sign_in_claims
		 FROM http_sessions
		 WHERE session_id = ? AND expires_at > ?`,
		key, now).Scan(&session.Username, &session.CreatedAt, &session.ExpiresAt, &groupsJSON,
		&session.PlacementIdentity, &session.DisplayName, &session.Scope, &session.IdentitySource, &placementJSON,
		&session.IDPSubject, &session.Email, &accessJSON, &claimsJSON)

	if err != nil {
		// Session not found or expired. Whatever the cache remembers of
		// it is out of date too.
		s.cache.forget(key)
		return nil
	}

	if groupsJSON.Valid && groupsJSON.String != "" {
		_ = json.Unmarshal([]byte(groupsJSON.String), &session.Groups)
	}
	if claimsJSON != "" {
		// Shown to administrators only; one that cannot be read is
		// simply not shown.
		_ = json.Unmarshal([]byte(claimsJSON), &session.SignInClaims)
	}
	if accessJSON != "" {
		if err := json.Unmarshal([]byte(accessJSON), &session.AccessGroups); err != nil || len(session.AccessGroups) == 0 {
			// A session whose access rested on groups it can no
			// longer name is no session: it would never be re-checked.
			s.cache.forget(key)
			return nil
		}
	}
	if isDirectorySource(session.IdentitySource) {
		info, err := decodePlacementAccount(placementJSON)
		if err != nil || info == nil || info.Account != session.Username {
			// A placementd session whose account cannot be read back is
			// no session: minting for it would have no bound.
			s.cache.forget(key)
			return nil
		}
		session.Placement = info
	}

	if s.afterRead != nil {
		s.afterRead()
	}
	s.cache.put(key, &session, gen, now)
	return &session
}

// UpdatePlacement stores a placementd session's re-read account and its
// expiry. The caller never moves the expiry later than it was.
func (s *SessionStore) UpdatePlacement(sessionID string, info *PlacementAccountInfo, expiresAt time.Time) error {
	placementJSON, err := encodePlacementAccount(info)
	if err != nil {
		return err
	}
	defer s.cache.invalidate(sessionKey(sessionID))
	_, err = s.db.ExecContext(context.Background(),
		`UPDATE http_sessions SET placement_json = ?, expires_at = ?
		 WHERE session_id = ? AND identity_source IN (?, ?)`,
		placementJSON, expiresAt, sessionKey(sessionID), identitySourcePlacementd, identitySourceUserrec)
	return err
}

// SetMaxLifetime sets the cap on a session's expiry, measured from its
// creation. Zero leaves the current cap.
func (s *SessionStore) SetMaxLifetime(d time.Duration) {
	if d > 0 {
		s.maxLifetime = d
	}
}

// slides reports whether requests extend sd. A placement-only session is
// a short onboarding step, and a placementd session is bounded by its
// account mapping, which UpdatePlacement keeps; both keep the expiry they
// were created with.
func (s *SessionStore) slides(sd *SessionData) bool {
	return sd != nil && sd.Scope == sessionScopeFull && !isDirectorySource(sd.IdentitySource)
}

// cookieExpiry is when the browser should drop sd's cookie: the lifetime
// cap for a session that slides, since the server extends the session
// without reissuing the cookie and decides expiry itself; otherwise the
// session's own expiry.
func (s *SessionStore) cookieExpiry(sd *SessionData) time.Time {
	if s.slides(sd) {
		return sd.CreatedAt.Add(s.maxLifetime)
	}
	return sd.ExpiresAt
}

// extensionStep is the least an extension moves a session's expiry, so a
// session in steady use is written at most once per step rather than on
// every request.
func (s *SessionStore) extensionStep() time.Duration {
	return min(time.Hour, s.ttl/10)
}

// extensionDue reports whether sd, judged at now, is due an extension,
// and the expiry it would be extended to: ttl from now, capped at
// maxLifetime from creation.
func (s *SessionStore) extensionDue(sd *SessionData, now time.Time) (time.Time, bool) {
	if !s.slides(sd) {
		return time.Time{}, false
	}
	to := now.Add(s.ttl)
	if limit := sd.CreatedAt.Add(s.maxLifetime); limit.Before(to) {
		to = limit
	}
	return to, to.Sub(sd.ExpiresAt) >= s.extensionStep()
}

// Extend moves a live session's expiry forward to `to`. It never moves an
// expiry back, and never revives a session that has already expired.
func (s *SessionStore) Extend(sessionID string, to time.Time) error {
	defer s.cache.invalidate(sessionKey(sessionID))
	_, err := s.db.ExecContext(context.Background(),
		`UPDATE http_sessions SET expires_at = ?
		 WHERE session_id = ? AND expires_at > ? AND expires_at < ?`,
		to, sessionKey(sessionID), s.clock(), to)
	return err
}

// Delete removes a session
func (s *SessionStore) Delete(sessionID string) {
	ctx := context.Background()
	defer s.cache.invalidate(sessionKey(sessionID))
	_, _ = s.db.ExecContext(ctx, `DELETE FROM http_sessions WHERE session_id = ?`, sessionKey(sessionID))
}

// DeleteAccessSessions ends every session of account whose sign-in passed
// the access check through database access groups, and reports how many.
func (s *SessionStore) DeleteAccessSessions(ctx context.Context, account string) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id FROM http_sessions WHERE username = ? AND access_groups_json != ''`, account)
	if err != nil {
		return 0, err
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			return 0, err
		}
		keys = append(keys, k)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, k := range keys {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM http_sessions WHERE session_id = ?`, k); err != nil {
			return 0, err
		}
		s.cache.invalidate(k)
	}
	return len(keys), nil
}

// DeleteUserrecSessions ends every session that signed in as account
// through its owner record listing identity, and reports how many.
func (s *SessionStore) DeleteUserrecSessions(ctx context.Context, account, identity string) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT session_id, placement_identity FROM http_sessions WHERE username = ? AND identity_source = ?`,
		account, identitySourceUserrec)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var k, id string
		if err := rows.Scan(&k, &id); err != nil {
			return 0, err
		}
		if recattrs.NormalizeIdentity(id) == recattrs.NormalizeIdentity(identity) {
			keys = append(keys, k)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	_ = rows.Close()
	for i, k := range keys {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM http_sessions WHERE session_id = ?`, k); err != nil {
			return i, err
		}
		s.cache.invalidate(k)
	}
	return len(keys), nil
}

// Cleanup removes expired sessions
func (s *SessionStore) Cleanup() {
	ctx := context.Background()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM http_sessions WHERE expires_at <= ?`, time.Now())
}

// Size returns the number of active sessions
func (s *SessionStore) Size() int {
	ctx := context.Background()
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM http_sessions WHERE expires_at > ?`,
		time.Now()).Scan(&count)
	if err != nil {
		return 0
	}
	return count
}

// sessionCookieName is the name of the HTTP session cookie. Defined in
// proxyscrub so the job proxies strip exactly this name.
const sessionCookieName = proxyscrub.SessionCookie

// setSessionCookie sets an HTTP session cookie.
//
// Cookie attributes:
//   - HttpOnly: prevents JS readout (XSS containment).
//   - Secure: only sent over HTTPS.
//   - SameSite=Strict: NOT sent on cross-site requests (top-level
//     navigation OR subresource). The SPA is served from the same
//     origin as the API, so all in-app navigation works. The
//     cross-site impact: a user clicking a bookmark / Slack link to
//     a deep page will appear logged-out and bounce through SSO once
//     before reaching the page (one extra hop, not broken). The
//     IdP-role flow (/idp/* hosted by this server) similarly may
//     pick up an extra hop when a relying party redirects in
//     cross-site; the /idp/login page handles re-authentication.
//
// Strict is preferred over Lax here because Lax still allows
// top-level GET navigation to carry the cookie, which is a CSRF
// foothold for any state-changing endpoint that accidentally
// accepts GET. Switching to Strict closes that class of bug at the
// cookie layer rather than relying on per-endpoint method checks.
func (s *Handler) setSessionCookie(w http.ResponseWriter, sessionID string, expiresAt time.Time) {
	// Determine if we should use Secure flag (HTTPS only)
	// In production, sessions should only be transmitted over HTTPS
	secure := true // Default to secure
	// TODO: Could make this configurable via Server.Config

	cookie := &http.Cookie{
		Name:     sessionCookieName,
		Value:    sessionID,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int(time.Until(expiresAt).Seconds()),
		HttpOnly: true,                    // Prevent JavaScript access
		Secure:   secure,                  // HTTPS only in production
		SameSite: http.SameSiteStrictMode, // CSRF — see doc comment
	}

	http.SetCookie(w, cookie)
}

// getSessionCookie retrieves the session cookie from the request
func getSessionCookie(r *http.Request) (string, error) {
	cookie, err := r.Cookie(sessionCookieName)
	if err != nil {
		return "", err
	}
	return cookie.Value, nil
}

// clearSessionCookie clears the session cookie.
// SameSite must match setSessionCookie so the browser correctly
// scopes the deletion request to a same-site response.
func (s *Handler) clearSessionCookie(w http.ResponseWriter) {
	cookie := &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1, // Delete cookie
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}
	http.SetCookie(w, cookie)
}

// getSessionFromRequest extracts session data from the request
// Returns the session data and true if a valid session exists.
//
// A placement-only session is NOT returned: to every caller of this, it is no
// session at all. It has no local username, and code that authenticates as
// session.Username must never see an empty one. The few handlers that serve
// placement-only sessions use getAnySessionFromRequest.
func (s *Handler) getSessionFromRequest(r *http.Request) (*SessionData, bool) {
	session, ok := s.getAnySessionFromRequest(r)
	if !ok || session.IsPlacementOnly() {
		return nil, false
	}
	return session, true
}

// getAnySessionFromRequest is getSessionFromRequest including placement-only
// sessions. Only placement onboarding, /api/v1/auth/me and the session gate
// call it.
func (s *Handler) getAnySessionFromRequest(r *http.Request) (*SessionData, bool) {
	sessionID, err := getSessionCookie(r)
	if err != nil {
		return nil, false
	}

	if s.sessionStore == nil {
		return nil, false
	}

	session := s.sessionStore.Get(sessionID)
	if session == nil {
		return nil, false
	}
	if !s.sessionAccessHolds(r.Context(), sessionID, session) {
		return nil, false
	}
	if session = s.extendSessionIfDue(r.Context(), sessionID, session); session == nil {
		return nil, false
	}

	// Usage counting learns who this is here rather than in
	// createAuthenticatedContext, because many endpoints -- the whole
	// admin surface among them -- authenticate from the session alone
	// and never build a schedd context. This is the one place every
	// one of them passes through.
	//
	// The session cookie is this server's own sign-in, and the
	// single-page app is the only thing that holds one, so it also
	// settles what the client is.
	//
	// A placement-only session has no local username; it is counted
	// under its placement identity, as its audit events are.
	actor := session.Username
	if actor == "" {
		actor = session.PlacementIdentity
	}
	noteRESTActor(r.Context(), actor)
	noteRESTClient(r.Context(), restClientWebUI)

	return session, true
}
