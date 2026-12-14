package scim

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Placement is the placementd's directory commands (API version 2).
// *htcondor.Placementd is one.
type Placement interface {
	Query(ctx context.Context, q htcondor.PlacementQuery) ([]htcondor.PlacementObject, error)
	Edit(ctx context.Context, ops []htcondor.PlacementOp, opts htcondor.PlacementEditOptions) ([]htcondor.PlacementEditResult, error)
}

// DefaultMaxStaleness is HTTP_API_SCIM_MIRROR_MAX_STALENESS's default.
const DefaultMaxStaleness = 30 * time.Second

// membershipRetries is how many times an unconditional membership edit is
// tried against a placementd that reports a version mismatch.
const membershipRetries = 3

// APDirectoryConfig configures one access point's directory.
type APDirectoryConfig struct {
	// Records is the schedd.
	Records Records
	// Mirror is the schedd's htcondordb mirror, or nil to read the schedd
	// only (and refuse constraint).
	Mirror Mirror
	// Domain is stripped from User to make a user's id. Records in other
	// domains are not served.
	Domain string
	// MaxStaleness is how far behind the mirror may be and still serve a
	// read the schedd could. Zero means DefaultMaxStaleness.
	MaxStaleness time.Duration
	// Placement is the placementd, or nil: Groups and a User's groups are
	// served only with one.
	Placement Placement
	// GroupsServed, when set, decides per request whether the placementd
	// serves Groups (an API version 2 daemon); nil means it does whenever
	// Placement is set.
	GroupsServed func(ctx context.Context) bool
	// AsDaemon marks a context as acting with the component's own
	// credential toward the schedd and the placementd; nil leaves it.
	AsDaemon func(ctx context.Context, purpose string) context.Context
	// Now is the clock the mirror's freshness is judged on.
	Now func() time.Time
	// RecordGroups serves Groups from the project records (and, with
	// AccessGroups, the database access groups) instead of the
	// placementd; see recgroups.go.
	RecordGroups bool
	// AccessGroups is the database access groups, served as Groups of
	// type access with RecordGroups.
	AccessGroups AccessGroupDirectory
	// MemberDetails is each project member's role and expiry, served in
	// the Group extension's memberDetails with RecordGroups.
	MemberDetails ProjectMemberDetails
	// Access is htcondor-api's database access groups, served as the
	// User extension's access; nil serves none.
	Access AccessGroups
	// AssignOsUser picks a generic OS account for a new user whose
	// osUser is OsUserPool; nil means there is no pool, and such a
	// request is refused.
	//
	// It owns the record's creation, so the choice and the write happen
	// under its lock: it calls create with the account it chose, re-reads,
	// and on a duplicate calls undo and chooses again. It returns the
	// account the record holds.
	AssignOsUser OsUserAssigner
	// CheckOsUser refuses an explicit osUser this server will not put on
	// a record (a system account, say), with the reason; nil checks only
	// the reserved names and that no other record holds it.
	CheckOsUser func(ctx context.Context, osUser string) error
}

// OsUserAssigner chooses a generic OS account for user and creates the
// record with create; see APDirectoryConfig.AssignOsUser.
type OsUserAssigner func(ctx context.Context, user string,
	create func(ctx context.Context, osUser string) error, undo func(ctx context.Context) error) (string, error)

// APDirectory is one access point's directory.
type APDirectory struct {
	b            *apBackend
	placement    Placement
	groupsServed func(ctx context.Context) bool
	assignOsUser OsUserAssigner
	access       AccessGroups
	// rg is set when Groups are the records' (recgroups.go).
	rg          *recordGroups
	checkOsUser func(ctx context.Context, osUser string) error
}

var _ Directory = (*APDirectory)(nil)

// NewAPDirectory returns the directory for one access point.
func NewAPDirectory(cfg APDirectoryConfig) *APDirectory {
	if cfg.MaxStaleness <= 0 {
		cfg.MaxStaleness = DefaultMaxStaleness
	}
	asDaemon := cfg.AsDaemon
	if asDaemon == nil {
		asDaemon = func(ctx context.Context, _ string) context.Context { return ctx }
	}
	return &APDirectory{
		b: &apBackend{
			records:  cfg.Records,
			mirror:   cfg.Mirror,
			fresh:    newFreshness(cfg.Now),
			domain:   cfg.Domain,
			maxStale: cfg.MaxStaleness,
			asDaemon: asDaemon,
		},
		placement:    cfg.Placement,
		groupsServed: cfg.GroupsServed,
		assignOsUser: cfg.AssignOsUser,
		access:       cfg.Access,
		rg:           recordGroupsFor(cfg),
		checkOsUser:  cfg.CheckOsUser,
	}
}

func recordGroupsFor(cfg APDirectoryConfig) *recordGroups {
	if !cfg.RecordGroups {
		return nil
	}
	return &recordGroups{access: cfg.AccessGroups, details: cfg.MemberDetails}
}

// GroupsServed implements Directory.
func (d *APDirectory) GroupsServed(ctx context.Context) bool {
	if d.rg != nil {
		return true
	}
	if d.placement == nil {
		return false
	}
	return d.groupsServed == nil || d.groupsServed(ctx)
}

// Domain implements Directory.
func (d *APDirectory) Domain() string { return d.b.domain }

// --- Users ---------------------------------------------------------------

// GetUser implements Directory.
func (d *APDirectory) GetUser(ctx context.Context, id string, opt ReadOptions) (*User, ReadInfo, error) {
	if id == "" || checkFilterString(id) != nil {
		return nil, ReadInfo{}, errNotFound("User", id)
	}
	ads, info, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordOwner, filter: d.b.userByID(id), opt: opt})
	if err != nil {
		return nil, info, err
	}
	u := pickUser(ads, d.b.domain, id)
	if u == nil {
		return nil, info, errNotFound("User", id)
	}
	if d.GroupsServed(ctx) {
		groups, err := d.userGroups(ctx, []string{id})
		if err != nil {
			return nil, info, err
		}
		u.GroupsServed = true
		u.Groups = groups[id]
	}
	if err := d.fillAccess(ctx, u); err != nil {
		return nil, info, err
	}
	return u, info, nil
}

// fillAccess sets u's database access groups, where they are served.
func (d *APDirectory) fillAccess(ctx context.Context, u *User) error {
	if d.access == nil {
		return nil
	}
	grants, err := d.access.AccessOf(ctx, d.b.fullUser(u.ID))
	if err != nil {
		return err
	}
	if grants == nil {
		grants = []AccessGrant{}
	}
	u.Access = grants
	return nil
}

// writeAccess moves the user's database access groups to w's, when w
// names them.
func (d *APDirectory) writeAccess(ctx context.Context, id string, w UserWrite) error {
	if w.Access == nil {
		return nil
	}
	if d.access == nil {
		return errorf(http.StatusBadRequest, ScimTypeMutability, "access groups are not served here")
	}
	return d.access.SetAccess(ctx, d.b.fullUser(id), *w.Access)
}

// pickUser finds the record for id exactly: ClassAd == is case-insensitive,
// an id is not.
func pickUser(ads []*classad.ClassAd, domain, id string) *User {
	for _, ad := range ads {
		if u, ok := userFromRecord(ad, domain); ok && u.ID == id {
			return u
		}
	}
	return nil
}

// ListUsers implements Directory.
func (d *APDirectory) ListUsers(ctx context.Context, q Query, opt ReadOptions) ([]*User, ReadInfo, error) {
	ads, info, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordOwner, filter: q.Filter, constraint: q.Constraint, opt: opt})
	if err != nil {
		return nil, info, err
	}
	seen := map[string]bool{}
	var out []*User
	for _, ad := range ads {
		u, ok := userFromRecord(ad, d.b.domain)
		if !ok || u.deleted || seen[u.ID] {
			continue
		}
		seen[u.ID] = true
		out = append(out, u)
	}
	if d.GroupsServed(ctx) && len(out) > 0 {
		groups, err := d.userGroups(ctx, nil)
		if err != nil {
			return nil, info, err
		}
		for _, u := range out {
			u.GroupsServed = true
			u.Groups = groups[u.ID]
		}
	}
	for _, u := range out {
		if err := d.fillAccess(ctx, u); err != nil {
			return nil, info, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, info, nil
}

// lookupOwner reads one owner record from the schedd, deleted or not.
func (d *APDirectory) lookupOwner(ctx context.Context, id string) (*User, error) {
	ads, _, err := d.b.query(ctx, recordQuery{
		kind: htcondor.UserRecordOwner, filter: d.b.userByID(id), includeDeleted: true,
		opt: ReadOptions{Authoritative: true},
	})
	if err != nil {
		return nil, err
	}
	return pickUser(ads, d.b.domain, id), nil
}

// disableReason is the reason a disabled state is written with: the
// request's, else the record's current one when it is already disabled,
// else the default.
func disableReason(requested string, curActive bool, curReason string) string {
	switch {
	case requested != "":
		return requested
	case !curActive && curReason != "":
		return curReason
	default:
		return reasonDisabled
	}
}

// refuseMapfileAccount answers 409 when the user's placementd account is
// owned by the mapfile: its state is the mapfile's to set, as its projects
// are.
func (d *APDirectory) refuseMapfileAccount(ctx context.Context, id string) error {
	if d.rg != nil || !d.GroupsServed(ctx) {
		return nil
	}
	accts, err := d.readAccounts(ctx, []string{id})
	if err != nil {
		return err
	}
	if a, ok := accts[d.b.fullUser(id)]; ok && a.source == htcondor.PlacementSourceMapfile {
		return errorf(http.StatusConflict, ScimTypeMutability,
			"the placementd account for %q is owned by the mapfile; an administrator must adopt it before SCIM can change it", id)
	}
	return nil
}

// CreateUser implements Directory.
func (d *APDirectory) CreateUser(ctx context.Context, w UserWrite) (WriteResult, error) {
	cur, err := d.lookupOwner(ctx, w.ID)
	if err != nil {
		return WriteResult{}, err
	}
	if cur == nil || cur.deleted {
		if err := d.refuseMapfileAccount(ctx, w.ID); err != nil {
			return WriteResult{}, err
		}
	}
	var res WriteResult
	wctx := d.b.asDaemon(ctx, "scim: create user")
	if cur != nil && !cur.deleted {
		return WriteResult{}, errorf(http.StatusConflict, ScimTypeUniqueness, "user %q already exists", w.ID)
	}
	if err := d.checkIdentitiesFree(ctx, w.ID, w.Identities); err != nil {
		return WriteResult{}, err
	}
	switch {
	case cur != nil:
		// Taken back: the deleted marker goes and the request's values
		// apply, in one schedd transaction. The account keeps its osUser.
		if err := refuseOsUserChange(cur, w); err != nil && w.OsUser != OsUserPool {
			return WriteResult{}, err
		}
		attrs := htcondor.UserRecordAttrs{AttrDeleted: nil, legacyAttrDeleted: nil, recattrs.ProvisionalDisabled: nil}
		withExternalID(attrs, w.ExternalID)
		accountAttrs(attrs, nil, w)
		if !w.Active {
			attrs["DisableReason"] = disableReason(w.DisableReason, true, "")
		}
		active := w.Active
		if _, err := d.b.records.UpdateUserRecord(wctx, htcondor.UserRecordOwner, d.b.fullUser(w.ID), &active, attrs); err != nil {
			return WriteResult{}, err
		}
		res.Retaken = true
	default:
		attrs := d.creationAttrs(ctx)
		if w.ExternalID != "" {
			attrs[AttrExternalID] = w.ExternalID
		}
		if !w.Active {
			attrs["DisableReason"] = disableReason(w.DisableReason, true, "")
		}
		accountAttrs(attrs, nil, w)
		create := func(ctx context.Context, osUser string) error {
			if osUser != "" {
				attrs["OsUser"] = osUser
			}
			_, err := d.b.records.CreateUserRecord(d.b.asDaemon(ctx, "scim: create user"), d.b.fullUser(w.ID), w.Active, attrs)
			return err
		}
		switch w.OsUser {
		case OsUserPool:
			if d.assignOsUser == nil {
				return WriteResult{}, errorf(http.StatusBadRequest, ScimTypeInvalidValue,
					"osUser %q asks for a generic account, and this server has no generic account pool", OsUserPool)
			}
			undo := func(ctx context.Context) error {
				_, err := d.b.records.DeleteUserRecord(d.b.asDaemon(ctx, "scim: undo duplicate generic account"),
					htcondor.UserRecordOwner, d.b.fullUser(w.ID), "duplicate generic account")
				return err
			}
			if _, err := d.assignOsUser(ctx, d.b.fullUser(w.ID), create, undo); err != nil {
				return WriteResult{}, err
			}
		default:
			if w.OsUser != "" {
				if err := d.explicitOsUserAllowed(ctx, w.ID, w.OsUser); err != nil {
					return WriteResult{}, err
				}
			}
			if err := create(wctx, w.OsUser); err != nil {
				return WriteResult{}, err
			}
		}
	}
	if d.rg == nil && d.GroupsServed(ctx) {
		if err := d.ensureAccount(ctx, w.ID); err != nil {
			return res, err
		}
	}
	if err := d.writeAccess(ctx, w.ID, w); err != nil {
		return res, err
	}
	return res, nil
}

// ensureAccount creates the placementd account for a user, with no grants,
// unless it exists.
func (d *APDirectory) ensureAccount(ctx context.Context, id string) error {
	_, err := d.placement.Edit(d.b.asDaemon(ctx, "scim: create account"), []htcondor.PlacementOp{{
		Operation: htcondor.PlacementOpCreate, TargetType: htcondor.PlacementTargetAccount,
		Fields: map[string]any{"Name": d.b.fullUser(id)},
	}}, d.editOptions(ctx))
	var perr *htcondor.PlacementError
	if errors.As(err, &perr) && perr.Code == htcondor.PlacementErrDuplicate {
		return nil
	}
	return err
}

func (d *APDirectory) editOptions(ctx context.Context) htcondor.PlacementEditOptions {
	c := writeCallerFrom(ctx)
	comment := "scim"
	if c.Credential != "" {
		comment = "scim " + c.Credential
	}
	return htcondor.PlacementEditOptions{Comment: comment, OnBehalfOf: c.Holder}
}

// UpdateUser implements Directory.
func (d *APDirectory) UpdateUser(ctx context.Context, cur *User, w UserWrite) (WriteResult, error) {
	if err := d.refuseMapfileAccount(ctx, cur.ID); err != nil {
		return WriteResult{}, err
	}
	attrs := htcondor.UserRecordAttrs{}
	if w.ExternalID != cur.ExternalID {
		withExternalID(attrs, w.ExternalID)
	}
	if err := d.checkIdentitiesFree(ctx, cur.ID, w.Identities); err != nil {
		return WriteResult{}, err
	}
	accountAttrs(attrs, cur, w)
	var enabled *bool
	if w.Active != cur.Active {
		v := w.Active
		enabled = &v
	}
	switch {
	case !w.Active && w.ClearReason && enabled == nil && cur.DisableReason != "":
		// Only an already-disabled record can lose its reason: disabling
		// through the update command always writes one.
		attrs["DisableReason"] = nil
	case !w.Active && !w.ClearReason:
		reason := disableReason(w.DisableReason, cur.Active, cur.DisableReason)
		// Disabling through the update command always writes a reason,
		// so a transition sends it; an already-disabled record is
		// rewritten only when the reason changes.
		if enabled != nil || reason != cur.DisableReason {
			attrs["DisableReason"] = reason
		}
	case !w.Active && enabled != nil:
		attrs["DisableReason"] = disableReason("", cur.Active, "")
	}
	if _, reason := attrs["DisableReason"]; enabled != nil || reason {
		// The directory's own enable or disable: a record the expiry
		// sweeper disabled is the directory's now, and renewing
		// provisional access leaves it as it is.
		attrs[recattrs.ProvisionalDisabled] = nil
	}
	if enabled != nil || len(attrs) > 0 {
		if _, err := d.b.records.UpdateUserRecord(d.b.asDaemon(ctx, "scim: update user"),
			htcondor.UserRecordOwner, d.b.fullUser(cur.ID), enabled, attrs); err != nil {
			return WriteResult{}, err
		}
	}
	return WriteResult{}, d.writeAccess(ctx, cur.ID, w)
}

// DeleteUser implements Directory: the record is disabled and marked
// deleted in one schedd transaction. Jobs and history keep their owner.
func (d *APDirectory) DeleteUser(ctx context.Context, cur *User, reason string) (WriteResult, error) {
	if reason == "" {
		reason = reasonDeleted
	}
	if err := d.refuseMapfileAccount(ctx, cur.ID); err != nil {
		return WriteResult{}, err
	}
	off := false
	_, err := d.b.records.UpdateUserRecord(d.b.asDaemon(ctx, "scim: delete user"),
		htcondor.UserRecordOwner, d.b.fullUser(cur.ID), &off,
		htcondor.UserRecordAttrs{AttrDeleted: true, legacyAttrDeleted: nil, "DisableReason": reason, recattrs.ProvisionalDisabled: nil})
	return WriteResult{}, err
}

// userGroups is each user's groups: from the records, or the placementd
// accounts' projects.
func (d *APDirectory) userGroups(ctx context.Context, ids []string) (map[string][]string, error) {
	if d.rg != nil {
		return d.recordUserGroups(ctx)
	}
	return d.accountProjects(ctx, ids)
}

// accountProjects reads the placementd accounts for ids (all accounts when
// ids is nil) and returns each user's projects, sorted.
func (d *APDirectory) accountProjects(ctx context.Context, ids []string) (map[string][]string, error) {
	accts, err := d.readAccounts(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for name, a := range accts {
		if id, ok := localName(name, d.b.domain); ok {
			out[id] = sortedUnique(a.projects)
		}
	}
	return out, nil
}

// readAccounts reads placementd accounts: the named users' (by key) or, for
// nil, all of them.
func (d *APDirectory) readAccounts(ctx context.Context, ids []string) (map[string]placementAccount, error) {
	ctx = d.b.asDaemon(ctx, "scim: read accounts")
	proj := []string{"Id", "Name", "Version", "Source", "Projects", "DefaultProject"}
	var objs []htcondor.PlacementObject
	if ids == nil {
		o, err := d.placement.Query(ctx, htcondor.PlacementQuery{TargetType: htcondor.PlacementTargetAccount, Projection: proj})
		if err != nil {
			return nil, err
		}
		objs = o
	} else {
		for _, id := range ids {
			o, err := d.placement.Query(ctx, htcondor.PlacementQuery{
				TargetType: htcondor.PlacementTargetAccount, Key: d.b.fullUser(id), Projection: proj,
			})
			if err != nil {
				return nil, err
			}
			objs = append(objs, o...)
		}
	}
	out := map[string]placementAccount{}
	for _, o := range objs {
		if o.Account == nil {
			continue
		}
		a := o.Account
		out[a.Name] = placementAccount{
			id: a.ID, name: a.Name, version: a.Version, source: a.Source,
			projects: a.Projects, defaultProject: a.DefaultProject,
		}
	}
	return out, nil
}

// --- Groups --------------------------------------------------------------

func (d *APDirectory) requireGroups(ctx context.Context) error {
	if !d.GroupsServed(ctx) {
		return errorf(http.StatusNotFound, "", "Groups are served only with a placementd at API version 2")
	}
	return nil
}

func (d *APDirectory) readProjects(ctx context.Context, name string) ([]*htcondor.PlacementProject, error) {
	objs, err := d.placement.Query(d.b.asDaemon(ctx, "scim: read projects"), htcondor.PlacementQuery{
		TargetType: htcondor.PlacementTargetProject, Key: name,
	})
	if err != nil {
		return nil, err
	}
	var out []*htcondor.PlacementProject
	for _, o := range objs {
		if o.Project != nil && (name == "" || o.Project.Name == name) {
			out = append(out, o.Project)
		}
	}
	return out, nil
}

func (d *APDirectory) groupFromProject(p *htcondor.PlacementProject) *Group {
	g := &Group{ID: p.Name, Description: p.Description, projectID: p.ID, projectVersion: p.Version, projectSource: p.Source, Enabled: true}
	var members []string
	for _, acct := range p.Accounts {
		if id, ok := localName(acct, d.b.domain); ok {
			members = append(members, id)
		}
	}
	g.Members = sortedUnique(members)
	return g
}

// GetGroup implements Directory.
func (d *APDirectory) GetGroup(ctx context.Context, id string, opt ReadOptions) (*Group, ReadInfo, error) {
	if d.rg != nil {
		g, err := d.getRecordGroup(ctx, id)
		return g, ReadInfo{}, err
	}
	if err := d.requireGroups(ctx); err != nil {
		return nil, ReadInfo{}, err
	}
	if id == "" || checkFilterString(id) != nil {
		return nil, ReadInfo{}, errNotFound("Group", id)
	}
	projs, err := d.readProjects(ctx, id)
	if err != nil {
		return nil, ReadInfo{}, err
	}
	if len(projs) == 0 {
		return nil, ReadInfo{}, errNotFound("Group", id)
	}
	g := d.groupFromProject(projs[0])
	ads, info, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordProject, filter: projectByName(id), opt: opt})
	if err != nil {
		return nil, info, err
	}
	applyProjectRecord(g, pickProject(ads, id))
	if opt.Authoritative {
		accts, err := d.readAccounts(ctx, g.Members)
		if err != nil {
			return nil, info, err
		}
		g.accounts = accts
	}
	return g, info, nil
}

func pickProject(ads []*classad.ClassAd, name string) *classad.ClassAd {
	for _, ad := range ads {
		// The schedd keeps project names regardless of case.
		if n, ok := ad.EvaluateAttrString("Name"); ok && strings.EqualFold(n, name) {
			return ad
		}
	}
	return nil
}

// ListGroups implements Directory. Projects come from the placementd; the
// filter is evaluated on each project's schedd record, or for a project the
// schedd has no record of, on the record it would have (enabled, no reason).
// A constraint is evaluated by the mirror, on records as stored, so a
// project with no record never matches one.
func (d *APDirectory) ListGroups(ctx context.Context, q Query, opt ReadOptions) ([]*Group, ReadInfo, error) {
	if d.rg != nil {
		gs, err := d.listRecordGroups(ctx, q)
		return gs, ReadInfo{}, err
	}
	if err := d.requireGroups(ctx); err != nil {
		return nil, ReadInfo{}, err
	}
	projs, err := d.readProjects(ctx, "")
	if err != nil {
		return nil, ReadInfo{}, err
	}
	var out []*Group
	var info ReadInfo
	if q.Constraint != "" {
		ads, i, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordProject, filter: q.Filter, constraint: q.Constraint, opt: opt})
		if err != nil {
			return nil, i, err
		}
		info = i
		for _, p := range projs {
			if ad := pickProject(ads, p.Name); ad != nil {
				g := d.groupFromProject(p)
				applyProjectRecord(g, ad)
				out = append(out, g)
			}
		}
	} else {
		ads, i, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordProject, opt: opt})
		if err != nil {
			return nil, i, err
		}
		info = i
		var expr *classad.Expr
		if q.Filter != "" {
			if expr, err = classad.ParseExpr(q.Filter); err != nil {
				return nil, info, invalidFilter("the filter's translation does not parse: %v", err)
			}
		}
		for _, p := range projs {
			ad := pickProject(ads, p.Name)
			g := d.groupFromProject(p)
			applyProjectRecord(g, ad)
			if expr != nil {
				eval := ad
				if eval == nil {
					eval = classad.New()
					eval.InsertAttrString("MyType", "Project")
					eval.InsertAttrString("Name", p.Name)
				}
				v := expr.Eval(eval)
				if b, err := v.BoolValue(); err != nil || !b {
					continue
				}
			}
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, info, nil
}

// CreateGroup implements Directory. A schedd project record that exists
// and is disabled is a project someone turned off: 409, as for an existing
// user, never re-enabled here. An enabled one is taken up with the
// request's state.
func (d *APDirectory) CreateGroup(ctx context.Context, w GroupWrite) (WriteResult, error) {
	if d.rg != nil {
		return d.createRecordGroup(ctx, w)
	}
	if err := d.requireGroups(ctx); err != nil {
		return WriteResult{}, err
	}
	ads, _, err := d.b.query(ctx, recordQuery{kind: htcondor.UserRecordProject, filter: projectByName(w.ID), opt: ReadOptions{Authoritative: true}})
	if err != nil {
		return WriteResult{}, err
	}
	cur := &Group{ID: w.ID}
	applyProjectRecord(cur, pickProject(ads, w.ID))
	if cur.recordExists && !cur.Enabled {
		return WriteResult{}, errorf(http.StatusConflict, ScimTypeUniqueness,
			"the schedd has project %q, disabled; enable or delete it with condor_qusers first", w.ID)
	}
	fields := map[string]any{"Name": w.ID}
	if w.Description != "" {
		fields["Description"] = w.Description
	}
	if _, err := d.placement.Edit(d.b.asDaemon(ctx, "scim: create project"), []htcondor.PlacementOp{{
		Operation: htcondor.PlacementOpCreate, TargetType: htcondor.PlacementTargetProject, Fields: fields,
	}}, d.editOptions(ctx)); err != nil {
		var perr *htcondor.PlacementError
		if errors.As(err, &perr) && perr.Code == htcondor.PlacementErrDuplicate {
			return WriteResult{}, errorf(http.StatusConflict, ScimTypeUniqueness, "group %q already exists", w.ID)
		}
		return WriteResult{}, err
	}
	if err := d.writeProjectRecord(ctx, cur, w); err != nil {
		return WriteResult{}, err
	}
	res := WriteResult{}
	if len(w.Members) > 0 {
		added, removed, err := d.editMembership(ctx, w.ID, nil, w.Members, nil, nil)
		if err != nil {
			return WriteResult{}, err
		}
		res.Added, res.Removed = added, removed
	}
	return res, nil
}

// writeProjectRecord moves the schedd project record to w's enabled state,
// creating the record when the schedd has none and w is not the default.
func (d *APDirectory) writeProjectRecord(ctx context.Context, cur *Group, w GroupWrite) error {
	ctx = d.b.asDaemon(ctx, "scim: project record")
	attrs := htcondor.UserRecordAttrs{}
	if !w.Enabled {
		reason := disableReason(w.DisableReason, cur.Enabled, cur.DisableReason)
		if cur.Enabled || reason != cur.DisableReason {
			attrs["DisableReason"] = reason
		}
	}
	if !cur.recordExists {
		if w.Enabled {
			return nil
		}
		for k, v := range d.creationAttrs(ctx) {
			attrs[k] = v
		}
		res, err := d.records().CreateProjectRecord(ctx, w.ID, false, attrs)
		if err != nil {
			return err
		}
		return projectRecordChanged(res, w.ID)
	}
	var enabled *bool
	if w.Enabled != cur.Enabled {
		v := w.Enabled
		enabled = &v
	}
	if enabled == nil && len(attrs) == 0 {
		return nil
	}
	res, err := d.records().UpdateUserRecord(ctx, htcondor.UserRecordProject, w.ID, enabled, attrs)
	if err != nil {
		return err
	}
	return projectRecordChanged(res, w.ID)
}

// projectRecordChanged checks that a project-record command touched the
// record. The schedd answers a project it does not keep with success and
// NumAds 0 rather than an error; it keeps project records only with
// PERSISTENT_PROJECT_RECORDS = true.
func projectRecordChanged(res *htcondor.UserRecordActionResult, name string) error {
	if res != nil && res.NumAds == 0 {
		return errorf(http.StatusInternalServerError, "",
			"the schedd did not keep project record %q; it keeps project records only with PERSISTENT_PROJECT_RECORDS = true", name)
	}
	return nil
}

func (d *APDirectory) records() Records { return d.b.records }

func mapfileProject(id string) *Error {
	return errorf(http.StatusConflict, ScimTypeMutability,
		"the placementd project %q is owned by the mapfile; an administrator must adopt it before SCIM can change it", id)
}

// UpdateGroup implements Directory.
func (d *APDirectory) UpdateGroup(ctx context.Context, cur *Group, w GroupWrite, conditional bool) (WriteResult, error) {
	if d.rg != nil {
		return d.updateRecordGroup(ctx, cur, w, conditional)
	}
	if err := d.requireGroups(ctx); err != nil {
		return WriteResult{}, err
	}
	if cur.projectSource == htcondor.PlacementSourceMapfile &&
		(w.Description != cur.Description || w.Enabled != cur.Enabled || (!w.Enabled && w.DisableReason != "" && w.DisableReason != cur.DisableReason)) {
		return WriteResult{}, mapfileProject(cur.ID)
	}
	var extra []htcondor.PlacementOp
	if w.Description != cur.Description {
		op := htcondor.PlacementOp{
			Operation: htcondor.PlacementOpUpdate, TargetType: htcondor.PlacementTargetProject, ID: cur.projectID,
			Fields: map[string]any{"Description": w.Description},
		}
		if w.Description == "" {
			op.Fields["Description"] = nil
		}
		if conditional {
			op.ExpectedVersion = cur.projectVersion
		}
		extra = append(extra, op)
	}
	var versions map[string]placementAccount
	if conditional {
		versions = cur.accounts
	}
	added, removed, err := d.editMembership(ctx, cur.ID, cur.Members, w.Members, extra, versions)
	if err != nil {
		return WriteResult{}, err
	}
	if err := d.writeProjectRecord(ctx, cur, w); err != nil {
		return WriteResult{}, err
	}
	return WriteResult{Added: added, Removed: removed}, nil
}

// errPreconditionFailed is a conditional write whose placementd versions
// moved: someone changed the group after the If-Match read.
var errPreconditionFailed = errorf(http.StatusPreconditionFailed, "", "the group changed since it was read")

// editMembership moves project's members from have to want in one placementd
// batch, with extra operations first. With versions (a conditional write)
// the batch carries the versions the group was read at and a mismatch is a
// 412; without, accounts are re-read and the batch retried, up to
// membershipRetries times, then 409.
func (d *APDirectory) editMembership(ctx context.Context, project string, have, want []string, extra []htcondor.PlacementOp, versions map[string]placementAccount) (added, removed []string, err error) {
	haveSet := map[string]bool{}
	for _, m := range have {
		haveSet[m] = true
	}
	wantSet := map[string]bool{}
	for _, m := range want {
		wantSet[m] = true
		if !haveSet[m] {
			added = append(added, m)
		}
	}
	for _, m := range have {
		if !wantSet[m] {
			removed = append(removed, m)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	if len(added) == 0 && len(removed) == 0 && len(extra) == 0 {
		return nil, nil, nil
	}
	conditional := versions != nil
	attempts := membershipRetries
	if conditional {
		attempts = 1
	}
	for range attempts {
		accts, err := d.membershipAccounts(ctx, added, removed, versions)
		if err != nil {
			return nil, nil, err
		}
		ops := slices.Clone(extra)
		for _, id := range added {
			name := d.b.fullUser(id)
			a, ok := accts[name]
			if !ok {
				ops = append(ops, htcondor.PlacementOp{
					Operation: htcondor.PlacementOpCreate, TargetType: htcondor.PlacementTargetAccount,
					Fields: map[string]any{"Name": name, "Projects": []string{project}},
				})
				continue
			}
			if a.source == htcondor.PlacementSourceMapfile {
				return nil, nil, mapfileOwned(id)
			}
			if slices.Contains(a.projects, project) {
				continue
			}
			ops = append(ops, htcondor.PlacementOp{
				Operation: htcondor.PlacementOpUpdate, TargetType: htcondor.PlacementTargetAccount, ID: a.id,
				ExpectedVersion: a.version,
				Fields:          map[string]any{"Projects": append(slices.Clone(a.projects), project)},
			})
		}
		for _, id := range removed {
			a, ok := accts[d.b.fullUser(id)]
			if !ok || !slices.Contains(a.projects, project) {
				continue
			}
			if a.source == htcondor.PlacementSourceMapfile {
				return nil, nil, mapfileOwned(id)
			}
			fields := map[string]any{"Projects": slices.DeleteFunc(slices.Clone(a.projects), func(p string) bool { return p == project })}
			if a.defaultProject == project {
				fields["DefaultProject"] = nil
			}
			ops = append(ops, htcondor.PlacementOp{
				Operation: htcondor.PlacementOpUpdate, TargetType: htcondor.PlacementTargetAccount, ID: a.id,
				ExpectedVersion: a.version, Fields: fields,
			})
		}
		if len(ops) == 0 {
			return added, removed, nil
		}
		_, err = d.placement.Edit(d.b.asDaemon(ctx, "scim: membership"), ops, d.editOptions(ctx))
		var perr *htcondor.PlacementError
		if errors.As(err, &perr) && perr.Code == htcondor.PlacementErrVersionMismatch {
			if conditional {
				return nil, nil, errPreconditionFailed
			}
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return added, removed, nil
	}
	return nil, nil, errorf(http.StatusConflict, "", "the membership of %q kept changing; gave up after %d attempts", project, membershipRetries)
}

func mapfileOwned(id string) *Error {
	return errorf(http.StatusConflict, ScimTypeMutability,
		"the placementd account for %q is owned by the mapfile; an administrator must adopt it before its projects can change here", id)
}

// membershipAccounts reads the accounts a membership edit touches. A
// conditional edit uses the versions read with the group for its current
// members; any other account, and every account of an unconditional edit,
// is read now. An added member with no account must have an owner record.
func (d *APDirectory) membershipAccounts(ctx context.Context, added, removed []string, versions map[string]placementAccount) (map[string]placementAccount, error) {
	out := map[string]placementAccount{}
	var need []string
	for _, id := range append(slices.Clone(added), removed...) {
		if a, ok := versions[d.b.fullUser(id)]; ok {
			out[a.name] = a
		} else {
			need = append(need, id)
		}
	}
	if len(need) > 0 {
		accts, err := d.readAccounts(ctx, need)
		if err != nil {
			return nil, err
		}
		for k, v := range accts {
			out[k] = v
		}
	}
	for _, id := range added {
		if _, ok := out[d.b.fullUser(id)]; ok {
			continue
		}
		u, err := d.lookupOwner(ctx, id)
		if err != nil {
			return nil, err
		}
		if u == nil || u.deleted {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "member %q is not a user", id)
		}
	}
	return out, nil
}

// DeleteGroup implements Directory: the placementd project goes, with every
// grant of it (Cascade); the schedd project record, which the schedd will not
// delete while jobs name it, is disabled.
func (d *APDirectory) DeleteGroup(ctx context.Context, cur *Group, conditional bool) (WriteResult, error) {
	if d.rg != nil {
		return d.deleteRecordGroup(ctx, cur)
	}
	if err := d.requireGroups(ctx); err != nil {
		return WriteResult{}, err
	}
	if cur.projectSource == htcondor.PlacementSourceMapfile {
		return WriteResult{}, mapfileProject(cur.ID)
	}
	op := htcondor.PlacementOp{
		Operation: htcondor.PlacementOpDelete, TargetType: htcondor.PlacementTargetProject,
		ID: cur.projectID, Cascade: true,
	}
	if conditional {
		op.ExpectedVersion = cur.projectVersion
	}
	_, err := d.placement.Edit(d.b.asDaemon(ctx, "scim: delete project"), []htcondor.PlacementOp{op}, d.editOptions(ctx))
	var perr *htcondor.PlacementError
	if errors.As(err, &perr) && perr.Code == htcondor.PlacementErrVersionMismatch && conditional {
		return WriteResult{}, errPreconditionFailed
	}
	if err != nil {
		return WriteResult{}, err
	}
	if cur.recordExists {
		if _, err := d.records().DisableUserRecord(d.b.asDaemon(ctx, "scim: delete project"),
			htcondor.UserRecordProject, cur.ID, reasonDeleted); err != nil {
			return WriteResult{}, err
		}
	}
	return WriteResult{Removed: cur.Members}, nil
}

// accountAttrs adds the extension's account attributes w changes to attrs:
// against cur when updating, or all that w sets when cur is nil.
func accountAttrs(attrs htcondor.UserRecordAttrs, cur *User, w UserWrite) {
	if w.Identities != nil && (cur == nil || !slices.Equal(*w.Identities, cur.Identities)) {
		switch {
		case len(*w.Identities) == 0 && cur == nil:
			// Nothing to write on a new record.
		case len(*w.Identities) == 0:
			attrs[recattrs.SignInIdentities] = nil
		default:
			attrs[recattrs.SignInIdentities] = *w.Identities
		}
	}
	if w.DefaultProject != nil && (cur == nil || *w.DefaultProject != cur.DefaultProject) {
		switch {
		case *w.DefaultProject == "" && cur == nil:
			// Nothing to write on a new record.
		case *w.DefaultProject == "":
			attrs[recattrs.DefaultProject] = nil
		default:
			attrs[recattrs.DefaultProject] = *w.DefaultProject
		}
	}
	if w.Levels != nil && (cur == nil || !slices.Equal(*w.Levels, effectiveLevels(cur))) {
		if recattrs.AllLevels(*w.Levels) {
			// The default; a record without the attribute holds both.
			if cur != nil {
				attrs[recattrs.TokenLevels] = nil
			}
		} else {
			attrs[recattrs.TokenLevels] = *w.Levels
		}
	}
}

// checkIdentitiesFree answers 409 uniqueness when another account lists one
// of ids: a sign-in identity maps to at most one record, in any domain. A
// record SCIM has deleted still holds its identities, and counts.
func (d *APDirectory) checkIdentitiesFree(ctx context.Context, id string, ids *[]string) error {
	if ids == nil || len(*ids) == 0 {
		return nil
	}
	self := d.b.fullUser(id)
	clauses := make([]string, 0, len(*ids))
	for _, ident := range *ids {
		clauses = append(clauses, recattrs.IdentityConstraint(ident))
	}
	recs, err := d.b.records.QueryUserRecords(d.b.asDaemon(ctx, "scim: identity uniqueness"),
		&htcondor.UserRecordQueryOptions{
			Constraint: strings.Join(clauses, " || "),
			Projection: []string{"User", recattrs.SignInIdentities},
		})
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.Ad == nil {
			continue
		}
		user, _ := r.Ad.EvaluateAttrString("User")
		if user == self {
			continue
		}
		for _, ident := range *ids {
			if recattrs.HasIdentity(r.Ad, ident) {
				return errorf(http.StatusConflict, ScimTypeUniqueness, "the identity %q is already mapped to %s", ident, user)
			}
		}
	}
	return nil
}

// effectiveLevels is what u may be minted: its narrowing, or READ and WRITE.
func effectiveLevels(u *User) []string {
	if u.Levels == nil {
		return []string{"READ", "WRITE"}
	}
	return u.Levels
}

// explicitOsUserAllowed refuses an explicit osUser for user id that another
// record already runs jobs as, or that the server's CheckOsUser refuses.
func (d *APDirectory) explicitOsUserAllowed(ctx context.Context, id, osUser string) error {
	if d.checkOsUser != nil {
		if err := d.checkOsUser(ctx, osUser); err != nil {
			var se *Error
			if errors.As(err, &se) {
				return se
			}
			return errorf(http.StatusBadRequest, ScimTypeInvalidValue, "osUser %q: %v", osUser, err)
		}
	}
	recs, err := d.b.records.QueryUserRecords(d.b.asDaemon(ctx, "scim: osUser uniqueness"),
		&htcondor.UserRecordQueryOptions{Constraint: "true", Projection: []string{"User", "OsUser"}})
	if err != nil {
		return err
	}
	self := d.b.fullUser(id)
	for _, r := range recs {
		if r.Ad == nil {
			continue
		}
		held, _ := r.Ad.EvaluateAttrString("OsUser")
		if at := strings.IndexByte(held, '@'); at > 0 {
			held = held[:at]
		}
		if user, _ := r.Ad.EvaluateAttrString("User"); held == osUser && user != self {
			return errorf(http.StatusConflict, ScimTypeUniqueness, "osUser %q is already the account of %s", osUser, user)
		}
	}
	return nil
}

// creationAttrs is the creation metadata of a record SCIM creates: now,
// and the SCIM credential that asked. Only a new record gets them; no edit
// writes them.
func (d *APDirectory) creationAttrs(ctx context.Context) htcondor.UserRecordAttrs {
	by := "scim"
	if c := writeCallerFrom(ctx); c.Credential != "" {
		by += ":" + c.Credential
	}
	return htcondor.UserRecordAttrs{recattrs.CreateTime: d.b.fresh.now().Unix(), recattrs.CreatedBy: by}
}
