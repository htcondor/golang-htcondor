package httpserver

import (
	"context"
	"errors"
	"html"
	"net/http"
	"slices"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/logging"
)

// The identity scope: a grant holding htcondor:identity answers "who is
// this?" at GET /api/v1/whoami and nothing else. It is for a relying party
// that signs its users in with their account here (htcondor-iri) and needs
// the account name, not access to it.
//
//   - confinedBearerGate refuses such a bearer on every other route;
//   - the authorization, device and token endpoints refuse a request that
//     asks for it together with any scope but openid (identityScopeMixError);
//   - the consent page shows it as a fixed line naming the account, with no
//     checkbox (identityConsentLineHTML);
//   - handleWhoAmI answers it from the grant alone (identityWhoAmI), with no
//     HTCondor token minted and no schedd contacted;
//   - mintGrantIDToken refuses to mint for it, and token exchange and the
//     admin scope editor refuse to change it.

// identityScope is the scope an identity grant holds.
const identityScope = "htcondor:identity"

// identityScopeLabel is what the consent page calls the identity scope.
const identityScopeLabel = "Tell this application your account name"

// isIdentityGrant reports whether scopes hold the identity scope.
func isIdentityGrant(scopes []string) bool {
	return slices.Contains(scopes, identityScope)
}

// identityScopeMixError reports a request that asks for the identity scope
// together with any scope other than openid.
func identityScopeMixError(scopes []string) bool {
	if !isIdentityGrant(scopes) {
		return false
	}
	for _, s := range scopes {
		if s != identityScope && s != "openid" {
			return true
		}
	}
	return false
}

// identityBearerAllowed is what an identity bearer may call.
func identityBearerAllowed(method, path string) bool {
	return method == http.MethodGet && path == "/api/v1/whoami"
}

// errIdentityGrantConfined is returned where an identity grant is used for
// anything but whoami.
var errIdentityGrantConfined = errors.New("an " + identityScope + " token is accepted only by /api/v1/whoami")

// identityConsentLineHTML is the consent page's fixed line for the identity
// scope. The account name is the one whoami will report for the grant.
func identityConsentLineHTML(username string) string {
	return "                <li class=\"scope-fixed\">\n" +
		"                    <input type=\"hidden\" name=\"scope\" value=\"" + html.EscapeString(identityScope) + "\">\n" +
		"                    <strong>" + html.EscapeString(identityScopeLabel) + "</strong> <span class=\"required\">(required)</span>\n" +
		"                    <p>It learns that you are signed in to this access point as <code>" + html.EscapeString(username) + "</code>.\n" +
		"                    It gets no access to your jobs, files or data, and cannot act for you.</p>\n" +
		"                </li>\n"
}

// identityWhoAmI answers GET /api/v1/whoami for a bearer holding the
// identity scope, from the grant alone: no HTCondor token is minted, no
// schedd or collector is asked, and no assignment is looked up. It reports
// whether the request was such a bearer; when it was not, whoami proceeds as
// for any other caller.
func (s *Handler) identityWhoAmI(r *http.Request) (WhoAmIResponse, bool) {
	if s.oauth2Provider == nil {
		return WhoAmIResponse{}, false
	}
	bearer := gateBearer(r)
	if bearer == "" {
		return WhoAmIResponse{}, false
	}
	if !s.confinedBearers.held(r.Context(), s, bearer).holds(identityScope) {
		return WhoAmIResponse{}, false
	}
	ar, err := s.oauth2Provider.IntrospectAccessToken(r.Context(), bearer)
	if err != nil {
		// Revoked or expired since it was cached. Answered here rather
		// than by the general path, which would mint for it if it were
		// still live.
		s.logger.Debug(logging.DestinationHTTP, "An identity token is no longer valid", "error", err)
		return WhoAmIResponse{Authenticated: false}, true
	}
	if !isIdentityGrant(ar.GetGrantedScopes()) {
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

// identityOnlyConsent reports whether a consent page offers the identity
// scope and nothing else but the sign-in scopes.
func identityOnlyConsent(scopes []string) bool {
	if !isIdentityGrant(scopes) {
		return false
	}
	for _, s := range scopes {
		if s != identityScope && !signInScopes[s] {
			return false
		}
	}
	return true
}

// introspectRESTBearer is IntrospectAccessToken for the REST authentication
// path, which refuses an identity grant: whoami answers it on its own, and
// nothing else may cache it or mint a credential for it.
func (s *Handler) introspectRESTBearer(ctx context.Context, token string) (fosite.AccessRequester, error) {
	ar, err := s.oauth2Provider.IntrospectAccessToken(ctx, token)
	if err == nil && isIdentityGrant(ar.GetGrantedScopes()) {
		return nil, errIdentityGrantConfined
	}
	return ar, err
}
