package httpserver

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/scim"
)

// scimAccess serves the SCIM User extension's access: the database access
// groups (access_groups.go). Writes are an administrator's, made through a
// SCIM credential, and audited with the role "scim".
type scimAccess struct{ h *Handler }

var _ scim.AccessGroups = scimAccess{}

func (a scimAccess) AccessOf(ctx context.Context, user string) ([]scim.AccessGrant, error) {
	ms, err := a.h.accessMembershipsOf(ctx, user)
	if err != nil {
		return nil, err
	}
	now := a.h.access.clock()
	var out []scim.AccessGrant
	for i := range ms {
		if ms[i].current(now) {
			out = append(out, scim.AccessGrant{Group: ms[i].Group, Expires: ms[i].ExpiresAt})
		}
	}
	return out, nil
}

func (a scimAccess) SetAccess(ctx context.Context, user string, want []scim.AccessGrant) error {
	c := scim.WriteCallerFrom(ctx)
	by := accessActor{Name: c.Holder, Role: "scim"}
	held, err := a.AccessOf(ctx, user)
	if err != nil {
		return err
	}
	for _, g := range want {
		if _, err := a.h.grantAccess(ctx, by, g.Group, user, g.Expires, ""); err != nil {
			return scimAccessError(g.Group, err)
		}
	}
	for _, g := range held {
		keep := false
		for _, w := range want {
			keep = keep || strings.EqualFold(w.Group, g.Group)
		}
		if !keep {
			if err := a.h.revokeAccess(ctx, by, g.Group, user); err != nil && !errors.Is(err, errAccessNotMember) {
				return scimAccessError(g.Group, err)
			}
		}
	}
	return nil
}

// scimAccessError is a membership error as a SCIM error.
func scimAccessError(group string, err error) error {
	var tooLong errAccessTooLong
	switch {
	case errors.Is(err, errAccessNoGroup):
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue, Detail: "no access group " + group}
	case errors.Is(err, errAccessBadName), errors.Is(err, errAccessPast), errors.As(err, &tooLong):
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue, Detail: group + ": " + err.Error()}
	}
	return err
}

// scimPoolError is a generic account assignment error as a SCIM error.
func scimPoolError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errPoolExhausted):
		return &scim.Error{Status: http.StatusConflict, Detail: err.Error()}
	case errors.Is(err, errNoPool), errors.Is(err, errNotFree):
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue, Detail: err.Error()}
	}
	return err
}

// ListAccessGroups implements scim.AccessGroupDirectory: the provisional
// group and every standing group, each with its current members.
func (a scimAccess) ListAccessGroups(ctx context.Context) ([]scim.AccessGroupInfo, error) {
	h := a.h
	groups := []scim.AccessGroupInfo{{Name: h.access.provisionalGroup}}
	rows, err := h.db.QueryContext(ctx, `SELECT name, description FROM access_groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var g scim.AccessGroupInfo
		if rows.Scan(&g.Name, &g.Description) == nil && !strings.EqualFold(g.Name, h.access.provisionalGroup) {
			groups = append(groups, g)
		}
	}
	_ = rows.Close()
	ms, err := h.queryAccessMemberships(ctx, `state = ?`, accessActive)
	if err != nil {
		return nil, err
	}
	now := h.access.clock()
	for i := range groups {
		for j := range ms {
			if strings.EqualFold(ms[j].Group, groups[i].Name) && ms[j].current(now) {
				groups[i].Members = append(groups[i].Members, scim.AccessGroupMember{User: ms[j].Account, Expires: ms[j].ExpiresAt})
			}
		}
	}
	return groups, nil
}

// CreateAccessGroup implements scim.AccessGroupDirectory.
func (a scimAccess) CreateAccessGroup(ctx context.Context, name, description string) error {
	h := a.h
	if strings.EqualFold(name, h.access.provisionalGroup) {
		return &scim.Error{Status: http.StatusConflict, ScimType: scim.ScimTypeUniqueness, Detail: name + " always exists"}
	}
	if !accessNameRE.MatchString(name) {
		return &scim.Error{Status: http.StatusBadRequest, ScimType: scim.ScimTypeInvalidValue, Detail: errAccessBadName.Error()}
	}
	c := scim.WriteCallerFrom(ctx)
	_, err := h.db.ExecContext(ctx, `INSERT INTO access_groups (name, description, created_by, created_at) VALUES (?, ?, ?, ?)`,
		name, description, c.Holder, h.access.clock().Unix())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return &scim.Error{Status: http.StatusConflict, ScimType: scim.ScimTypeUniqueness, Detail: "group " + name + " already exists"}
	}
	return err
}

// SetAccessGroupMembers implements scim.AccessGroupDirectory.
func (a scimAccess) SetAccessGroupMembers(ctx context.Context, name string, want []scim.AccessGroupMember) error {
	h := a.h
	c := scim.WriteCallerFrom(ctx)
	by := accessActor{Name: c.Holder, Role: "scim"}
	ms, err := h.queryAccessMemberships(ctx, `group_name = ? AND state = ?`, name, accessActive)
	if err != nil {
		return err
	}
	now := h.access.clock()
	for _, m := range want {
		held := false
		for i := range ms {
			held = held || (ms[i].Account == m.User && ms[i].current(now))
		}
		if held {
			continue
		}
		if _, err := h.grantAccess(ctx, by, name, m.User, m.Expires, ""); err != nil {
			return scimAccessError(name, err)
		}
	}
	for i := range ms {
		keep := false
		for _, m := range want {
			keep = keep || m.User == ms[i].Account
		}
		if !keep && ms[i].current(now) {
			if err := h.revokeAccess(ctx, by, name, ms[i].Account); err != nil && !errors.Is(err, errAccessNotMember) {
				return scimAccessError(name, err)
			}
		}
	}
	return nil
}

// DeleteAccessGroup implements scim.AccessGroupDirectory: every membership
// ends, then the group goes. The provisional group is never deleted.
func (a scimAccess) DeleteAccessGroup(ctx context.Context, name string) error {
	h := a.h
	if strings.EqualFold(name, h.access.provisionalGroup) {
		return &scim.Error{Status: http.StatusConflict, ScimType: scim.ScimTypeMutability, Detail: "the provisional group cannot be deleted"}
	}
	if err := a.SetAccessGroupMembers(ctx, name, nil); err != nil {
		return err
	}
	_, err := h.db.ExecContext(ctx, `DELETE FROM access_groups WHERE name = ?`, name)
	return err
}

// scimProjectDetails serves each project member's role and expiry.
type scimProjectDetails struct{ h *Handler }

func (p scimProjectDetails) MemberDetails(ctx context.Context, project string) (map[string]scim.MemberDetail, error) {
	ms, err := p.h.projectMeta(ctx, `project = ?`, project)
	if err != nil {
		return nil, err
	}
	out := map[string]scim.MemberDetail{}
	for _, m := range ms {
		out[m.Account] = scim.MemberDetail{Role: m.Role, Expires: m.ExpiresAt}
	}
	return out, nil
}
