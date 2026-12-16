package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Editing an existing account on the records, admin-gated:
//
//	GET  /api/v1/admin/users/{account}/edit   its Unix account, projects, sign-in identities and expiration
//	POST /api/v1/admin/users/{account}/edit   add or remove project memberships, set the default project,
//	                                          remove sign-in identities, set or clear the expiration
//
// Memberships are the projects' _htc_Members, changed by compare-and-set
// (editProjectMembers); the default project is the owner record's
// _htc_DefaultProject, and the sign-in identities its
// _htc_SignInIdentities. The expiration is the account's provisional
// access (access_groups.go): setting one grants or moves it, clearing it
// leaves the account enabled. Each change is audited.
//
// The Unix account (OsUser) is shown, not changed.

const accountEditAction = "edit"

// accountEditView is an account as the edit panel shows it.
type accountEditView struct {
	Account        string `json:"account"`
	Enabled        bool   `json:"enabled"`
	OsUser         string `json:"os_user,omitempty"`
	Generic        bool   `json:"generic,omitempty"`
	DefaultProject string `json:"default_project,omitempty"`
	// Projects are the projects whose members include the account.
	Projects []string `json:"projects"`
	// AvailableProjects are all the projects on the records.
	AvailableProjects []string `json:"available_projects"`
	// Identities are the sign-in identities the record lists.
	Identities []string `json:"identities"`
	// ExpiresAt is when the account expires and is disabled; absent when
	// it does not, or Expired is set: it has, or its provisional access was
	// revoked.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Expired   bool       `json:"expired,omitempty"`
	// MaxExpiresAt is the latest expiration that may be set now; absent
	// when this server sets none (HTTP_API_GROUP_SOURCE does not list db).
	MaxExpiresAt *time.Time `json:"max_expires_at,omitempty"`
	// Protected says why the account may not be edited, when it may not.
	Protected string `json:"protected,omitempty"`
}

// accountEditBody is a POST's changes. A project in neither list is left
// as it is; default_project absent leaves it, "" clears it.
type accountEditBody struct {
	AddProjects    []string `json:"add_projects,omitempty"`
	RemoveProjects []string `json:"remove_projects,omitempty"`
	DefaultProject *string  `json:"default_project,omitempty"`
	// RemoveIdentities are sign-in identities to take off the record.
	// One it does not list is no change.
	RemoveIdentities []string `json:"remove_identities,omitempty"`
	// ExpiresAt sets when the account expires, RFC 3339. Absent leaves it,
	// "" clears it and leaves the account enabled.
	ExpiresAt *string `json:"expires_at,omitempty"`
}

func (s *Handler) handleAccountEdit(w http.ResponseWriter, r *http.Request, account string) {
	if s.accountDirectory != AccountDirectoryRecords || s.placementRecords() == nil {
		s.writeError(w, http.StatusNotImplemented, "Accounts are edited on the records (HTTP_API_ACCOUNT_DIRECTORY = records).")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx := r.Context()
	protected := s.accountProtected(ctx, account)
	if protected != "" && r.Method == http.MethodPost {
		s.writeError(w, http.StatusBadRequest, capitalize(protected)+".")
		return
	}
	rec, err := s.ownerRecord(ctx, account)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the owner record: %v", err))
		return
	}
	if rec == nil || recattrs.Deleted(rec.Ad) {
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("No record for %s.", account))
		return
	}
	projects, err := s.projectIndex(ctx)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the project records: %v", err))
		return
	}
	if r.Method == http.MethodGet {
		v := s.accountEditViewOf(ctx, account, rec, projects)
		v.Protected = protected
		s.writeJSON(w, http.StatusOK, v)
		return
	}

	var body accountEditBody
	setBodyLimit(w, r, 1<<14)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	plan, msg := planAccountEdit(account, rec, projects, body)
	if msg != "" {
		s.writeError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := s.planAccountExpiry(ctx, account, body.ExpiresAt, &plan); msg != "" {
		s.writeError(w, http.StatusBadRequest, msg)
		return
	}
	admin := s.sessionAdmin(r)
	if err := s.applyAccountEdit(r, admin, account, plan); err != nil {
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if plan.changed() {
		s.logger.Info(logging.DestinationSecurity, "Account edited",
			"admin", admin, "account", account, "added", plan.add, "removed", plan.remove,
			"default_project", plan.defaultProject, "default_changed", plan.setDefault,
			"identities_removed", plan.removeIdentities,
			"expires", epochOrZero(plan.expires), "expiration_cleared", plan.clearExpiry)
	}
	// The view after the change, read again.
	if rec, err = s.ownerRecord(ctx, account); err != nil || rec == nil {
		s.writeError(w, http.StatusBadGateway, "The account was changed, but could not be read again.")
		return
	}
	if projects, err = s.projectIndex(ctx); err != nil {
		s.writeError(w, http.StatusBadGateway, "The account was changed, but its projects could not be read again.")
		return
	}
	s.writeJSON(w, http.StatusOK, s.accountEditViewOf(ctx, account, rec, projects))
}

// projectEntry is one project record: its name as the schedd keeps it and
// its members.
type projectEntry struct {
	name    string
	members []string
}

// projectIndex is every project record, keyed by lowercased name: the
// schedd keeps project names regardless of case.
func (s *Handler) projectIndex(ctx context.Context) (map[string]projectEntry, error) {
	recs, err := s.placementRecords().QueryProjectRecords(htcondor.WithDaemonCredential(ctx, "admin: edit account, projects"),
		&htcondor.UserRecordQueryOptions{Constraint: "true"})
	if err != nil {
		return nil, err
	}
	out := make(map[string]projectEntry, len(recs))
	for i := range recs {
		if recs[i].Ad == nil || recattrs.Deleted(recs[i].Ad) {
			continue
		}
		name := recordString(recs[i], "Name")
		if name == "" {
			name = recs[i].User
		}
		if name == "" {
			continue
		}
		out[strings.ToLower(name)] = projectEntry{name: name, members: recattrs.MembersOf(recs[i].Ad)}
	}
	return out, nil
}

func (s *Handler) accountEditViewOf(ctx context.Context, account string, rec *htcondor.UserRecord, projects map[string]projectEntry) accountEditView {
	v := accountEditView{
		Account:           account,
		Enabled:           !rec.IsDisabled(),
		OsUser:            recordString(*rec, "OsUser"),
		DefaultProject:    recordString(*rec, recattrs.DefaultProject),
		Projects:          []string{},
		AvailableProjects: []string{},
		Identities:        append([]string{}, recattrs.Identities(rec.Ad)...),
	}
	until, expired := s.provisionalStanding(ctx, account)
	v.Expired = expired
	if !until.IsZero() {
		v.ExpiresAt = &until
	}
	if s.access.enabled {
		latest := s.access.clock().Add(s.access.maxDuration).UTC().Truncate(time.Second)
		v.MaxExpiresAt = &latest
	}
	if v.OsUser != "" && s.genericOS.configured() {
		v.Generic, _ = s.genericPoolHolds(ctx, v.OsUser)
	}
	for _, p := range projects {
		v.AvailableProjects = append(v.AvailableProjects, p.name)
		if slices.Contains(p.members, account) {
			v.Projects = append(v.Projects, p.name)
		}
	}
	byName := func(list []string) {
		sort.Slice(list, func(i, j int) bool { return strings.ToLower(list[i]) < strings.ToLower(list[j]) })
	}
	byName(v.Projects)
	byName(v.AvailableProjects)
	return v
}

// accountEditPlan is a checked edit: the projects to join and leave, by
// their record names, the default project to set when setDefault, the
// sign-in identities to remove as the record spells them, and the
// expiration to set (unless zero) or clear.
type accountEditPlan struct {
	add, remove      []string
	setDefault       bool
	defaultProject   string
	oldDefault       string
	removeIdentities []string
	expires          time.Time
	clearExpiry      bool
}

func (p accountEditPlan) changed() bool {
	return len(p.add) > 0 || len(p.remove) > 0 || p.setDefault || len(p.removeIdentities) > 0 ||
		!p.expires.IsZero() || p.clearExpiry
}

// planAccountEdit checks body against the account's record and the
// project records, returning a message for a refusal. Joining a project
// the account is in, or leaving one it is not in, is no change.
func planAccountEdit(account string, rec *htcondor.UserRecord, projects map[string]projectEntry, body accountEditBody) (accountEditPlan, string) {
	plan := accountEditPlan{oldDefault: recordString(*rec, recattrs.DefaultProject)}
	for _, id := range recattrs.Identities(rec.Ad) {
		if slices.ContainsFunc(body.RemoveIdentities, func(r string) bool {
			return recattrs.NormalizeIdentity(r) == recattrs.NormalizeIdentity(id)
		}) {
			plan.removeIdentities = append(plan.removeIdentities, id)
		}
	}
	lookup := func(name string) (projectEntry, string) {
		name = strings.TrimSpace(name)
		if !validNewProjectName(name) {
			return projectEntry{}, fmt.Sprintf("%q is not a project name (%s).", name, projectNameRule)
		}
		p, ok := projects[strings.ToLower(name)]
		if !ok {
			return projectEntry{}, fmt.Sprintf("There is no project named %s.", name)
		}
		return p, ""
	}
	member := map[string]bool{} // lowercased names of the projects after the edit
	for k, p := range projects {
		if slices.Contains(p.members, account) {
			member[k] = true
		}
	}
	adding := map[string]bool{}
	for _, n := range body.AddProjects {
		p, msg := lookup(n)
		if msg != "" {
			return plan, msg
		}
		k := strings.ToLower(p.name)
		adding[k] = true
		if !member[k] {
			member[k] = true
			plan.add = append(plan.add, p.name)
		}
	}
	for _, n := range body.RemoveProjects {
		p, msg := lookup(n)
		if msg != "" {
			return plan, msg
		}
		k := strings.ToLower(p.name)
		if adding[k] {
			return plan, fmt.Sprintf("%s is both added and removed.", p.name)
		}
		if member[k] {
			delete(member, k)
			plan.remove = append(plan.remove, p.name)
		}
	}
	def := plan.oldDefault
	if body.DefaultProject != nil {
		def = strings.TrimSpace(*body.DefaultProject)
		if def != "" {
			p, msg := lookup(def)
			if msg != "" {
				return plan, msg
			}
			def = p.name
		}
		if def != plan.oldDefault {
			plan.setDefault, plan.defaultProject = true, def
		}
	}
	if def != "" && !member[strings.ToLower(def)] {
		if body.DefaultProject == nil {
			return plan, fmt.Sprintf("%s is the default project. Choose another default project, or none, to remove the account from it.", def)
		}
		return plan, fmt.Sprintf("%s is not one of the account's projects; add the account to it to make it the default.", def)
	}
	return plan, ""
}

// applyAccountEdit writes plan: the projects joined, then the default
// project, then the projects left, so a new default is always one of the
// account's projects; then the sign-in identities, then the expiration.
// Each step is audited; a failure is audited with the
// step, and its error says what was done before it.
func (s *Handler) applyAccountEdit(r *http.Request, admin, account string, plan accountEditPlan) error {
	ctx := r.Context()
	actor := accessActor{Name: admin, Role: "admin"}
	var done []string
	fail := func(step string, err error) error {
		ev := s.appEvent(r, audit.AppPlacementRecord, admin, audit.OutcomeFailure)
		ev.Target = account
		ev.Subject = account
		ev.Reason = step + ": " + err.Error()
		ev.Details = map[string]any{"Kind": "Owner", "State": "edit_failed", "Step": step, "Done": done}
		s.recordApp(ctx, ev)
		msg := fmt.Sprintf("Could not %s: %v.", step, err)
		if len(done) > 0 {
			msg += " Done before that: " + strings.Join(done, "; ") + "."
		}
		return errors.New(msg)
	}
	for _, p := range plan.add {
		if err := s.addProjectMember(ctx, p, account, creatorStamp("admin", admin)); err != nil {
			return fail("add the account to project "+p, err)
		}
		if s.db != nil {
			// Who added the member, for the Projects page; a row there
			// already (a lead, say) is kept as it is.
			if _, err := s.db.ExecContext(ctx, `INSERT INTO project_members (project, account, role, expires_at, added_by, added_at)
				VALUES (?, ?, ?, 0, ?, ?) ON CONFLICT(project, account) DO NOTHING`,
				p, account, projectRoleMember, admin, s.access.clock().Unix()); err != nil {
				s.logger.Warn(logging.DestinationHTTP, "Could not record who added a project member", "project", p, "account", account, "error", err)
			}
		}
		s.auditProject(ctx, actor, audit.AppProjectMember, p, account, "member_add", map[string]any{"Via": "account_edit"}, audit.OutcomeSuccess, "")
		done = append(done, "added to "+p)
	}
	if plan.setDefault {
		var v any = plan.defaultProject
		if plan.defaultProject == "" {
			v = nil
		}
		step := "set the default project to " + plan.defaultProject
		if plan.defaultProject == "" {
			step = "clear the default project"
		}
		if _, err := s.placementRecords().EditUserRecord(htcondor.WithDaemonCredential(ctx, "admin: edit account, default project"),
			htcondor.UserRecordOwner, account, htcondor.UserRecordAttrs{recattrs.DefaultProject: v}); err != nil {
			return fail(step, err)
		}
		ev := s.appEvent(r, audit.AppPlacementRecord, admin, audit.OutcomeSuccess)
		ev.Target = account
		ev.Subject = account
		ev.Details = map[string]any{"Kind": "Owner", "State": "edited", "DefaultProject": plan.defaultProject, "OldDefaultProject": plan.oldDefault}
		s.recordApp(ctx, ev)
		if plan.defaultProject == "" {
			done = append(done, "default project cleared")
		} else {
			done = append(done, "default project set to "+plan.defaultProject)
		}
	}
	for _, p := range plan.remove {
		if err := s.removeMember(ctx, p, account); err != nil {
			return fail("remove the account from project "+p, err)
		}
		s.auditProject(ctx, actor, audit.AppProjectMember, p, account, "member_remove", map[string]any{"Via": "account_edit"}, audit.OutcomeSuccess, "")
		done = append(done, "removed from "+p)
	}
	for _, id := range plan.removeIdentities {
		if err := s.removeSignInIdentity(ctx, account, id); err != nil {
			return fail("remove the sign-in identity "+id, err)
		}
		sessions := s.endIdentitySessions(ctx, account, id)
		ev := s.appEvent(r, audit.AppPlacementRecord, admin, audit.OutcomeSuccess)
		ev.Target = account
		ev.Subject = account
		ev.Details = map[string]any{"Kind": "Owner", "State": "identity_removed", "Identity": id, "SessionsEnded": sessions}
		s.recordApp(ctx, ev)
		done = append(done, "sign-in identity "+id+" removed")
	}
	// Both are audited as the access group changes they are.
	if plan.clearExpiry {
		if err := s.promoteAccess(ctx, actor, account, ""); err != nil {
			return fail("clear the expiration", err)
		}
	}
	if !plan.expires.IsZero() {
		if _, err := s.grantAccess(ctx, actor, s.access.provisionalGroup, account, plan.expires, ""); err != nil {
			return fail("set the expiration", err)
		}
	}
	return nil
}

// planAccountExpiry checks an edit's expires_at and adds it to plan,
// returning a message for a refusal. Clearing what is not set, or setting
// what is, is no change.
func (s *Handler) planAccountExpiry(ctx context.Context, account string, expiresAt *string, plan *accountEditPlan) string {
	if expiresAt == nil {
		return ""
	}
	if !s.access.enabled {
		return "This access point sets no expiration on accounts (HTTP_API_GROUP_SOURCE does not list db)."
	}
	until, expired := s.provisionalStanding(ctx, account)
	text := strings.TrimSpace(*expiresAt)
	if text == "" {
		plan.clearExpiry = expired || !until.IsZero()
		return ""
	}
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return fmt.Sprintf("expires_at %q is not an RFC 3339 time.", text)
	}
	if t, err = s.checkProvisionalExpiry(t); err != nil {
		return capitalize(err.Error()) + "."
	}
	if expired || !t.Equal(until) {
		plan.expires = t
	}
	return ""
}

// identityEditRetries bounds removeSignInIdentity's compare-and-set.
const identityEditRetries = 5

// removeSignInIdentity takes identity off account's record, by
// compare-and-set: an approval adding another identity meanwhile is kept.
func (s *Handler) removeSignInIdentity(ctx context.Context, account, identity string) error {
	want := recattrs.NormalizeIdentity(identity)
	rctx := htcondor.WithDaemonCredential(ctx, "admin: edit account, sign-in identities")
	for range identityEditRetries {
		rec, err := s.ownerRecord(ctx, account)
		if err != nil {
			return err
		}
		if rec == nil {
			return fmt.Errorf("no record for %s", account)
		}
		ids := recattrs.Identities(rec.Ad)
		keep := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return recattrs.NormalizeIdentity(id) == want })
		if len(keep) == len(ids) {
			return nil
		}
		cond := fmt.Sprintf("size(TARGET.%s) =?= %d", recattrs.SignInIdentities, len(ids))
		for _, id := range ids {
			cond += fmt.Sprintf(" && member(%s, TARGET.%s)", htcondor.QuoteClassAdString(id), recattrs.SignInIdentities)
		}
		var v any // nil removes the attribute
		if len(keep) > 0 {
			v = keep
		}
		res, err := s.placementRecords().EditUserRecordIf(rctx, htcondor.UserRecordOwner, account, cond,
			htcondor.UserRecordAttrs{recattrs.SignInIdentities: v})
		if err != nil {
			return err
		}
		if res.NumAds > 0 {
			return nil
		}
	}
	return fmt.Errorf("the record of %s kept changing; gave up after %d attempts", account, identityEditRetries)
}

// endIdentitySessions ends the sessions that signed in as account through
// its record listing identity, and reports how many. Sessions of the same
// account through another identity or a local strategy are kept. An OAuth2
// grant of the identity ends at its next refresh
// (reauthorizeUserrecIdentity).
func (s *Handler) endIdentitySessions(ctx context.Context, account, identity string) int {
	if s.sessionStore == nil {
		return 0
	}
	n, err := s.sessionStore.DeleteUserrecSessions(ctx, account, identity)
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not end the sessions of a removed sign-in identity",
			"account", account, "identity", identity, "error", err)
	}
	return n
}
