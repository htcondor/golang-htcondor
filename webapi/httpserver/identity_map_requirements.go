package httpserver

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/logging"
)

// HTTP_API_IDENTITY_MAP_REQUIREMENTS: which sign-ins the gecos and username
// strategies may match to a local account. HTTP_API_OAUTH2_REQUIREMENTS
// decides who may sign in; this decides whose name at their provider is
// also a name here. A sign-in it does not admit goes on to the identity
// map's other stages, and from there to an onboarding session.
//
// It is evaluated over the claims kept with a sign-in (signInClaimNames),
// not all the provider sent: an onboarding session is mapped again later,
// and an access request's site account proposed, from the kept claims, and
// all three must agree.
//
// It covers sign-ins at the identity provider. An identity a trusted proxy
// or a token exchange issuer asserts carries none of these claims, and is
// trusted by its own setting.

// errLocalMappingNotAllowed is a sign-in the local strategies are not
// offered to.
var errLocalMappingNotAllowed = errors.New("this identity provider's sign-ins are not matched to local accounts (HTTP_API_IDENTITY_MAP_REQUIREMENTS)")

// configureIdentityMapRequirements parses text into the handler. An
// expression naming a claim that is not kept would never be true, so it is
// refused here.
func (h *Handler) configureIdentityMapRequirements(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	expr, err := classad.ParseExpr(text)
	if err != nil {
		return fmt.Errorf("HTTP_API_IDENTITY_MAP_REQUIREMENTS is not a valid ClassAd expression: %w", err)
	}
	for _, ref := range classad.New().ExternalRefs(expr) {
		if !slices.ContainsFunc(signInClaimNames, func(n string) bool { return strings.EqualFold(n, ref) }) {
			return fmt.Errorf("HTTP_API_IDENTITY_MAP_REQUIREMENTS names %q, which is not one of the claims it may use: %s",
				ref, strings.Join(signInClaimNames, ", "))
		}
	}
	h.identityMapRequirements = expr
	h.logger.Info(logging.DestinationHTTP, "Identity map requirements in effect", "requirements", text)
	if h.localIdentity == nil || !h.localIdentity.mapsAccount() {
		h.logger.Warn(logging.DestinationHTTP,
			"HTTP_API_IDENTITY_MAP_REQUIREMENTS has no effect: HTTP_API_IDENTITY_MAP lists neither gecos nor username")
	}
	return nil
}

// localMappingAllowed reports whether the local strategies may match a
// sign-in with claims to a local account. Like the login requirements, only
// TRUE admits: a claim the provider did not send leaves the expression
// undefined, and the sign-in unmatched.
func (h *Handler) localMappingAllowed(claims map[string]string) bool {
	if h.identityMapRequirements == nil || !h.localIdentity.mapsAccount() {
		return true
	}
	typed := make(map[string]any, len(claims))
	for name, v := range claims {
		typed[name] = v
	}
	// Kept as text; a boolean in the provider's claims.
	if v, ok := claims["email_verified"]; ok && (v == "true" || v == "false") {
		typed["email_verified"] = v == "true"
	}
	ok, err := h.identityMapRequirements.Eval(claimsToClassAd(typed)).BoolValue()
	return err == nil && ok
}
