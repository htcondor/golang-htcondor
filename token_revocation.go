package htcondor

import (
	"log/slog"
	"strings"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"

	"github.com/htcondor/golang-htcondor/config"
)

// TokenRevocationCheck returns the IDTOKEN revocation check of
// SEC_TOKEN_REVOCATION_EXPR (or, when that is unset or empty, its old name
// SEC_TOKEN_BLACKLIST_EXPR), for a server's SecurityConfig.TokenRevoked.
//
// The setting is read from cfg() for each token, as HTCondor reads it for
// each authentication, so a reconfigure that sets, changes or clears it
// applies at once, to SecurityConfigs built before it too. It is evaluated
// as cedar's security.TokenRevocationExpr describes: against the token's
// claims, revoking the token when the result is true, or undefined, an error,
// or not boolean-equivalent.
//
// An expression that does not parse revokes nothing, as in HTCondor; it is
// logged once per distinct value.
func TokenRevocationCheck(cfg func() *config.Config) security.TokenRevocationCheck {
	return func(claims map[string]any) bool {
		check := tokenRevocationFor(cfg())
		return check != nil && check(claims)
	}
}

// tokenRevocationSetting returns the revocation expression cfg sets, or "".
func tokenRevocationSetting(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	// HTCondor's param() treats an empty value as unset, so an empty
	// SEC_TOKEN_REVOCATION_EXPR falls through to the old name.
	for _, name := range []string{"SEC_TOKEN_REVOCATION_EXPR", "SEC_TOKEN_BLACKLIST_EXPR"} {
		if v, _ := cfg.Get(name); strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// tokenRevocations holds each revocation expression parsed, by its source
// text: its check, or nil when it does not parse. Distinct values come only
// from configuration, so it stays small.
var tokenRevocations sync.Map // string -> security.TokenRevocationCheck

// tokenRevocationFor returns the check for the expression cfg sets, parsing
// each distinct one once; nil when there is none, or it does not parse.
func tokenRevocationFor(cfg *config.Config) security.TokenRevocationCheck {
	src := tokenRevocationSetting(cfg)
	if src == "" {
		return nil
	}
	if v, ok := tokenRevocations.Load(src); ok {
		return v.(security.TokenRevocationCheck)
	}
	var check security.TokenRevocationCheck
	expr, err := classad.ParseExprOld(src)
	if err == nil {
		check = security.TokenRevocationExpr(expr)
	}
	if _, loaded := tokenRevocations.LoadOrStore(src, check); !loaded && err != nil {
		slog.Default().Error("SEC_TOKEN_REVOCATION_EXPR does not parse; no token is revoked",
			"expr", src, "err", err.Error())
	}
	return check
}
