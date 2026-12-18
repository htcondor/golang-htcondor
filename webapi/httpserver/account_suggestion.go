package httpserver

import (
	"context"
	"errors"
	"strconv"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// accountSuggestionTries is how many names a suggestion tries: the base
// name, then base2 up to this.
const accountSuggestionTries = 100

// accountBaseNameMax is the longest base name suggested, in bytes.
const accountBaseNameMax = 32

// accountBaseName is the account name suggested from local, the part of an
// identity or email before its last "@": lower-cased, keeping only a-z,
// 0-9, ".", "_" and "-", cut to accountBaseNameMax, with no leading or
// trailing ".", "_" or "-". "" when nothing is left.
func accountBaseName(local string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(local) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	name := strings.Trim(b.String(), "._-")
	if len(name) > accountBaseNameMax {
		name = strings.TrimRight(name[:accountBaseNameMax], "._-")
	}
	return name
}

// localPart is the part of s before its last "@", or "" when s has none.
func localPart(s string) string {
	if at := strings.LastIndex(s, "@"); at > 0 {
		return s[:at]
	}
	return ""
}

// accountSuggester suggests the account for access requests, reading the
// account directory at most once, and only when a suggestion needs it.
// It serves one HTTP request; it is not safe for concurrent use.
type accountSuggester struct {
	h   *Handler
	ctx context.Context
	// read is set once the directory was read; names is then the account
	// names in it, lower-cased and without their domain, or nil when it
	// could not be read.
	read  bool
	names map[string]bool
}

func (h *Handler) newAccountSuggester(ctx context.Context) *accountSuggester {
	return &accountSuggester{h: h, ctx: ctx}
}

// forRequest is the account suggested for req, a pending request for
// access; "" for any other request, or when none can be suggested.
func (a *accountSuggester) forRequest(req *placementAccessRequest) string {
	if a == nil || req == nil || req.Status != accessRequestPending || req.Kind == accessRequestKindJoin {
		return ""
	}
	return a.suggest(req.Identity, req.Email)
}

// suggest is the account suggested for a request by identity, whose email
// is email, always in UID_DOMAIN:
//
//   - for an identity in a domain listed in
//     HTTP_API_PLACEMENT_PREFILL_DOMAINS, its base name (accountBaseName),
//     whether or not that account exists;
//   - otherwise the base name of the identity, else of the email, with 2,
//     3, ... appended until no account in the directory has that name in
//     any domain. When the directory cannot be read, the base name as it
//     is.
//
// "" when UID_DOMAIN is unset, when neither gives a base name, or when no
// name is free.
func (a *accountSuggester) suggest(identity, email string) string {
	h := a.h
	if h.uidDomain == "" {
		return ""
	}
	if at := strings.LastIndex(identity, "@"); at > 0 && h.placementOnboard.prefillDomains[strings.ToLower(identity[at+1:])] {
		if base := accountBaseName(identity[:at]); base != "" {
			account := base + "@" + h.uidDomain
			if h.checkPlacementAccountName(account) != nil {
				return ""
			}
			return account
		}
	}
	base := accountBaseName(localPart(identity))
	if base == "" {
		base = accountBaseName(localPart(email))
	}
	if base == "" {
		return ""
	}
	taken := a.taken()
	for n := 1; n <= accountSuggestionTries; n++ {
		name := base
		if n > 1 {
			name += strconv.Itoa(n)
		}
		account := name + "@" + h.uidDomain
		if taken[name] || h.checkPlacementAccountName(account) != nil {
			continue
		}
		return account
	}
	return ""
}

// taken is the account names in the directory, read on first use; nil
// when it could not be read.
func (a *accountSuggester) taken() map[string]bool {
	if !a.read {
		a.read = true
		names, err := a.h.directoryAccountNames(a.ctx)
		if err != nil {
			a.h.logger.Warn(logging.DestinationHTTP, "Could not read the account directory to suggest a free account name", "error", err)
		}
		a.names = names
	}
	return a.names
}

// directoryAccountNames is every account name in the account directory
// (HTTP_API_ACCOUNT_DIRECTORY), lower-cased and without its domain.
func (h *Handler) directoryAccountNames(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	add := func(account string) {
		if name, _, _ := strings.Cut(account, "@"); name != "" {
			out[strings.ToLower(name)] = true
		}
	}
	if h.accountDirectory == AccountDirectoryRecords {
		records := h.placementRecords()
		if records == nil {
			return nil, errNoSchedd
		}
		recs, err := records.QueryUserRecords(htcondor.WithDaemonCredential(ctx, "access requests: account names"),
			&htcondor.UserRecordQueryOptions{Constraint: "true", Projection: []string{"User"}})
		if err != nil {
			return nil, err
		}
		for i := range recs {
			if u := recs[i].User; u != "" {
				add(u)
			} else {
				add(recordString(recs[i], "User"))
			}
		}
		return out, nil
	}
	if h.placementd == nil {
		return nil, errors.New("no condor_placementd is configured")
	}
	objs, err := h.placementd.Query(htcondor.WithDaemonCredential(ctx, "placementd: admin-gated, authorizes this access point"),
		htcondor.PlacementQuery{TargetType: htcondor.PlacementTargetAccount, Projection: []string{"Name"}})
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		if o.Account != nil {
			add(o.Account.Name)
		}
	}
	return out, nil
}
