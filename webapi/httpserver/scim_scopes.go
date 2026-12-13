package httpserver

import (
	"fmt"
	"slices"
	"time"
)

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

// scimScopeMixError reports a request that asks for a SCIM scope together
// with any scope other than openid and the other SCIM scope: a SCIM grant is
// for the directory and nothing else, as a placement grant is for placement.
func scimScopeMixError(scopes []string) bool {
	has := false
	other := false
	for _, s := range scopes {
		switch s {
		case scopeSCIMRead, scopeSCIMWrite:
			has = true
		case "openid", "":
		default:
			other = true
		}
	}
	return has && other
}

// holdsSCIMScope reports whether scopes include a SCIM scope.
func holdsSCIMScope(scopes []string) bool {
	return slices.Contains(scopes, scopeSCIMRead) || slices.Contains(scopes, scopeSCIMWrite)
}

// DefaultSCIMAPIKeyMaxLifetime is HTTP_API_SCIM_API_KEY_MAX_LIFETIME's
// default.
const DefaultSCIMAPIKeyMaxLifetime = 90 * 24 * time.Hour

// scimKeyMaxLifetime is the longest an API key carrying a SCIM scope may
// live.
func (s *Handler) scimKeyMaxLifetime() time.Duration {
	if s.scimConfig.APIKeyMaxLifetime > 0 {
		return s.scimConfig.APIKeyMaxLifetime
	}
	return DefaultSCIMAPIKeyMaxLifetime
}

// validateSCIMKeyExpiry requires an API key carrying a SCIM scope to expire,
// within the maximum lifetime of its creation.
func validateSCIMKeyExpiry(scopes []string, created time.Time, expires *time.Time, maxLife time.Duration) error {
	if !holdsSCIMScope(scopes) {
		return nil
	}
	if expires == nil {
		return fmt.Errorf("an API key carrying %s or %s must have expires_at, at most %s ahead", scopeSCIMRead, scopeSCIMWrite, maxLife)
	}
	if expires.Sub(created) > maxLife {
		return fmt.Errorf("an API key carrying %s or %s may live at most %s (HTTP_API_SCIM_API_KEY_MAX_LIFETIME)", scopeSCIMRead, scopeSCIMWrite, maxLife)
	}
	return nil
}
