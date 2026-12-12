package httpserver

// The SCIM scopes. Each names the /scim/v2/ endpoint and carries no
// identity: a credential holding one cannot act as its holder anywhere else.
//
// Neither is advertised in any scopes_supported (some command-line OAuth2
// clients request every scope a server advertises), and neither is
// requestable by a CIMD client or by dynamic registration. An administrator
// mints an API key with one, or registers a client that names one; the
// grant goes only to an administrator, and every request on /scim/v2/
// checks again that the key's creator or the token's subject still is one.
const (
	scopeSCIMRead  = "scim:read"
	scopeSCIMWrite = "scim:write"
)

// adminRegisteredOnlyScopes are scopes a client may hold only when an
// administrator (or an administrator's own integration) registered it.
// Dynamic registration refuses them.
var adminRegisteredOnlyScopes = map[string]bool{
	scopeSCIMRead:  true,
	scopeSCIMWrite: true,
}

// scimScopeAllowed reports whether a user with userGroups may be granted a
// SCIM scope: only a member of the administrator group. With no
// administrator group configured, nobody may.
func (s *Handler) scimScopeAllowed(userGroups []string) bool {
	return s.webuiAdminGroups != nil && s.webuiAdminGroups.configured() && s.webuiAdminGroups.allows(userGroups)
}
