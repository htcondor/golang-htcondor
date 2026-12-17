package httpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Projects on the schedd's project records (HTTP_API_ACCOUNT_DIRECTORY =
// records).
//
// The schedd keeps no membership; what it holds is the record:
// _htc_Members (full User values), _htc_Description, Enabled and
// DisableReason, and _htc_MembersVersion for compare-and-set. Membership is
// enforced where placementd enforces it: when a token naming the project is
// minted (userrec_identity_map.go).
//
// What only this server uses lives in its database (project_members): per
// member, role ("member" or "lead"), expiry, and who added them when. A
// member in _htc_Members with no row is a plain member with no expiry; a
// row whose member is no longer in _htc_Members is removed by the sweeper,
// which also removes expired members from _htc_Members.
//
// Leads appointed here are the third lead source (db), next to the leads
// file and the group pattern; a session leads the union of all three. What
// a lead may do with membership, for their own projects only, is in
// projectAction; the never-list (no administrator powers, no access group
// but provisional, no promotion, no account choice, no record disable) is
// enforced by the handlers offering leads nothing else.

const (
	projectRoleMember = "member"
	projectRoleLead   = "lead"
	// DefaultProjectMemberMaxDuration was
	// HTTP_API_PROJECT_MEMBER_MAX_DURATION's default.
	//
	// Deprecated: unset, HTTP_API_PROJECT_MEMBER_MAX_DURATION follows
	// HTTP_API_PROVISIONAL_MAX_DURATION (DefaultProvisionalMaxDuration
	// by default). Nothing reads this value.
	DefaultProjectMemberMaxDuration = 365 * 24 * time.Hour
)

var (
	errNotProjectUser = errors.New("the account has no owner record on this access point")
	errBadProjectName = errors.New("a project name is " + projectNameRule + ", not starting with '.'")
)

// projectMember is a member as the pages show it.
type projectMember struct {
	Account   string     `json:"account"`
	Role      string     `json:"role"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	AddedBy   string     `json:"added_by,omitempty"`
	AddedAt   *time.Time `json:"added_at,omitempty"`
	// AccountState is the member's owner record: "enabled", "disabled" or
	// "missing"; ProvisionalExpires is set while their access is
	// provisional.
	AccountState       string     `json:"account_state,omitempty"`
	ProvisionalExpires *time.Time `json:"provisional_expires,omitempty"`
	// Listed is false for a lead appointed here who is not in the
	// record's _htc_Members.
	Listed bool `json:"listed"`
}

// projectMeta is one project_members row.
type projectMeta struct {
	Project, Account, Role, AddedBy string
	ExpiresAt, AddedAt              time.Time
}

func (h *Handler) projectMeta(ctx context.Context, where string, args ...any) ([]projectMeta, error) {
	if h.db == nil {
		return nil, nil
	}
	rows, err := h.db.QueryContext(ctx, `SELECT project, account, role, expires_at, added_by, added_at FROM project_members WHERE `+ //nolint:gosec // G202: where is one of this file's constant clauses
		where+` ORDER BY project, account`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []projectMeta
	for rows.Next() {
		var m projectMeta
		var exp, added int64
		if err := rows.Scan(&m.Project, &m.Account, &m.Role, &exp, &m.AddedBy, &added); err != nil {
			return nil, err
		}
		m.ExpiresAt, m.AddedAt = timeOrZero(exp), timeOrZero(added)
		out = append(out, m)
	}
	return out, rows.Err()
}

// projectsDirectoryOn reports whether projects are managed on the records.
func (h *Handler) projectsDirectoryOn() bool {
	return h.multi == nil && h.accountDirectory == AccountDirectoryRecords && h.placementRecords() != nil
}

// dbLedProjects is the projects username was appointed lead of here, with
// that appointment current.
func (h *Handler) dbLedProjects(username string) []string {
	if h.db == nil || username == "" {
		return nil
	}
	ms, err := h.projectMeta(context.Background(), `account = ? AND role = ? AND (expires_at = 0 OR expires_at > ?)`,
		h.accessAccount(username), projectRoleLead, h.access.clock().Unix())
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.Project)
	}
	return out
}

// expiredProjectMember reports whether account's membership of project has
// an expiry that has passed. A token never names such a project, whether
// or not the sweeper has removed the member yet.
func (h *Handler) expiredProjectMember(ctx context.Context, project, account string) bool {
	if h.db == nil {
		return false
	}
	var exp int64
	err := h.db.QueryRowContext(ctx, `SELECT expires_at FROM project_members WHERE project = ? AND account = ?`,
		project, account).Scan(&exp)
	return err == nil && exp > 0 && exp <= h.access.clock().Unix()
}

// projectRecord reads project's record, or nil.
func (h *Handler) projectRecord(ctx context.Context, project string) (*htcondor.UserRecord, error) {
	records := h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	recs, err := records.QueryProjectRecords(htcondor.WithDaemonCredential(ctx, "projects: record"),
		&htcondor.UserRecordQueryOptions{Constraint: "Name == " + htcondor.QuoteClassAdString(project)})
	if err != nil {
		return nil, err
	}
	// The schedd keeps project names regardless of case.
	for i := range recs {
		if strings.EqualFold(recordString(recs[i], "Name"), project) {
			return &recs[i], nil
		}
	}
	return nil, nil
}

// validNewProjectName is the rule for a project on the records: one
// created here, and one an access request, an approval or an account edit
// names. Letters, digits, '_', '-' and '.', at most 64, not starting with
// '.'. The placementd's rule (sanitizePlacementProject) without the '.'.
// No ':' -- every access group's name has one -- so a project can never be
// named like one.
func validNewProjectName(name string) bool {
	if name == "" || name[0] == '.' || utf8.RuneCountInString(name) > projectNameMaxLen {
		return false
	}
	for _, r := range name {
		if r != '-' && r != '.' && !pythonIsWord(r) {
			return false
		}
	}
	return true
}

// projectNameMaxLen is the longest project name, in characters.
const projectNameMaxLen = 64

// projectNameRule describes validNewProjectName in a refusal.
const projectNameRule = "letters, digits, _, - and ., at most 64"

// addMember adds account to project (record and metadata). by and role
// are recorded; expires zero is none. creator is the creatorStamp a
// project record created on the way is stamped with.
func (h *Handler) addMember(ctx context.Context, project, account, role string, expires time.Time, by, creator string) error {
	if rec, err := h.ownerRecord(ctx, account); err != nil {
		return err
	} else if rec == nil {
		return errNotProjectUser
	}
	if role == "" {
		role = projectRoleMember
	}
	if err := h.addProjectMember(ctx, project, account, creator); err != nil {
		return err
	}
	return h.setMemberMeta(ctx, project, account, role, expires, by)
}

func (h *Handler) setMemberMeta(ctx context.Context, project, account, role string, expires time.Time, by string) error {
	_, err := h.db.ExecContext(ctx, `INSERT INTO project_members (project, account, role, expires_at, added_by, added_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(project, account) DO UPDATE SET role = excluded.role,
		expires_at = excluded.expires_at`,
		project, account, role, epochOrZero(expires), by, h.access.clock().Unix())
	return err
}

// removeMember takes account out of project (record and metadata).
func (h *Handler) removeMember(ctx context.Context, project, account string) error {
	err := h.editProjectMembers(ctx, project, "", func(members []string) ([]string, bool) {
		if !slices.Contains(members, account) {
			return members, false
		}
		return slices.DeleteFunc(slices.Clone(members), func(m string) bool { return m == account }), true
	})
	if err != nil {
		return err
	}
	_, err = h.db.ExecContext(ctx, `DELETE FROM project_members WHERE project = ? AND account = ?`, project, account)
	return err
}

// sweepProjectMembers removes expired members from their projects'
// _htc_Members, and drops metadata rows for members no record lists.
func (h *Handler) sweepProjectMembers(ctx context.Context) {
	if !h.projectsDirectoryOn() || h.db == nil {
		return
	}
	now := h.access.clock().Unix()
	expired, err := h.projectMeta(ctx, `expires_at > 0 AND expires_at <= ?`, now)
	if err != nil {
		return
	}
	for _, m := range expired {
		if err := h.removeMember(ctx, m.Project, m.Account); err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Could not remove an expired project member; will retry",
				"project", m.Project, "account", m.Account, "error", err)
			continue
		}
		h.logger.Info(logging.DestinationSecurity, "Removed an expired project member", "project", m.Project, "account", m.Account)
		ev := audit.NewAppEvent(audit.AppProjectMember, "system")
		ev.Outcome = audit.OutcomeSuccess
		ev.Target = m.Account
		ev.Subject = m.Project
		ev.Reason = "expired"
		ev.Details = map[string]any{"Project": m.Project, "Op": "expire", "Role": "system", "OldExpires": m.ExpiresAt.Unix()}
		h.recordApp(ctx, ev)
	}
	// Rows for members a record no longer lists: removed by hand or by a
	// SCIM client. A lead appointed here need not be listed.
	rows, err := h.projectMeta(ctx, `role = ?`, projectRoleMember)
	if err != nil {
		return
	}
	byProject := map[string][]projectMeta{}
	for _, m := range rows {
		byProject[m.Project] = append(byProject[m.Project], m)
	}
	for project, ms := range byProject {
		rec, err := h.projectRecord(ctx, project)
		if err != nil {
			continue
		}
		var listed []string
		if rec != nil {
			listed = recattrs.MembersOf(rec.Ad)
		}
		for _, m := range ms {
			if !slices.Contains(listed, m.Account) {
				_, _ = h.db.ExecContext(ctx, `DELETE FROM project_members WHERE project = ? AND account = ? AND role = ?`,
					m.Project, m.Account, projectRoleMember)
			}
		}
	}
}

// projectView is a project as the pages show it.
type projectView struct {
	Name          string   `json:"name"`
	Description   string   `json:"description,omitempty"`
	Enabled       bool     `json:"enabled"`
	DisableReason string   `json:"disable_reason,omitempty"`
	Members       int      `json:"members"`
	Leads         []string `json:"leads"`
	Running       int64    `json:"running"`
	Idle          int64    `json:"idle"`
	Held          int64    `json:"held"`
	Expiring      int      `json:"expiring"`
	// PendingRequests is how many pending access requests name the
	// project, on the rows whose requests the caller may approve.
	PendingRequests int `json:"pending_requests,omitempty"`
	// Usage is the schedd's recent usage counters for the project, when
	// it publishes any.
	Usage      *projectUsage   `json:"usage,omitempty"`
	MemberList []projectMember `json:"member_list,omitempty"`
	// CreatedAt and CreatedBy are the record's creation metadata, when
	// htcondor-api created it.
	CreatedAt *time.Time `json:"created_at,omitempty"`
	CreatedBy string     `json:"created_by,omitempty"`
	// InvalidName flags a record a job created with a name in the
	// access: namespace, which no page or SCIM client could have made: it
	// is shown so an administrator can disable or delete it, and grants
	// nothing.
	InvalidName bool `json:"invalid_name,omitempty"`
	// Role is the caller's: "admin", "lead" or "member".
	Role string `json:"role"`
}

func projectViewOf(rec *htcondor.UserRecord) projectView {
	v := projectView{Name: recordString(*rec, "Name"), Enabled: !rec.IsDisabled(), Leads: []string{}}
	v.Description, _ = rec.Ad.EvaluateAttrString(recattrs.Description)
	if !v.Enabled {
		v.DisableReason = rec.DisableReason
	}
	v.Members = len(recattrs.MembersOf(rec.Ad))
	v.Running, _ = rec.Ad.EvaluateAttrInt("NumRunning")
	v.Idle, _ = rec.Ad.EvaluateAttrInt("NumIdle")
	v.Held, _ = rec.Ad.EvaluateAttrInt("NumHeld")
	v.Usage = projectUsageOf(rec.Ad)
	v.InvalidName = isAccessGroupName(v.Name)
	if at, by := recattrs.Created(rec.Ad); !at.IsZero() || by != "" {
		v.CreatedBy = by
		if !at.IsZero() {
			v.CreatedAt = &at
		}
	}
	return v
}

// projectUsage sums the schedd's per-project usage counters
// (schedd_daily_usage_stats, published with the "Jobs" tag). Each counter
// is two lists, newest first: Hourly<counter> holds the last day in
// HourlyStatsUnitSize buckets (4 hours), Daily<counter> the completed
// days before it (up to 10). The schedd leaves both out for a counter
// that has never been non-zero.
type projectUsage struct {
	// LastDay sums the Hourly lists.
	LastDay usageCounts `json:"last_day"`
	// Days is how many completed days PastDays covers.
	Days     int         `json:"days"`
	PastDays usageCounts `json:"past_days"`
}

type usageCounts struct {
	// SlotSeconds is the time the project's jobs held slots.
	SlotSeconds   int64 `json:"slot_seconds"`
	Launched      int64 `json:"launched"`
	FailedToStart int64 `json:"failed_to_start"`
	Requeued      int64 `json:"requeued"`
	Held          int64 `json:"held"`
}

// projectUsageCounters maps each counter's published name, after the
// Hourly/Daily prefix, to where it is summed.
var projectUsageCounters = []struct {
	attr string
	into func(*usageCounts) *int64
}{
	{"JobsSlotTime", func(c *usageCounts) *int64 { return &c.SlotSeconds }},
	{"JobsLaunched", func(c *usageCounts) *int64 { return &c.Launched }},
	{"JobsFailedToStart", func(c *usageCounts) *int64 { return &c.FailedToStart }},
	{"JobsRequeued", func(c *usageCounts) *int64 { return &c.Requeued }},
	{"JobsHeld", func(c *usageCounts) *int64 { return &c.Held }},
}

// projectUsageOf reads ad's usage counters, or nil when it carries none.
func projectUsageOf(ad *classad.ClassAd) *projectUsage {
	if ad == nil {
		return nil
	}
	var u projectUsage
	found := false
	for _, c := range projectUsageCounters {
		if sum, _, ok := sumNumberList(ad, "Hourly"+c.attr); ok {
			*c.into(&u.LastDay) = sum
			found = true
		}
		if sum, n, ok := sumNumberList(ad, "Daily"+c.attr); ok {
			*c.into(&u.PastDays) = sum
			u.Days = max(u.Days, n)
			found = true
		}
	}
	if !found {
		return nil
	}
	return &u
}

// sumNumberList sums attr's list of numbers, rounding each, and says how
// many it held; ok is false when attr is not a list.
func sumNumberList(ad *classad.ClassAd, attr string) (sum int64, n int, ok bool) {
	if _, present := ad.Lookup(attr); !present {
		return 0, 0, false
	}
	v := ad.EvaluateAttr(attr)
	if !v.IsList() {
		return 0, 0, false
	}
	items, err := v.ListValue()
	if err != nil {
		return 0, 0, false
	}
	for _, item := range items {
		if f, err := item.NumberValue(); err == nil {
			sum += int64(math.Round(f))
		}
	}
	return sum, len(items), true
}

// projectLeadsOf is project's leads from every source, for display: the db
// leads and the file's named users. Group-sourced leads are not listed by
// name.
func (h *Handler) projectDBLeads(ctx context.Context, project string) []string {
	ms, err := h.projectMeta(ctx, `project = ? AND role = ? AND (expires_at = 0 OR expires_at > ?)`,
		project, projectRoleLead, h.access.clock().Unix())
	if err != nil {
		return nil
	}
	out := []string{}
	for _, m := range ms {
		out = append(out, m.Account)
	}
	return out
}

// memberList is project's members with their metadata and account state.
func (h *Handler) memberList(ctx context.Context, rec *htcondor.UserRecord) []projectMember {
	project := recordString(*rec, "Name")
	meta, _ := h.projectMeta(ctx, `project = ?`, project)
	byAccount := map[string]projectMeta{}
	for _, m := range meta {
		byAccount[m.Account] = m
	}
	listed := recattrs.MembersOf(rec.Ad)
	accounts := slices.Clone(listed)
	for _, m := range meta {
		if !slices.Contains(accounts, m.Account) && m.Role == projectRoleLead {
			accounts = append(accounts, m.Account)
		}
	}
	sort.Strings(accounts)
	states := h.accountStates(ctx, accounts)
	out := make([]projectMember, 0, len(accounts))
	for _, a := range accounts {
		pm := projectMember{Account: a, Role: projectRoleMember, Listed: slices.Contains(listed, a), AccountState: states[a]}
		if m, ok := byAccount[a]; ok {
			pm.Role, pm.AddedBy = m.Role, m.AddedBy
			if !m.ExpiresAt.IsZero() {
				t := m.ExpiresAt
				pm.ExpiresAt = &t
			}
			if !m.AddedAt.IsZero() {
				t := m.AddedAt
				pm.AddedAt = &t
			}
		}
		if exp, _ := h.provisionalStanding(ctx, a); !exp.IsZero() {
			pm.ProvisionalExpires = &exp
		}
		out = append(out, pm)
	}
	return out
}

// accountStates is each account's owner record state.
func (h *Handler) accountStates(ctx context.Context, accounts []string) map[string]string {
	out := map[string]string{}
	if len(accounts) == 0 {
		return out
	}
	clauses := make([]string, 0, len(accounts))
	for _, a := range accounts {
		out[a] = "missing"
		clauses = append(clauses, "User == "+htcondor.QuoteClassAdString(a))
	}
	recs, err := h.placementRecords().QueryUserRecords(htcondor.WithDaemonCredential(ctx, "projects: member states"),
		&htcondor.UserRecordQueryOptions{Constraint: strings.Join(clauses, " || "), Projection: []string{"User", "Enabled"}})
	if err != nil {
		for a := range out {
			out[a] = ""
		}
		return out
	}
	for i := range recs {
		u := recordString(recs[i], "User")
		if _, want := out[u]; !want {
			continue
		}
		if recs[i].IsDisabled() {
			out[u] = "disabled"
		} else {
			out[u] = "enabled"
		}
	}
	return out
}

// auditProject records a project change.
func (h *Handler) auditProject(ctx context.Context, actor accessActor, typ, project, target, op string, details map[string]any, outcome, reason string) {
	name := actor.Name
	if name == "" {
		name = "system"
	}
	ev := audit.NewAppEvent(typ, name)
	ev.Outcome = outcome
	ev.Target = target
	ev.Subject = project
	ev.Reason = reason
	if details == nil {
		details = map[string]any{}
	}
	details["Project"] = project
	details["Op"] = op
	details["Role"] = actor.Role
	ev.Details = details
	h.recordApp(ctx, ev)
}

// projectMemberExpiryOK checks a member expiry a lead sets: in the future
// and at most HTTP_API_PROJECT_MEMBER_MAX_DURATION ahead. Zero (none) is
// for administrators only.
func (h *Handler) projectMemberExpiryOK(expires time.Time, lead bool) error {
	now := h.access.clock()
	if !expires.IsZero() && !expires.After(now) {
		return errAccessPast
	}
	if lead {
		if expires.IsZero() {
			return fmt.Errorf("a lead sets an expiry, at most %s ahead (HTTP_API_PROJECT_MEMBER_MAX_DURATION)", formatDays(h.projectMemberMax))
		}
		if expires.After(now.Add(h.projectMemberMax)) {
			return fmt.Errorf("a lead may set an expiry at most %s ahead (HTTP_API_PROJECT_MEMBER_MAX_DURATION)", formatDays(h.projectMemberMax))
		}
	}
	return nil
}
