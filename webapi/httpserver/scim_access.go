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
