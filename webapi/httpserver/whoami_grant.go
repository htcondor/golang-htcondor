package httpserver

import (
	"net/http"

	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
)

// noLevelWhoAmI answers GET /api/v1/whoami, from the grant alone, for an
// access token of this server whose grant holds no HTCondor level (openid
// and the profile scopes, say): the user is the grant's, no HTCondor token
// is minted, no schedd or collector is asked and no assignment is looked
// up. It reports whether the request carried such a token.
func (s *Handler) noLevelWhoAmI(r *http.Request) (WhoAmIResponse, bool) {
	if s.oauth2Provider == nil {
		return WhoAmIResponse{}, false
	}
	bearer, err := extractBearerToken(r)
	if err != nil || bearer == "" || apikey.LooksLikeKey(bearer) {
		return WhoAmIResponse{}, false
	}
	ar, err := s.oauth2Provider.IntrospectAccessToken(r.Context(), bearer)
	if err != nil || grantHoldsCondorLevel(ar.GetGrantedScopes()) {
		return WhoAmIResponse{}, false
	}
	user := s.extractUsernameFromToken(ar)
	if user == "" {
		return WhoAmIResponse{Authenticated: false}, true
	}
	noteRESTActor(r.Context(), user)
	noteRESTClient(r.Context(), oauthClientLabel(ar))
	return WhoAmIResponse{Authenticated: true, User: user}, true
}

// grantHoldsCondorLevel reports whether a grant's scopes hold an HTCondor
// level, READ or WRITE.
func grantHoldsCondorLevel(scopes []string) bool {
	return len(grantCondorAuthz(scopes)) > 0
}
