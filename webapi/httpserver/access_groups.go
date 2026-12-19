package httpserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Database-managed access groups (HTTP_API_GROUP_SOURCE = db).
//
// The db group source contributes the access groups this server keeps in
// its own database, each membership with its expiry. Every such group is
// named access:<name>; the provisional group (HTTP_API_PROVISIONAL_GROUP,
// default access:provisional) is the one an access approval grants, with a
// required expiry.
//
// The two group sets are kept apart. A session holds site groups (token,
// system, file:) and database groups. An entry of HTTP_API_WEBUI_ACCESS_GROUPS
// or HTTP_API_MCP_ACCESS_GROUPS that starts with access: matches database
// groups only; any other entry, and every entry of every other group
// setting, matches site groups only (groupListMatches skips access:
// entries). A site group that happens to be named access:<x> therefore
// matches nothing, and the settings that grant power refuse access:
// entries at startup and reconfigure (checkAccessGroupSettings).
//
// The database decides: a membership past its expiry no longer counts at
// the next session lookup or mint, whether or not the sweeper has run. The
// sweeper (runAccessSweeper) then marks it expired, ends the sessions that
// rested on it, and disables the account's owner record, re-enabling only a
// record it disabled itself (_htc_ProvisionalDisabled).

const (
	// accessGroupPrefix starts every database access group's name.
	accessGroupPrefix = "access:"
	// DefaultProvisionalGroup is HTTP_API_PROVISIONAL_GROUP's default.
	DefaultProvisionalGroup = "access:provisional"
	// DefaultProvisionalDuration is HTTP_API_PROVISIONAL_DEFAULT_DURATION's
	// default.
	DefaultProvisionalDuration = 30 * 24 * time.Hour
	// DefaultProvisionalMaxDuration is HTTP_API_PROVISIONAL_MAX_DURATION's
	// default.
	DefaultProvisionalMaxDuration = 90 * 24 * time.Hour
	// provisionalDisableReason is the DisableReason written at expiry.
	provisionalDisableReason = "Provisional access expired"
	// accessSweepEvery is how often the sweeper runs: expiry takes effect
	// on the owner record within this.
	accessSweepEvery = 30 * time.Second
	// groupSourceDB is the db group source in HTTP_API_GROUP_SOURCE.
	groupSourceDB = "db"
)

// Membership states.
const (
	accessActive  = "active"
	accessExpired = "expired"
	accessRevoked = "revoked"
	// accessPromoted is a provisional membership an administrator moved
	// to a standing group, or ended because a site login group admits
	// the account.
	accessPromoted = "promoted"
)

// Owner-record work a membership still owes (access_memberships.record_state).
const (
	recordNothing  = ""
	recordDisable  = "disable"
	recordDisabled = "disabled"
	recordEnable   = "enable"
)

// provisionalDisabledByUs selects an owner record the sweeper disabled at
// expiry that still carries its marker and its reason. Disables through
// this server remove the marker, and a disable with its own reason
// replaces the reason. `condor_qusers -disable` without -reason changes
// nothing the schedd keeps (DISABLE_USERREC sets Enabled and, when given,
// DisableReason; nothing else), so such a disable cannot be told apart
// and a renewal re-enables the record.
var provisionalDisabledByUs = "TARGET." + recattrs.ProvisionalDisabled + " =?= true && TARGET.DisableReason =?= " +
	htcondor.QuoteClassAdString(provisionalDisableReason)

// accessNameRE is what an access group's name may be.
var accessNameRE = regexp.MustCompile(`^access:[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// isAccessGroupName reports whether name is in the access: namespace.
func isAccessGroupName(name string) bool {
	return len(name) >= len(accessGroupPrefix) && strings.EqualFold(name[:len(accessGroupPrefix)], accessGroupPrefix)
}

var (
	errAccessDisabled  = errors.New("database access groups are not enabled (HTTP_API_GROUP_SOURCE does not list db)")
	errAccessNoGroup   = errors.New("no such access group")
	errAccessBadName   = errors.New("an access group's name is access: followed by letters, digits, '.', '_' or '-' (at most 64)")
	errAccessNoExpiry  = errors.New("provisional access needs an expiry")
	errAccessPast      = errors.New("the expiry is not in the future")
	errAccessNotMember = errors.New("the account holds no such membership")
	// errProvisionalEnded is an account whose provisional access expired
	// or was revoked.
	errProvisionalEnded = errors.New("provisional access has ended")
)

// errAccessTooLong is an expiry past the provisional maximum.
type errAccessTooLong struct{ max time.Duration }

func (e errAccessTooLong) Error() string {
	return fmt.Sprintf("provisional access may be set at most %s ahead (HTTP_API_PROVISIONAL_MAX_DURATION)", formatDays(e.max))
}

func formatDays(d time.Duration) string {
	if d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
	}
	return d.String()
}

// accessConfig is the Handler's database access group settings.
type accessConfig struct {
	// enabled is HTTP_API_GROUP_SOURCE listing db.
	enabled          bool
	provisionalGroup string
	defaultDuration  time.Duration
	maxDuration      time.Duration
	// siteGroupLogged remembers the access:-named site groups already
	// logged, so each is logged once.
	siteGroupLogged sync.Map
	// now is the clock; tests set it.
	now func() time.Time
}

func (c *accessConfig) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// accessMembership is one row of access_memberships.
type accessMembership struct {
	Group       string    `json:"group"`
	Account     string    `json:"account"`
	ExpiresAt   time.Time `json:"expires_at,omitzero"`
	State       string    `json:"state"`
	GrantedBy   string    `json:"granted_by,omitempty"`
	GrantedAt   time.Time `json:"granted_at"`
	RequestID   string    `json:"request_id,omitempty"`
	EndedAt     time.Time `json:"ended_at,omitzero"`
	RecordState string    `json:"-"`
	// GrantedProjects are the projects of the access request whose
	// approval granted it: the projects whose leads may renew it.
	GrantedProjects []string `json:"granted_projects,omitempty"`
}

// current reports whether the membership counts at now.
func (m *accessMembership) current(now time.Time) bool {
	return m.State == accessActive && (m.ExpiresAt.IsZero() || m.ExpiresAt.After(now))
}

// accessActor is who changes a membership, for the audit event.
type accessActor struct {
	// Name is the actor's account, or "" for the server itself.
	Name string
	// Role is "admin", "lead:<project>", "scim" or "system".
	Role string
}

// accessAccount is the account a membership is keyed on: actor as given
// when it carries a domain, else actor in UID_DOMAIN.
func (h *Handler) accessAccount(actor string) string {
	if actor == "" || strings.Contains(actor, "@") || h.uidDomain == "" {
		return actor
	}
	return actor + "@" + h.uidDomain
}

func epochOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func timeOrZero(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

const accessMembershipColumns = `group_name, account, expires_at, state, granted_by, granted_at, request_id, ended_at, record_state, granted_projects`

func scanAccessMembership(scan func(...any) error) (accessMembership, error) {
	var m accessMembership
	var exp, granted, ended int64
	var projects string
	err := scan(&m.Group, &m.Account, &exp, &m.State, &m.GrantedBy, &granted, &m.RequestID, &ended, &m.RecordState, &projects)
	m.ExpiresAt, m.GrantedAt, m.EndedAt = timeOrZero(exp), timeOrZero(granted), timeOrZero(ended)
	m.GrantedProjects = strings.Fields(projects)
	return m, err
}

func (h *Handler) queryAccessMemberships(ctx context.Context, where string, args ...any) ([]accessMembership, error) {
	if h.db == nil {
		return nil, nil
	}
	// where is always one of this file's constant clauses; values go in
	// args.
	rows, err := h.db.QueryContext(ctx, `SELECT `+accessMembershipColumns+` FROM access_memberships WHERE `+where+ //nolint:gosec // G202: see above
		` ORDER BY group_name, account`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []accessMembership
	for rows.Next() {
		m, err := scanAccessMembership(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// accessMembershipsOf is every membership row of account, ended ones too.
func (h *Handler) accessMembershipsOf(ctx context.Context, account string) ([]accessMembership, error) {
	return h.queryAccessMemberships(ctx, `account = ?`, account)
}

func (h *Handler) accessMembership(ctx context.Context, group, account string) (*accessMembership, error) {
	ms, err := h.queryAccessMemberships(ctx, `group_name = ? AND account = ?`, group, account)
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return &ms[0], nil
}

// dbAccessGroups is the database access groups actor holds now: active
// and unexpired. Nothing when the db source is off; an unreadable database
// is nothing too, which only ever narrows access.
func (h *Handler) dbAccessGroups(ctx context.Context, actor string) []string {
	if !h.access.enabled || actor == "" || h.db == nil {
		return nil
	}
	now := h.access.clock().Unix()
	rows, err := h.db.QueryContext(ctx, `SELECT group_name FROM access_memberships
		WHERE account = ? AND state = ? AND (expires_at = 0 OR expires_at > ?)`, h.accessAccount(actor), accessActive, now)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not read database access groups; the account holds none",
			"account", actor, "error", err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var g string
		if rows.Scan(&g) == nil {
			out = append(out, g)
		}
	}
	return out
}

// provisionalStanding is account's provisional access. until is when it
// ends, while the account holds it now. ended reports a provisional
// membership the account held that has expired or was revoked, whether or
// not the sweeper has run: such an account is refused sessions and tokens
// until its access is renewed or promoted. A database that cannot be read
// counts as ended.
func (h *Handler) provisionalStanding(ctx context.Context, account string) (until time.Time, ended bool) {
	until, ended, err := h.provisionalRead(ctx, account)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not read an account's provisional access; refusing",
			"account", h.accessAccount(account), "error", err)
		return time.Time{}, true
	}
	return until, ended
}

// provisionalRead is provisionalStanding with a read that failed reported
// as err rather than as ended. A caller about to destroy something on
// ended -- a session, a refresh grant -- uses it, so a database that could
// not answer (the request's own context canceled, among others) refuses
// the one request without ending what the account holds.
func (h *Handler) provisionalRead(ctx context.Context, account string) (until time.Time, ended bool, err error) {
	if !h.access.enabled || account == "" || h.db == nil {
		return time.Time{}, false, nil
	}
	m, err := h.accessMembership(ctx, h.access.provisionalGroup, h.accessAccount(account))
	switch {
	case err != nil:
		return time.Time{}, false, err
	case m == nil || m.State == accessPromoted:
		return time.Time{}, false, nil
	case m.current(h.access.clock()):
		return m.ExpiresAt, false, nil
	}
	return time.Time{}, true, nil
}

// provisionalCap is the expiry for a token minted for account that would
// otherwise end at exp: no later than its provisional access. It refuses
// an account whose provisional access has ended.
func (h *Handler) provisionalCap(ctx context.Context, account string, exp time.Time) (time.Time, error) {
	until, ended := h.provisionalStanding(ctx, account)
	switch {
	case ended:
		return time.Time{}, fmt.Errorf("%w: %s", errProvisionalEnded, h.accessAccount(account))
	case !until.IsZero() && until.Before(exp):
		return until, nil
	}
	return exp, nil
}

// logAccessNamedSiteGroups logs, once per name, a site group whose name is
// in the access: namespace: it matches no setting.
func (h *Handler) logAccessNamedSiteGroups(groups []string) {
	for _, g := range groups {
		if !isAccessGroupName(g) {
			continue
		}
		if _, seen := h.access.siteGroupLogged.LoadOrStore(strings.ToLower(g), true); seen {
			continue
		}
		h.logger.Warn(logging.DestinationSecurity,
			"A site group is named in the access: namespace; it matches no setting (access: entries match database access groups only)",
			"group", g)
	}
}

// accessGroupExists reports whether group may hold members: the
// provisional group always, any other once created.
func (h *Handler) accessGroupExists(ctx context.Context, group string) (bool, error) {
	if strings.EqualFold(group, h.access.provisionalGroup) {
		return true, nil
	}
	var one int
	err := h.db.QueryRowContext(ctx, `SELECT 1 FROM access_groups WHERE name = ?`, group).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// checkProvisionalExpiry applies the provisional rules to a requested
// expiry: zero means the default from now; it must be in the future and at
// most the maximum ahead.
func (h *Handler) checkProvisionalExpiry(expires time.Time) (time.Time, error) {
	now := h.access.clock()
	if expires.IsZero() {
		return now.Add(h.access.defaultDuration).Truncate(time.Second), nil
	}
	if !expires.After(now) {
		return time.Time{}, errAccessPast
	}
	if expires.After(now.Add(h.access.maxDuration)) {
		return time.Time{}, errAccessTooLong{max: h.access.maxDuration}
	}
	return expires.Truncate(time.Second), nil
}

// grantAccess grants account membership of group until expires, or moves
// the expiry of a membership it holds: zero expires is the provisional
// default, or no expiry for a standing group. It re-enables an owner
// record this server disabled at an earlier expiry.
func (h *Handler) grantAccess(ctx context.Context, by accessActor, group, account string, expires time.Time, requestID string) (accessMembership, error) {
	return h.grantAccessForProjects(ctx, by, group, account, expires, requestID, nil)
}

// grantAccessForProjects is grantAccess for an approval naming projects:
// they are recorded as the membership's GrantedProjects. With none, a
// membership keeps those it has.
func (h *Handler) grantAccessForProjects(ctx context.Context, by accessActor, group, account string, expires time.Time,
	requestID string, projects []string) (accessMembership, error) {
	m, err := h.grantAccessOnce(ctx, by, group, account, expires, requestID, projects)
	if err != nil {
		h.auditAccessRefused(ctx, by, audit.AppAccessGrant, group, h.accessAccount(account), err)
	}
	return m, err
}

func (h *Handler) grantAccessOnce(ctx context.Context, by accessActor, group, account string, expires time.Time, requestID string,
	projects []string) (accessMembership, error) {
	if !h.access.enabled || h.db == nil {
		return accessMembership{}, errAccessDisabled
	}
	if !accessNameRE.MatchString(group) {
		return accessMembership{}, errAccessBadName
	}
	ok, err := h.accessGroupExists(ctx, group)
	if err != nil {
		return accessMembership{}, err
	}
	if !ok {
		return accessMembership{}, errAccessNoGroup
	}
	account = h.accessAccount(account)
	if account == "" {
		return accessMembership{}, errors.New("an account is required")
	}
	provisional := strings.EqualFold(group, h.access.provisionalGroup)
	if provisional {
		if expires, err = h.checkProvisionalExpiry(expires); err != nil {
			return accessMembership{}, err
		}
	} else if !expires.IsZero() && !expires.After(h.access.clock()) {
		return accessMembership{}, errAccessPast
	}

	prev, err := h.accessMembership(ctx, group, account)
	if err != nil {
		return accessMembership{}, err
	}
	now := h.access.clock()
	recordState := recordNothing
	if prev != nil && (prev.RecordState == recordDisabled || prev.RecordState == recordDisable) {
		recordState = recordEnable
	}
	_, err = h.db.ExecContext(ctx, `INSERT INTO access_memberships
		(group_name, account, expires_at, state, granted_by, granted_at, request_id, ended_at, record_state, granted_projects)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
		ON CONFLICT(group_name, account) DO UPDATE SET expires_at = excluded.expires_at, state = excluded.state,
		granted_by = excluded.granted_by, granted_at = excluded.granted_at,
		request_id = CASE WHEN excluded.request_id != '' THEN excluded.request_id ELSE request_id END,
		ended_at = 0, record_state = excluded.record_state,
		granted_projects = CASE WHEN excluded.granted_projects != '' THEN excluded.granted_projects ELSE granted_projects END`,
		group, account, epochOrZero(expires), accessActive, by.Name, now.Unix(), requestID, recordState, strings.Join(projects, " "))
	if err != nil {
		return accessMembership{}, fmt.Errorf("storing the membership: %w", err)
	}
	typ := audit.AppAccessGrant
	var old time.Time
	if prev != nil && prev.current(now) {
		typ, old = audit.AppAccessExtend, prev.ExpiresAt
	}
	h.auditAccess(ctx, by, typ, group, account, old, expires, requestID, "")
	if provisional {
		h.writeProvisionalExpires(ctx, account, expires)
	}
	if recordState == recordEnable {
		h.reconcileAccessRecord(ctx, group, account)
	}
	m, err := h.accessMembership(ctx, group, account)
	if err != nil || m == nil {
		return accessMembership{}, fmt.Errorf("reading the membership back: %w", err)
	}
	return *m, nil
}

// revokeAccess ends account's membership of group by hand: its access
// sessions end at once. The owner record is not disabled; that is
// reserved for expiry, and an administrator suspends a user separately.
func (h *Handler) revokeAccess(ctx context.Context, by accessActor, group, account string) error {
	err := h.revokeAccessOnce(ctx, by, group, account)
	if err != nil {
		h.auditAccessRefused(ctx, by, audit.AppAccessRevoke, group, h.accessAccount(account), err)
	}
	return err
}

func (h *Handler) revokeAccessOnce(ctx context.Context, by accessActor, group, account string) error {
	if !h.access.enabled || h.db == nil {
		return errAccessDisabled
	}
	account = h.accessAccount(account)
	prev, err := h.accessMembership(ctx, group, account)
	if err != nil {
		return err
	}
	if prev == nil || prev.State != accessActive {
		return errAccessNotMember
	}
	now := h.access.clock()
	recordState := recordNothing
	if prev.RecordState == recordDisabled || prev.RecordState == recordDisable {
		// A record disabled at an earlier expiry stays as it is.
		recordState = prev.RecordState
	}
	if _, err := h.db.ExecContext(ctx, `UPDATE access_memberships SET state = ?, ended_at = ?, record_state = ?
		WHERE group_name = ? AND account = ?`, accessRevoked, now.Unix(), recordState, group, account); err != nil {
		return err
	}
	h.auditAccess(ctx, by, audit.AppAccessRevoke, group, account, prev.ExpiresAt, time.Time{}, prev.RequestID, "")
	if strings.EqualFold(group, h.access.provisionalGroup) {
		h.writeProvisionalExpires(ctx, account, time.Time{})
	}
	h.endAccessSessions(ctx, account, "access_revoked")
	return nil
}

// promoteAccess moves account's provisional membership to the standing
// group to (with no expiry), or with to "" ends it, for an account a site
// login group now admits. _htc_ProvisionalExpires is removed, and an owner
// record this server disabled at an earlier expiry is re-enabled.
func (h *Handler) promoteAccess(ctx context.Context, by accessActor, account, to string) error {
	err := h.promoteAccessOnce(ctx, by, account, to)
	if err != nil {
		h.auditAccessRefused(ctx, by, audit.AppAccessPromote, h.access.provisionalGroup, h.accessAccount(account), err)
	}
	return err
}

func (h *Handler) promoteAccessOnce(ctx context.Context, by accessActor, account, to string) error {
	if !h.access.enabled || h.db == nil {
		return errAccessDisabled
	}
	account = h.accessAccount(account)
	group := h.access.provisionalGroup
	prev, err := h.accessMembership(ctx, group, account)
	if err != nil {
		return err
	}
	if prev == nil || prev.State == accessPromoted {
		return errAccessNotMember
	}
	if to != "" {
		if strings.EqualFold(to, group) {
			return errors.New("promotion moves provisional access to another group")
		}
		if _, err := h.grantAccess(ctx, by, to, account, time.Time{}, prev.RequestID); err != nil {
			return err
		}
	}
	now := h.access.clock()
	recordState := recordNothing
	if prev.RecordState == recordDisabled || prev.RecordState == recordDisable {
		recordState = recordEnable
	}
	if _, err := h.db.ExecContext(ctx, `UPDATE access_memberships SET state = ?, ended_at = ?, record_state = ?
		WHERE group_name = ? AND account = ?`, accessPromoted, now.Unix(), recordState, group, account); err != nil {
		return err
	}
	h.auditAccess(ctx, by, audit.AppAccessPromote, group, account, prev.ExpiresAt, time.Time{}, prev.RequestID, to)
	h.writeProvisionalExpires(ctx, account, time.Time{})
	if recordState == recordEnable {
		h.reconcileAccessRecord(ctx, group, account)
	}
	if to == "" {
		h.endAccessSessions(ctx, account, "access_promoted")
	}
	return nil
}

// endAccessSessions ends account's sessions whose sign-in rested on
// database access groups.
func (h *Handler) endAccessSessions(ctx context.Context, account, reason string) {
	if h.sessionStore == nil {
		return
	}
	n, err := h.sessionStore.DeleteAccessSessions(ctx, account)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not end an account's access sessions", "account", account, "error", err)
		return
	}
	if n == 0 {
		return
	}
	h.logger.Info(logging.DestinationSecurity, "Ended sessions whose access rested on a database access group",
		"account", account, "sessions", n, "reason", reason)
	ended := audit.NewAppEvent(audit.AppSessionEnded, account)
	ended.Outcome = audit.OutcomeSuccess
	ended.Reason = reason
	ended.Target = account
	ended.Details = map[string]any{"Sessions": n}
	h.recordApp(ctx, ended)
}

func (h *Handler) auditAccess(ctx context.Context, by accessActor, typ, group, account string, old, next time.Time, requestID, to string) {
	actor := by.Name
	if actor == "" {
		actor = "system"
	}
	ev := audit.NewAppEvent(typ, actor)
	ev.Outcome = audit.OutcomeSuccess
	ev.Target = account
	ev.Subject = group
	ev.Details = map[string]any{
		"Group": group, "Role": by.Role, "OldExpires": epochOrZero(old), "NewExpires": epochOrZero(next),
	}
	if requestID != "" {
		ev.Details["RequestID"] = requestID
	}
	if to != "" {
		ev.Details["To"] = to
	}
	h.recordApp(ctx, ev)
	h.logger.Info(logging.DestinationSecurity, "Access group membership changed",
		"event", typ, "group", group, "account", account, "actor", actor, "role", by.Role,
		"old_expires", epochOrZero(old), "new_expires", epochOrZero(next))
}

func (h *Handler) auditAccessRefused(ctx context.Context, by accessActor, typ, group, account string, why error) {
	actor := by.Name
	if actor == "" {
		actor = "system"
	}
	ev := audit.NewAppEvent(typ, actor)
	ev.Outcome = audit.OutcomeDenied
	ev.Target = account
	ev.Subject = group
	ev.Reason = why.Error()
	ev.Details = map[string]any{"Group": group, "Role": by.Role}
	h.recordApp(ctx, ev)
}

// writeProvisionalExpires records the provisional expiry on the owner
// record, for condor_qusers and SCIM readers, or removes it for zero.
// Informational: a failure is logged, never fatal.
func (h *Handler) writeProvisionalExpires(ctx context.Context, account string, expires time.Time) {
	records := h.placementRecords()
	if records == nil {
		return
	}
	var v any
	if !expires.IsZero() {
		v = expires.Unix()
	}
	rctx := htcondor.WithDaemonCredential(ctx, "access groups: provisional expiry on the owner record")
	if _, err := records.EditUserRecord(rctx, htcondor.UserRecordOwner, account,
		htcondor.UserRecordAttrs{recattrs.ProvisionalExpires: v}); err != nil {
		var uerr *htcondor.UserRecordError
		if !errors.As(err, &uerr) || uerr.Code != htcondor.UserRecordErrNotFound {
			h.logger.Warn(logging.DestinationHTTP, "Could not record the provisional expiry on the owner record",
				"account", account, "error", err)
		}
	}
}

// reconcileAccessRecord does the owner-record write a membership owes: a
// disable at expiry, or a re-enable of a record this server disabled. A
// write the schedd does not take is left owed, for the next sweep.
func (h *Handler) reconcileAccessRecord(ctx context.Context, group, account string) {
	records := h.placementRecords()
	m, err := h.accessMembership(ctx, group, account)
	if records == nil || err != nil || m == nil {
		return
	}
	rctx := htcondor.WithDaemonCredential(ctx, "access groups: owner record at expiry or renewal")
	var next string
	switch m.RecordState {
	case recordDisable:
		// Only a record that is enabled now: one an administrator
		// disabled keeps its own reason, and is never marked ours.
		off := false
		res, err := records.UpdateUserRecordIf(rctx, htcondor.UserRecordOwner, account,
			"!(TARGET.Enabled =?= false || TARGET.Enabled =?= 0)", &off, htcondor.UserRecordAttrs{
				"DisableReason":              provisionalDisableReason,
				recattrs.ProvisionalDisabled: true,
			})
		switch {
		case err != nil:
			h.logger.Warn(logging.DestinationHTTP, "Could not disable an expired account's record; will retry",
				"account", account, "error", err)
			return
		case res.NumAds == 0:
			next = recordNothing
		default:
			h.logger.Info(logging.DestinationSecurity, "Disabled the owner record of an account whose provisional access expired",
				"account", account)
			done, err := h.db.ExecContext(ctx, `UPDATE access_memberships SET record_state = ?
				WHERE group_name = ? AND account = ? AND record_state = ? AND state != ?`,
				recordDisabled, group, account, recordDisable, accessActive)
			if err != nil {
				return
			}
			if n, _ := done.RowsAffected(); n > 0 {
				return
			}
			// Renewed or promoted while the disable was on its way: the
			// disable is undone, now or at the next sweep.
			cur, err := h.accessMembership(ctx, group, account)
			if err != nil || cur == nil || (!cur.current(h.access.clock()) && cur.State != accessPromoted) {
				return
			}
			if _, err := h.db.ExecContext(ctx, `UPDATE access_memberships SET record_state = ?
				WHERE group_name = ? AND account = ? AND record_state = ?`, recordEnable, group, account, cur.RecordState); err == nil {
				h.reconcileAccessRecord(ctx, group, account)
			}
			return
		}
	case recordEnable:
		// Only a record still carrying the sweeper's marker and reason;
		// see provisionalDisabledByUs for the one disable this cannot
		// see.
		on := true
		if _, err := records.UpdateUserRecordIf(rctx, htcondor.UserRecordOwner, account,
			provisionalDisabledByUs, &on,
			htcondor.UserRecordAttrs{recattrs.ProvisionalDisabled: nil}); err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Could not re-enable a renewed account's record; will retry",
				"account", account, "error", err)
			return
		}
		next = recordNothing
	default:
		return
	}
	_, _ = h.db.ExecContext(ctx, `UPDATE access_memberships SET record_state = ? WHERE group_name = ? AND account = ? AND record_state = ?`,
		next, group, account, m.RecordState)
}

// runAccessSweeper expires memberships and settles owner records every
// accessSweepEvery until ctx ends.
func (h *Handler) runAccessSweeper(ctx context.Context) {
	ticker := time.NewTicker(accessSweepEvery)
	defer ticker.Stop()
	for {
		h.sweepAccess(ctx)
		h.retryRetirements(ctx)
		h.sweepProjectMembers(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// sweepAccess is one pass: memberships past their expiry are marked
// expired (the provisional one owing a disable of the owner record), the
// sessions that rested on them end, and owed record writes are retried.
func (h *Handler) sweepAccess(ctx context.Context) {
	if !h.access.enabled || h.db == nil {
		return
	}
	now := h.access.clock()
	expired, err := h.queryAccessMemberships(ctx, `state = ? AND expires_at > 0 AND expires_at <= ?`, accessActive, now.Unix())
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Access sweep could not read memberships", "error", err)
		return
	}
	for _, m := range expired {
		recordState := m.RecordState
		if strings.EqualFold(m.Group, h.access.provisionalGroup) {
			recordState = recordDisable
		}
		res, err := h.db.ExecContext(ctx, `UPDATE access_memberships SET state = ?, ended_at = ?, record_state = ?
			WHERE group_name = ? AND account = ? AND state = ? AND expires_at = ?`,
			accessExpired, now.Unix(), recordState, m.Group, m.Account, accessActive, epochOrZero(m.ExpiresAt))
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // extended meanwhile
		}
		h.auditAccess(ctx, accessActor{Role: "system"}, audit.AppAccessExpire, m.Group, m.Account, m.ExpiresAt, time.Time{}, m.RequestID, "")
		h.endAccessSessions(ctx, m.Account, "access_expired")
	}
	owed, err := h.queryAccessMemberships(ctx, `record_state IN (?, ?)`, recordDisable, recordEnable)
	if err != nil {
		return
	}
	for _, m := range owed {
		h.reconcileAccessRecord(ctx, m.Group, m.Account)
	}
}

// accessGroupsHeldForAccess is the database access groups among held that
// an access setting names: the ones a sign-in's access rests on when its
// site groups are not enough.
func accessGroupsNamed(required *principalSet, held []string) []string {
	if required == nil {
		return nil
	}
	var out []string
	for _, r := range required.groups.list() {
		if !isAccessGroupName(r) {
			continue
		}
		for _, g := range held {
			if strings.EqualFold(r, g) && !slices.Contains(out, g) {
				out = append(out, g)
			}
		}
	}
	return out
}

// sessionAccessHolds re-checks a session at every lookup. A session whose
// account's provisional access has ended ends. So does one whose sign-in
// passed the web interface's access check through database access groups,
// once the account no longer passes -- its membership expired or was
// revoked, and its site groups do not admit it. A re-check that cannot
// read the database refuses the request and leaves the session be.
func (h *Handler) sessionAccessHolds(ctx context.Context, sessionID string, sd *SessionData) bool {
	account := sd.Username
	if account == "" && sd.Placement != nil {
		account = sd.Placement.Account
	}
	reason := ""
	_, provisionalEnded, err := h.provisionalRead(ctx, account)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not re-check a session's provisional access; refusing the request, keeping the session",
			"account", account, "session_key", sessionLogID(sessionID), "error", err)
		return false
	}
	if provisionalEnded {
		reason = "provisional_ended"
	} else if len(sd.AccessGroups) > 0 && !sd.IsPlacementOnly() && h.validateWebUIAccess(sd.Username, sd.Groups) != nil {
		reason = "access_ended"
	}
	if reason == "" {
		return true
	}
	h.sessionStore.Delete(sessionID)
	h.logger.Info(logging.DestinationSecurity, "Ended a session whose access group membership ended",
		"account", account, "access_groups", sd.AccessGroups, "reason", reason, "session_key", sessionLogID(sessionID))
	ended := audit.NewAppEvent(audit.AppSessionEnded, account)
	ended.Outcome = audit.OutcomeSuccess
	ended.Reason = reason
	ended.Target = account
	h.recordApp(ctx, ended)
	return false
}

// accessLeadWarning marks the leads file parser's warning for a %access:
// group.
const accessLeadWarning = "is a database access group, which never makes anyone a lead"

// accessEntries is the entries of a group list that are in the access:
// namespace.
func accessEntries(raw string) []string {
	var out []string
	for _, g := range parseGroupList(raw) {
		if isAccessGroupName(g) {
			out = append(out, g)
		}
	}
	return out
}

// refuseAccessEntries refuses, at reconfigure, a value of a setting other
// than the two access settings when it names a database access group: the
// running value is kept and the refusal logged. It reports whether it
// refused.
func (h *Handler) refuseAccessEntries(knob, raw string) bool {
	bad := accessEntries(raw)
	if len(bad) == 0 {
		return false
	}
	h.logger.Error(logging.DestinationSecurity,
		"Reconfigure refused: database access groups (access:) only admit to the web interface and MCP; keeping the running value",
		"setting", knob, "entries", bad)
	return true
}

// checkAccessGroupSettings refuses a configuration that names a database
// access group anywhere but the two access settings: an access: entry in
// the administrator, superuser, anyuser, project-lead, MCP read and write,
// app-only, site agent or job IDTOKEN settings -- where it would match
// nobody, or grant more than access -- or a %access: group in the leads
// file. It also checks the provisional settings.
func checkAccessGroupSettings(cfg HandlerConfig) error {
	for knob, raw := range map[string]string{
		knobs.WebUIAdminGroup.Name():    cfg.WebUIAdminGroup,
		knobs.SuperuserGroup.Name():     cfg.SuperuserGroup,
		knobs.AnyUserReadGroups.Name():  cfg.AnyUserReadGroups,
		knobs.AnyUserWriteGroups.Name(): cfg.AnyUserWriteGroups,
		knobs.ProjectLeadsGroup.Name():  cfg.ProjectLeadsGroup,
		knobs.MCPReadGroups.Name():      cfg.MCPReadGroups,
		knobs.MCPWriteGroups.Name():     cfg.MCPWriteGroups,
		knobs.WebUIAppOnlyGroup.Name():  cfg.WebUIAppOnlyGroup,
		knobs.SiteAgentGroups.Name():    cfg.SiteAgent.Groups,
		knobs.JobIDTokenGroups.Name():   cfg.JobIDTokenGroups,
	} {
		if bad := accessEntries(raw); len(bad) > 0 {
			return fmt.Errorf("%s names %s: database access groups (access:) only admit to the web interface and MCP, "+
				"and may appear only in %s and %s", knob, strings.Join(bad, ", "),
				knobs.WebUIAccessGroups.Name(), knobs.MCPAccessGroups.Name())
		}
	}
	if path := strings.TrimSpace(cfg.ProjectLeadsFile); path != "" {
		// The parser skips such a group with a warning, so a re-read
		// never honors one; at startup it refuses to start.
		if _, warnings, err := readProjectLeadsFile(path); err == nil {
			for _, w := range warnings {
				if strings.Contains(w, accessLeadWarning) {
					return fmt.Errorf("%s (%s): %s", knobs.ProjectLeadsFile.Name(), path, w)
				}
			}
		}
	}
	if g := cfg.ProvisionalGroup; g != "" && !accessNameRE.MatchString(g) {
		return fmt.Errorf("%s %q: %w", knobs.ProvisionalGroup.Name(), g, errAccessBadName)
	}
	def, maxDur := cfg.ProvisionalDefaultDuration, cfg.ProvisionalMaxDuration
	if def == 0 {
		def = DefaultProvisionalDuration
	}
	if maxDur == 0 {
		maxDur = DefaultProvisionalMaxDuration
	}
	if def > maxDur {
		return fmt.Errorf("%s (%s) is longer than %s (%s)", knobs.ProvisionalDefaultDuration.Name(),
			formatDays(def), knobs.ProvisionalMaxDuration.Name(), formatDays(maxDur))
	}
	return nil
}

// configureAccessGroups fills the access group state from the handler
// configuration.
func (h *Handler) configureAccessGroups(cfg HandlerConfig) {
	h.access.enabled = slices.Contains(cfg.IdentityGroupSources, groupSourceDB)
	h.access.provisionalGroup = cfg.ProvisionalGroup
	if h.access.provisionalGroup == "" {
		h.access.provisionalGroup = DefaultProvisionalGroup
	}
	h.access.defaultDuration = cfg.ProvisionalDefaultDuration
	if h.access.defaultDuration <= 0 {
		h.access.defaultDuration = DefaultProvisionalDuration
	}
	h.access.maxDuration = cfg.ProvisionalMaxDuration
	if h.access.maxDuration <= 0 {
		h.access.maxDuration = DefaultProvisionalMaxDuration
	}
	if !h.access.enabled {
		for knob, raw := range map[string]string{
			knobs.WebUIAccessGroups.Name(): cfg.WebUIAccessGroups,
			knobs.MCPAccessGroups.Name():   cfg.MCPAccessGroups,
		} {
			if bad := accessEntries(raw); len(bad) > 0 {
				h.logger.Warn(logging.DestinationHTTP,
					"An access group setting names database access groups, but HTTP_API_GROUP_SOURCE does not list db; they match nobody",
					"setting", knob, "entries", bad)
			}
		}
	}
}

// localGroupSources is specs without the db source, which the local
// resolver does not read.
func localGroupSources(specs []string) []string {
	return slices.DeleteFunc(slices.Clone(specs), func(s string) bool { return s == groupSourceDB })
}

// AuthMeAccess is one database access group membership, as /auth/me shows
// it to its holder.
type AuthMeAccess struct {
	Group       string     `json:"group"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Provisional bool       `json:"provisional,omitempty"`
}

// authMeAccess is the memberships account holds now, for /auth/me.
func (h *Handler) authMeAccess(ctx context.Context, account string) []AuthMeAccess {
	if !h.access.enabled || account == "" {
		return nil
	}
	ms, err := h.accessMembershipsOf(ctx, h.accessAccount(account))
	if err != nil {
		return nil
	}
	now := h.access.clock()
	var out []AuthMeAccess
	for i := range ms {
		if !ms[i].current(now) {
			continue
		}
		a := AuthMeAccess{Group: ms[i].Group, Provisional: strings.EqualFold(ms[i].Group, h.access.provisionalGroup)}
		if !ms[i].ExpiresAt.IsZero() {
			t := ms[i].ExpiresAt
			a.ExpiresAt = &t
		}
		out = append(out, a)
	}
	return out
}
