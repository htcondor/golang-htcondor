package scim

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Groups on the schedd's records (HTTP_API_ACCOUNT_DIRECTORY = records).
//
// One namespace with two types, told apart by the reserved prefix and the
// extension's type:
//
//   - project: a project record. id and displayName are its Name; members
//     come from _htc_Members, description from _htc_Description, enabled
//     and disableReason from the record, and each member's role and expiry
//     (htcondor-api's database) in memberDetails. Membership writes are a
//     compare-and-set on _htc_MembersVersion: an If-Match write whose
//     version moved is 412, any other is re-read and retried.
//   - access: a database access group, access:<name>, with its members and
//     their expiry from htcondor-api's database (AccessGroups).
//
// A project record whose name is in the access: namespace (only a job can
// make one) is left out: it is neither type.

// groupTypeAttr is the attribute the type filter compares, set on the ads
// the records groups evaluate filters on.
const groupTypeAttr = "_htc_GroupType"

const (
	groupTypeProject = "project"
	groupTypeAccess  = "access"
)

// accessNameRE is what an access group's name may be.
var accessNameRE = regexp.MustCompile(`^access:[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// isAccessName reports whether name is in the access: namespace.
func isAccessName(name string) bool {
	return len(name) >= 7 && strings.EqualFold(name[:7], "access:")
}

// AccessGroupInfo is one database access group with its members.
type AccessGroupInfo struct {
	Name        string
	Description string
	// Members are full User values with their expiry.
	Members []AccessGroupMember
}

// AccessGroupMember is one member of an access group.
type AccessGroupMember struct {
	User    string
	Expires time.Time
}

// AccessGroupDirectory is htcondor-api's database access groups as SCIM
// Groups of type access.
type AccessGroupDirectory interface {
	ListAccessGroups(ctx context.Context) ([]AccessGroupInfo, error)
	CreateAccessGroup(ctx context.Context, name, description string) error
	// SetAccessGroupMembers moves the group's members to want: listed
	// users are granted it (with no expiry, the provisional default for
	// the provisional group), unlisted ones end.
	SetAccessGroupMembers(ctx context.Context, name string, want []AccessGroupMember) error
	DeleteAccessGroup(ctx context.Context, name string) error
}

// ProjectMemberDetails is htcondor-api's per-member metadata of projects.
type ProjectMemberDetails interface {
	// MemberDetails is each member's role and expiry, by full User value.
	MemberDetails(ctx context.Context, project string) (map[string]MemberDetail, error)
}

// recordGroups is the records half of APDirectory's Groups.
type recordGroups struct {
	access  AccessGroupDirectory
	details ProjectMemberDetails
}

func (d *APDirectory) recordProjects(ctx context.Context) ([]*classad.ClassAd, error) {
	recs, err := d.b.records.QueryProjectRecords(d.b.asDaemon(ctx, "scim: project records"),
		&htcondor.UserRecordQueryOptions{Constraint: "true"})
	if err != nil {
		return nil, err
	}
	out := make([]*classad.ClassAd, 0, len(recs))
	for _, r := range recs {
		if r.Ad == nil {
			continue
		}
		if n, _ := r.Ad.EvaluateAttrString("Name"); n == "" || isAccessName(n) {
			continue
		}
		out = append(out, r.Ad)
	}
	return out, nil
}

// groupFromRecord maps a project record to a Group.
func (d *APDirectory) groupFromRecord(ctx context.Context, ad *classad.ClassAd) (*Group, error) {
	name, _ := ad.EvaluateAttrString("Name")
	g := &Group{ID: name, Type: groupTypeProject}
	applyProjectRecord(g, ad)
	g.Description, _ = ad.EvaluateAttrString(recattrs.Description)
	if v, ok := ad.EvaluateAttrInt(recattrs.MembersVersion); ok {
		g.membersVersion, g.hasVersion = v, true
	}
	var members []string
	for _, u := range recattrs.MembersOf(ad) {
		if id, ok := localName(u, d.b.domain); ok {
			members = append(members, id)
		}
	}
	g.Members = sortedUnique(members)
	if d.rg.details != nil {
		details, err := d.rg.details.MemberDetails(ctx, name)
		if err != nil {
			return nil, err
		}
		for _, id := range g.Members {
			if det, ok := details[d.b.fullUser(id)]; ok {
				det.Value = id
				g.MemberDetails = append(g.MemberDetails, det)
			}
		}
	}
	return g, nil
}

// groupFromAccess maps an access group to a Group.
func (d *APDirectory) groupFromAccess(a AccessGroupInfo) *Group {
	g := &Group{ID: a.Name, Type: groupTypeAccess, Description: a.Description, Enabled: true}
	for _, m := range a.Members {
		id, ok := localName(m.User, d.b.domain)
		if !ok {
			continue
		}
		g.Members = append(g.Members, id)
		g.MemberDetails = append(g.MemberDetails, MemberDetail{Value: id, Expires: m.Expires})
	}
	sort.Strings(g.Members)
	sort.Slice(g.MemberDetails, func(i, j int) bool { return g.MemberDetails[i].Value < g.MemberDetails[j].Value })
	return g
}

// groupAd is what a filter is evaluated on: the project's record, or a
// record-shaped ad for an access group, each with its type.
func groupAd(g *Group, rec *classad.ClassAd) *classad.ClassAd {
	ad := classad.New()
	if rec != nil {
		if cp, err := classad.Parse(rec.String()); err == nil {
			ad = cp
		}
	} else {
		ad.InsertAttrString("Name", g.ID)
		e := int64(1)
		if !g.Enabled {
			e = 0
		}
		ad.InsertAttr("Enabled", e)
	}
	ad.InsertAttrString("MyType", "Project")
	ad.InsertAttrString(groupTypeAttr, g.Type)
	return ad
}

func (d *APDirectory) listRecordGroups(ctx context.Context, q Query) ([]*Group, error) {
	var exprs []*classad.Expr
	for _, text := range []string{q.Filter, q.Constraint} {
		if text == "" {
			continue
		}
		e, err := classad.ParseExpr(text)
		if err != nil {
			return nil, invalidFilter("the filter does not parse: %v", err)
		}
		exprs = append(exprs, e)
	}
	keep := func(ad *classad.ClassAd) bool {
		for _, e := range exprs {
			if b, err := e.Eval(ad).BoolValue(); err != nil || !b {
				return false
			}
		}
		return true
	}
	ads, err := d.recordProjects(ctx)
	if err != nil {
		return nil, err
	}
	var out []*Group
	for _, ad := range ads {
		g, err := d.groupFromRecord(ctx, ad)
		if err != nil {
			return nil, err
		}
		if keep(groupAd(g, ad)) {
			out = append(out, g)
		}
	}
	if d.rg.access != nil {
		groups, err := d.rg.access.ListAccessGroups(ctx)
		if err != nil {
			return nil, err
		}
		for _, a := range groups {
			g := d.groupFromAccess(a)
			if keep(groupAd(g, nil)) {
				out = append(out, g)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (d *APDirectory) getRecordGroup(ctx context.Context, id string) (*Group, error) {
	if isAccessName(id) {
		if d.rg.access == nil {
			return nil, errNotFound("Group", id)
		}
		groups, err := d.rg.access.ListAccessGroups(ctx)
		if err != nil {
			return nil, err
		}
		for _, a := range groups {
			if a.Name == id {
				return d.groupFromAccess(a), nil
			}
		}
		return nil, errNotFound("Group", id)
	}
	ads, err := d.recordProjects(ctx)
	if err != nil {
		return nil, err
	}
	if ad := pickProject(ads, id); ad != nil {
		return d.groupFromRecord(ctx, ad)
	}
	return nil, errNotFound("Group", id)
}

// fullMembers is ids as full User values, each required to be a user.
func (d *APDirectory) fullMembers(ctx context.Context, ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		u, err := d.lookupOwner(ctx, id)
		if err != nil {
			return nil, err
		}
		if u == nil || u.deleted {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "member %q is not a user", id)
		}
		out = append(out, d.b.fullUser(id))
	}
	return out, nil
}

func (d *APDirectory) createRecordGroup(ctx context.Context, w GroupWrite) (WriteResult, error) {
	if isAccessName(w.ID) {
		if d.rg.access == nil {
			return WriteResult{}, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "access groups are not served here")
		}
		if err := d.rg.access.CreateAccessGroup(ctx, w.ID, w.Description); err != nil {
			return WriteResult{}, err
		}
		if len(w.Members) > 0 {
			if err := d.setAccessMembers(ctx, w.ID, w.Members); err != nil {
				return WriteResult{}, err
			}
		}
		return WriteResult{Added: w.Members}, nil
	}
	if strings.ContainsRune(w.ID, ':') || !projectNameRE.MatchString(w.ID) {
		return WriteResult{}, errorf(http.StatusBadRequest, ScimTypeInvalidValue,
			"%q is not a project name (letters, digits, _ and -, at most 64)", w.ID)
	}
	if g, err := d.getRecordGroup(ctx, w.ID); err == nil && g != nil {
		return WriteResult{}, errorf(http.StatusConflict, ScimTypeUniqueness, "group %q already exists", w.ID)
	} else if err != nil && !isNotFound(err) {
		return WriteResult{}, err
	}
	members, err := d.fullMembers(ctx, w.Members)
	if err != nil {
		return WriteResult{}, err
	}
	attrs := d.creationAttrs(ctx)
	attrs[recattrs.Members], attrs[recattrs.MembersVersion] = members, 1
	if w.Description != "" {
		attrs[recattrs.Description] = w.Description
	}
	if !w.Enabled {
		attrs["DisableReason"] = disableReason(w.DisableReason, true, "")
	}
	res, err := d.records().CreateProjectRecord(d.b.asDaemon(ctx, "scim: create project"), w.ID, w.Enabled, attrs)
	if err != nil {
		return WriteResult{}, err
	}
	if err := projectRecordChanged(res, w.ID); err != nil {
		return WriteResult{}, err
	}
	return WriteResult{Added: w.Members}, nil
}

func (d *APDirectory) setAccessMembers(ctx context.Context, group string, ids []string) error {
	cur, err := d.getRecordGroup(ctx, group)
	if err != nil && !isNotFound(err) {
		return err
	}
	expires := map[string]time.Time{}
	if cur != nil {
		for _, det := range cur.MemberDetails {
			expires[det.Value] = det.Expires
		}
	}
	want := make([]AccessGroupMember, 0, len(ids))
	for _, id := range ids {
		// A member kept keeps its expiry; a new one gets the default.
		want = append(want, AccessGroupMember{User: d.b.fullUser(id), Expires: expires[id]})
	}
	return d.rg.access.SetAccessGroupMembers(ctx, group, want)
}

// projectMembersRetries is how many times an unconditional membership
// write is retried on a version that moved.
const projectMembersRetries = 5

func (d *APDirectory) updateRecordGroup(ctx context.Context, cur *Group, w GroupWrite, conditional bool) (WriteResult, error) {
	added, removed := memberDiff(cur.Members, w.Members)
	if cur.Type == groupTypeAccess {
		if w.Description != cur.Description || !w.Enabled {
			return WriteResult{}, errorf(http.StatusBadRequest, ScimTypeMutability, "an access group's description and state are set on the access groups page")
		}
		if err := d.setAccessMembers(ctx, cur.ID, w.Members); err != nil {
			return WriteResult{}, err
		}
		return WriteResult{Added: added, Removed: removed}, nil
	}
	if len(added) > 0 || len(removed) > 0 || w.Description != cur.Description {
		if err := d.casProject(ctx, cur, w, conditional); err != nil {
			return WriteResult{}, err
		}
	}
	if err := d.writeProjectRecord(ctx, cur, w); err != nil {
		return WriteResult{}, err
	}
	return WriteResult{Added: added, Removed: removed}, nil
}

// casProject writes w's members and description by compare-and-set on
// _htc_MembersVersion. A conditional write tries once, from the version
// cur was read at. An unconditional one re-reads and retries, applying
// the request's change -- the members it added and removed against cur,
// and the description when it changed it -- to the group as read again,
// so a member added or removed meanwhile is kept so.
func (d *APDirectory) casProject(ctx context.Context, cur *Group, w GroupWrite, conditional bool) error {
	added, removed := memberDiff(cur.Members, w.Members)
	g := cur
	var err error
	for attempt := 0; attempt < projectMembersRetries; attempt++ {
		if attempt > 0 {
			if g, err = d.getRecordGroup(ctx, cur.ID); err != nil {
				return err
			}
		}
		want := slices.DeleteFunc(slices.Clone(g.Members), func(m string) bool { return slices.Contains(removed, m) })
		want = sortedUnique(append(want, added...))
		members, err := d.fullMembers(ctx, want)
		if err != nil {
			return err
		}
		// Members outside this domain are kept as they are.
		full := slices.Clone(members)
		ads, err := d.recordProjects(ctx)
		if err != nil {
			return err
		}
		if ad := pickProject(ads, cur.ID); ad != nil {
			for _, u := range recattrs.MembersOf(ad) {
				if _, ok := localName(u, d.b.domain); !ok && !slices.Contains(full, u) {
					full = append(full, u)
				}
			}
		}
		cond := "TARGET." + recattrs.MembersVersion + " =?= undefined"
		if g.hasVersion {
			cond = fmt.Sprintf("TARGET.%s =?= %d", recattrs.MembersVersion, g.membersVersion)
		}
		attrs := htcondor.UserRecordAttrs{recattrs.Members: full, recattrs.MembersVersion: g.membersVersion + 1}
		if w.Description != cur.Description && w.Description != g.Description {
			if w.Description == "" {
				attrs[recattrs.Description] = nil
			} else {
				attrs[recattrs.Description] = w.Description
			}
		}
		res, err := d.records().EditUserRecordIf(d.b.asDaemon(ctx, "scim: project members"), htcondor.UserRecordProject, cur.ID, cond, attrs)
		if err != nil {
			return err
		}
		if res.NumAds > 0 {
			return nil
		}
		if conditional {
			return errPreconditionFailed
		}
	}
	return errorf(http.StatusConflict, "", "the members of %q kept changing; gave up after %d attempts", cur.ID, projectMembersRetries)
}

func memberDiff(have, want []string) (added, removed []string) {
	for _, m := range want {
		if !slices.Contains(have, m) {
			added = append(added, m)
		}
	}
	for _, m := range have {
		if !slices.Contains(want, m) {
			removed = append(removed, m)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func (d *APDirectory) deleteRecordGroup(ctx context.Context, cur *Group) (WriteResult, error) {
	if cur.Type == groupTypeAccess {
		if err := d.rg.access.DeleteAccessGroup(ctx, cur.ID); err != nil {
			return WriteResult{}, err
		}
		return WriteResult{Removed: cur.Members}, nil
	}
	rctx := d.b.asDaemon(ctx, "scim: delete project")
	_, err := d.records().DeleteUserRecord(rctx, htcondor.UserRecordProject, cur.ID, reasonDeleted)
	var uerr *htcondor.UserRecordError
	if err != nil && !errors.As(err, &uerr) {
		return WriteResult{}, err
	}
	if g, gerr := d.getRecordGroup(ctx, cur.ID); gerr == nil && g != nil {
		// Jobs still name it: disabled instead.
		if _, err := d.records().DisableUserRecord(rctx, htcondor.UserRecordProject, cur.ID, reasonDeleted); err != nil {
			return WriteResult{}, err
		}
	}
	return WriteResult{Removed: cur.Members}, nil
}

// recordUserGroups is each user's groups where the records serve them:
// the projects listing them and the access groups they hold.
func (d *APDirectory) recordUserGroups(ctx context.Context) (map[string][]string, error) {
	groups, err := d.listRecordGroups(ctx, Query{})
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, g := range groups {
		for _, m := range g.Members {
			out[m] = append(out[m], g.ID)
		}
	}
	for k := range out {
		sort.Strings(out[k])
	}
	return out, nil
}
