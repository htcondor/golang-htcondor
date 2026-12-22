package httpserver

import (
	"slices"
)

// clientScopeOption is one scope the admin page's create form offers, with
// the text it is shown with.
type clientScopeOption struct {
	Scope       string `json:"scope"`
	Description string `json:"description"`
	// Default is whether a client created without a scope list gets it.
	Default bool `json:"default"`
	// Restriction says who a grant of the scope goes to, when that is
	// narrower than whoever signs in through the client.
	Restriction string `json:"restriction,omitempty"`
	// OnlyWith is, for a scope that must be requested on its own, the
	// scopes a request holding it may also name. The authorization, device
	// and token endpoints refuse any other combination.
	OnlyWith []string `json:"only_with,omitempty"`
}

// clientScopeAdminText is how the create form describes each scope it
// offers. Written for the operator registering a client, which is why it is
// not getScopeDescription: that text is addressed to the user consenting.
var clientScopeAdminText = map[string]struct{ description, restriction string }{
	"openid":          {description: "Signs the user in (OpenID Connect)."},
	"profile":         {description: "Accepted for OpenID Connect clients that ask for it; grants nothing."},
	"email":           {description: "Accepted for OpenID Connect clients that ask for it; grants nothing."},
	"offline_access":  {description: "Keeps access going with refresh tokens, without the user signing in again."},
	"mcp:read":        {description: "Read the user's jobs."},
	"mcp:write":       {description: "Submit and change the user's jobs."},
	scopeAnyUserRead:  {description: "Read every user's jobs.", restriction: "Granted only to users allowed to read every user's jobs."},
	scopeAnyUserWrite: {description: "Change every user's jobs: remove, hold, release, edit.", restriction: "Granted only to users allowed to change every user's jobs."},
	condorScopeRead:   {description: "HTCondor READ authorization in the tokens the client gets."},
	condorScopeWrite:  {description: "HTCondor WRITE authorization in the tokens the client gets.", restriction: "Granted under the same group rule as mcp:write."},
	identityScope:     {description: "Tells the client the user's account name and nothing else."},
	scopeSCIMRead:     {description: "Read the access point's user and project directory.", restriction: "Granted only to administrators."},
	scopeSCIMWrite:    {description: "Change the access point's user and project directory.", restriction: "Granted only to administrators."},
}

// scopeRequestedOnlyWith lists, for each scope that must be requested on its
// own, the scopes a request may name beside it. It restates
// identityScopeMixError and scimScopeMixError for display; a test holds the
// two to the same answer.
var scopeRequestedOnlyWith = map[string][]string{
	identityScope:  {"openid"},
	scopeSCIMRead:  {"openid", scopeSCIMWrite},
	scopeSCIMWrite: {"openid", scopeSCIMRead},
}

// offeredAtCreation reports whether the create form offers a supported
// scope. idTokenScope and projectScopeRoot are held or not according to the
// client's idtoken_allowed setting, whatever it registered (withIDTokenScope),
// and a superseded spelling is offered under its newer name.
func offeredAtCreation(scope string) bool {
	if scope == idTokenScope || scope == projectScopeRoot {
		return false
	}
	_, superseded := supersededScopes[scope]
	return !superseded
}

// clientScopeOptions is the scopes the admin create form offers: the
// defaults first, in defaultClientScopes' order, then the rest sorted.
func clientScopeOptions() []clientScopeOption {
	rest := make([]string, 0, len(supportedClientScopes))
	for scope := range supportedClientScopes {
		if offeredAtCreation(scope) && !slices.Contains(defaultClientScopes, scope) {
			rest = append(rest, scope)
		}
	}
	slices.Sort(rest)

	order := append(slices.Clone(defaultClientScopes), rest...)
	out := make([]clientScopeOption, 0, len(order))
	for _, scope := range order {
		text, ok := clientScopeAdminText[scope]
		if !ok {
			text.description = getScopeDescription(scope)
		}
		out = append(out, clientScopeOption{
			Scope:       scope,
			Description: text.description,
			Default:     slices.Contains(defaultClientScopes, scope),
			Restriction: text.restriction,
			OnlyWith:    slices.Clone(scopeRequestedOnlyWith[scope]),
		})
	}
	return out
}
