package scim

import (
	"context"
	"path"
	"strings"
)

// ProtectedAccounts are accounts SCIM must not create, enable, disable or
// delete: the system's own and service accounts, whose state belongs to an
// administrator.
type ProtectedAccounts struct {
	// Domain qualifies an id, so Names and Globs may be written either
	// way: "condor" or "condor@example.edu".
	Domain string
	// Names are exact account names.
	Names []string
	// Globs are shell patterns (path.Match) over the account name and the
	// qualified name.
	Globs []string
}

// Why returns why id is protected, or "".
func (p ProtectedAccounts) Why(id string) string {
	full := id + "@" + p.Domain
	for _, n := range p.Names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if strings.EqualFold(n, id) || strings.EqualFold(n, full) {
			return "a system or service account"
		}
	}
	for _, g := range p.Globs {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		for _, cand := range []string{id, full} {
			if ok, err := path.Match(strings.ToLower(g), strings.ToLower(cand)); err == nil && ok {
				return "listed as protected (" + g + ")"
			}
		}
	}
	return ""
}

// Check adapts Why to Config.Protected.
func (p ProtectedAccounts) Check(_ context.Context, id string) string { return p.Why(id) }
