// Package usertemplate expands the per-user placeholders an operator
// may write in a configured path, such as /chtc/staging/{initial}/{user}.
//
// A site whose storage is laid out per user cannot be described by a
// fixed prefix, so the configuration is a template. The caller comes
// from authentication, never from the request, so nobody can aim the
// expansion at somebody else's directory; it is validated anyway,
// because the result becomes part of a path.
package usertemplate

import (
	"errors"
	"fmt"
	"strings"
)

// The placeholders a template may contain.
const (
	User    = "{user}"
	Initial = "{initial}"
)

// ErrNoCaller is a per-user template expanded for nobody.
var ErrNoCaller = errors.New("is per-user but the caller could not be identified")

// PerUser reports whether tmpl names the caller.
func PerUser(tmpl string) bool {
	return strings.Contains(tmpl, User) || strings.Contains(tmpl, Initial)
}

// Check reports a template that no caller could expand: one with a
// brace that is not a known placeholder. A leftover "{netid}" would
// otherwise become part of a path and look like it worked.
func Check(tmpl string) error {
	rest := strings.ReplaceAll(strings.ReplaceAll(tmpl, User, ""), Initial, "")
	if i := strings.IndexAny(rest, "{}"); i >= 0 {
		return fmt.Errorf("contains an unknown placeholder at %q; only %s and %s are substituted",
			rest[i:], User, Initial)
	}
	return nil
}

// Expand substitutes owner into tmpl. A template with no placeholder is
// returned unchanged and needs no owner.
func Expand(tmpl, owner string) (string, error) {
	if err := Check(tmpl); err != nil {
		return "", err
	}
	if !PerUser(tmpl) {
		return tmpl, nil
	}
	if owner == "" {
		return "", ErrNoCaller
	}
	if err := checkOwner(owner); err != nil {
		return "", err
	}
	out := strings.ReplaceAll(tmpl, User, owner)
	return strings.ReplaceAll(out, Initial, strings.ToLower(owner[:1])), nil
}

// checkOwner rejects a name that would not be safe as one path
// component.
func checkOwner(owner string) error {
	if strings.ContainsAny(owner, "/\\") {
		return fmt.Errorf("cannot be expanded for %q, whose name contains a path separator", owner)
	}
	// "." alone, and '%' or ';' that a server could decode or cut into
	// a dot segment, are no user's name.
	if strings.Contains(owner, "..") || owner == "." || strings.ContainsAny(owner, "%;") {
		return fmt.Errorf("cannot be expanded for %q, whose name is not a usable path component", owner)
	}
	for _, r := range owner {
		if r < 0x20 || r == 0x7f || r == '{' || r == '}' {
			return fmt.Errorf("cannot be expanded for %q, whose name is not a usable path component", owner)
		}
	}
	return nil
}
