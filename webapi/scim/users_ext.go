package scim

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The User extension's account attributes: identities, defaultProject,
// levels and osUser, kept on the owner record under recattrs' names, and
// provisional and provisionalExpires, which are read-only.

// maxIdentities bounds how many sign-in identities one account may list.
const maxIdentities = 64

// osUserRE is what an explicit osUser may be: a POSIX-portable login name.
var osUserRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9._-]{0,63}$`)

// reservedOsUsers are the accounts osUser may never name.
var reservedOsUsers = map[string]bool{"root": true, "condor": true, "condor_pool": true, "nobody": true}

// projectNameRE is what a default project may be: the placement token
// path's characters (Unicode letters, digits, _ and -), at most 64.
var projectNameRE = regexp.MustCompile(`^[\p{L}\p{N}\p{M}\p{Pc}-]{1,64}$`)

// asStringList reads a multi-valued attribute of strings.
func asStringList(v any, attr string) ([]string, *Error) {
	if v == nil {
		return []string{}, nil
	}
	list, ok := v.([]any)
	if !ok {
		// A single value where a list is expected is taken as a list of
		// one, as provisioning clients send for a one-element add.
		list = []any{v}
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		if m, ok := e.(map[string]any); ok {
			// A complex value {"value": "..."}.
			e, _ = lookupKey(m, "value")
		}
		s, err := asString(e, attr)
		if err != nil {
			return nil, err
		}
		if s == "" {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s may not hold an empty string", attr)
		}
		out = append(out, s)
	}
	return out, nil
}

func checkIdentities(ids []string) ([]string, *Error) {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) != id {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "identity %q has leading or trailing space", id)
		}
		id = recattrs.NormalizeIdentity(id)
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) > maxIdentities {
		return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "at most %d identities", maxIdentities)
	}
	return out, nil
}

func checkLevels(levels []string) ([]string, *Error) {
	for _, l := range levels {
		if !recattrs.IsMintableLevel(strings.TrimSpace(l)) {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "levels may hold READ and WRITE only, not %q", l)
		}
	}
	return recattrs.NormalizeLevels(levels), nil
}

func checkDefaultProject(v any) (string, *Error) {
	s, err := asString(v, "defaultProject")
	if err != nil {
		return "", err
	}
	if s != "" && !projectNameRE.MatchString(s) {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue,
			"defaultProject %q is not a project name (letters, digits, _ and -, at most 64)", s)
	}
	return s, nil
}

// checkOsUser validates an explicit osUser, or OsUserPool.
func checkOsUser(v any) (string, *Error) {
	s, err := asString(v, "osUser")
	if err != nil {
		return "", err
	}
	if s == "" || s == OsUserPool {
		return s, nil
	}
	if !osUserRE.MatchString(s) {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "osUser %q is not an account name", s)
	}
	if reservedOsUsers[strings.ToLower(s)] {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "osUser %q is reserved", s)
	}
	return s, nil
}

// applyUserExtAttr applies one extension attribute of a request: a POST or
// PUT body's (op "replace"), or a PATCH operation's. It reports whether it
// knew the attribute.
func applyUserExtAttr(uw *UserWrite, attr string, v any, op string) (bool, *Error) {
	set := op != "remove"
	switch strings.ToLower(attr) {
	case "identities":
		var ids []string
		if set {
			list, err := asStringList(v, "identities")
			if err != nil {
				return true, err
			}
			ids = list
			if op == "add" {
				base := uw.curIdentities
				if uw.Identities != nil {
					base = *uw.Identities
				}
				ids = append(slices.Clone(base), list...)
			}
		}
		ids, err := checkIdentities(ids)
		if err != nil {
			return true, err
		}
		uw.Identities = &ids
	case "defaultproject":
		p := ""
		if set {
			s, err := checkDefaultProject(v)
			if err != nil {
				return true, err
			}
			p = s
		}
		uw.DefaultProject = &p
	case "levels":
		// Removing levels restores the default, READ and WRITE.
		levels := []string{"READ", "WRITE"}
		if set {
			list, err := asStringList(v, "levels")
			if err != nil {
				return true, err
			}
			if levels, err = checkLevels(list); err != nil {
				return true, err
			}
		}
		uw.Levels = &levels
	case "osuser":
		if !set {
			return true, errorf(http.StatusBadRequest, ScimTypeMutability, "osUser cannot be removed")
		}
		s, err := checkOsUser(v)
		if err != nil {
			return true, err
		}
		uw.OsUser = s
	case "access":
		var grants []AccessGrant
		if set {
			list, err := asAccessList(v)
			if err != nil {
				return true, err
			}
			grants = list
			if op == "add" {
				base := uw.curAccess
				if uw.Access != nil {
					base = *uw.Access
				}
				grants = mergeAccess(base, list)
			}
		}
		if grants == nil {
			grants = []AccessGrant{}
		}
		uw.Access = &grants
	case "provisional", "provisionalexpires", "aps", "created", "createdby", "approved", "approvedby":
		if op == "body" {
			// Read-only attributes echoed in a full representation.
			return true, nil
		}
		return true, errorf(http.StatusBadRequest, ScimTypeMutability, "%s is read-only", attr)
	default:
		return false, nil
	}
	return true, nil
}

// refuseOsUserChange answers 400 when a write to an existing user names an
// osUser other than its current one: osUser is set when the account is
// created and not after.
func refuseOsUserChange(cur *User, uw UserWrite) *Error {
	if uw.OsUser == "" || uw.OsUser == cur.OsUser {
		return nil
	}
	return errorf(http.StatusBadRequest, ScimTypeMutability, "osUser is set when the user is created and cannot change")
}

// asAccessList reads the extension's access: a list of {group, expires},
// expires an RFC 3339 time or absent.
func asAccessList(v any) ([]AccessGrant, *Error) {
	list, ok := v.([]any)
	if !ok {
		list = []any{v}
	}
	out := make([]AccessGrant, 0, len(list))
	for _, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "access entries are objects with group and expires")
		}
		gv, _ := lookupKey(m, "group")
		g, err := asString(gv, "access.group")
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(strings.ToLower(g), "access:") {
			return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "access group %q is not in the access: namespace", g)
		}
		grant := AccessGrant{Group: g}
		if ev, ok := lookupKey(m, "expires"); ok && ev != nil {
			es, err := asString(ev, "access.expires")
			if err != nil {
				return nil, err
			}
			t, perr := time.Parse(time.RFC3339, es)
			if perr != nil {
				return nil, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "access.expires %q is not an RFC 3339 time", es)
			}
			grant.Expires = t
		}
		out = mergeAccess(out, []AccessGrant{grant})
	}
	return out, nil
}

// mergeAccess is base with add applied: a group in both takes add's expiry.
func mergeAccess(base, add []AccessGrant) []AccessGrant {
	out := slices.Clone(base)
	for _, a := range add {
		i := slices.IndexFunc(out, func(b AccessGrant) bool { return strings.EqualFold(b.Group, a.Group) })
		if i >= 0 {
			out[i] = a
		} else {
			out = append(out, a)
		}
	}
	return out
}
