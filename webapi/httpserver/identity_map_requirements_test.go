package httpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/idmap"
)

const homeIDP = "https://login.home.example/idp"

// requireHomeIDP limits s's local strategies to homeIDP.
func requireHomeIDP(t *testing.T, s *onboardingServer) {
	t.Helper()
	if err := s.configureIdentityMapRequirements(`idp == "` + homeIDP + `"`); err != nil {
		t.Fatal(err)
	}
}

// The same subject from two providers: both sign in, and only the one the
// requirements name is matched to the local account.
func TestIdentityMapRequirementsLimitTheLocalStrategies(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		idp  any
		want string // "" is an onboarding session
	}{
		"the provider named":   {homeIDP, "tannenba"},
		"another provider":     {"https://elsewhere.example/idp", ""},
		"no idp claim at all":  {nil, ""},
		"an idp claim of junk": {map[string]any{"a": 1}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			claims := map[string]any{"sub": "tatannen", "eppn": "tatannen@x.example"}
			if tc.idp != nil {
				claims["idp"] = tc.idp
			}
			s := placementSSOServer(t, claims)
			mapWith(s, idmap.StrategyGecos, idmap.StrategyUserrec)
			s.placementOnboard.records = newRecordsFake()
			requireHomeIDP(t, s)
			_, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
			if sd.Username != tc.want || sd.IsPlacementOnly() != (tc.want == "") {
				t.Errorf("session = %+v, want username %q", sd, tc.want)
			}
		})
	}
}

// A sign-in the local strategies are not offered to still reaches the
// account whose record lists its identity.
func TestIdentityMapRequirementsLeaveUserrecAlone(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "tatannen", "eppn": recIdentity, "idp": "https://elsewhere.example/idp"},
		idmap.StrategyGecos, idmap.StrategyUserrec)
	// userrecServer's mapWith keeps the gecos resolver, so without the
	// requirements the sign-in is tannenba.
	requireHomeIDP(t, s)
	_, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if sd.Username != recAcct || !sd.IsUserrec() {
		t.Errorf("session = %+v, want %s through its record", sd, recAcct)
	}
}

// Re-mapping an onboarding session applies the requirements to the claims
// the session kept.
func TestIdentityMapRequirementsHoldOnSessionUpgrade(t *testing.T) {
	t.Parallel()
	for idp, want := range map[string]string{homeIDP: "tannenba", "https://elsewhere.example/idp": ""} {
		// Signed in while nothing mapped the subject; gecos after that.
		s, c := newbieServer(t, map[string]any{"sub": "tatannen", "eppn": "tatannen@x.example", "idp": idp}, idmap.StrategyUserrec)
		s.localIdentity = newLocalIdentity([]idmap.Strategy{idmap.StrategyGecos}, nil, writePasswd(t), time.Minute, false, testLogger(t))
		s.identityStepsCfg = identitySteps([]idmap.Strategy{idmap.StrategyGecos, idmap.StrategyUserrec})
		s.placementOnboard.records = newRecordsFake()
		requireHomeIDP(t, s)
		me, _ := s.me(t, c)
		if me.Username != want || me.PlacementOnly != (want == "") {
			t.Errorf("%s: after the re-check, username %q placement-only %v; want %q", idp, me.Username, me.PlacementOnly, want)
		}
	}
}

// The account proposed for an access request is not the local account of
// the same name when the requester's provider is not mapped.
func TestIdentityMapRequirementsLimitTheSiteAccount(t *testing.T) {
	t.Parallel()
	s := placementSSOServer(t, map[string]any{})
	for idp, want := range map[string]string{homeIDP: "tannenba", "https://elsewhere.example/idp": "", "": ""} {
		req := &placementAccessRequest{Identity: "x", IDPSubject: "tatannen"}
		if idp != "" {
			req.SignInClaims = map[string]string{"idp": idp}
		}
		if got := s.siteAccountFor(context.Background(), req); got != "tannenba" {
			t.Fatalf("with no requirements, %q got %q", idp, got)
		}
		requireHomeIDP(t, s)
		if got := s.siteAccountFor(context.Background(), req); got != want {
			t.Errorf("%q: site account = %q, want %q", idp, got, want)
		}
		s.identityMapRequirements = nil
	}
}

func TestConfigureIdentityMapRequirements(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		``:                         "",
		`idp == "x"`:               "",
		`IDP == "x" && Eppn != ""`: "",
		`regexp("^member", affiliation) && email_verified`: "",
		`idp == `:              "not a valid ClassAd expression",
		`acr == "x"`:           `names "acr"`,
		`idp == "x" || groupz`: `names "groupz"`,
	} {
		h := &Handler{logger: testLogger(t)}
		err := h.configureIdentityMapRequirements(text)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
		if (h.identityMapRequirements != nil) != (want == "" && text != "") {
			t.Errorf("%q: expression set = %v", text, h.identityMapRequirements != nil)
		}
	}
}

// email_verified is a boolean in the provider's claims and text in the kept
// ones; the expression sees the boolean.
func TestIdentityMapRequirementsSeeABoolean(t *testing.T) {
	t.Parallel()
	s := placementSSOServer(t, map[string]any{})
	if err := s.configureIdentityMapRequirements(`email_verified`); err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{"true": true, "false": false, "yes": false} {
		if got := s.localMappingAllowed(map[string]string{"email_verified": v}); got != want {
			t.Errorf("email_verified %q: %v, want %v", v, got, want)
		}
	}
}

// /auth/me says which identity signed in, beside the account it became.
func TestAuthMeSignIn(t *testing.T) {
	t.Parallel()
	s, _ := userrecServer(t, map[string]any{"sub": "x", "eppn": recIdentity, "idp_name": "Elsewhere"}, idmap.StrategyUserrec)
	sid, _ := sessionOf(t, s, s.ssoCallback(t, "/"))
	me, _ := s.me(t, testSessionCookie(sid))
	if me.Username != recAcct || me.SignIn == nil || me.SignIn.Identity != recIdentity || me.SignIn.Claims["idp_name"] != "Elsewhere" {
		t.Errorf("username %q, sign_in %+v", me.Username, me.SignIn)
	}
}

// A provider that sends no username claim: the identity alone gets an
// onboarding session, then the account whose record lists it. With nothing
// that goes by the identity, the sign-in is refused as before.
func TestSignInWithoutAUsernameClaim(t *testing.T) {
	t.Parallel()
	claims := map[string]any{"sub": "https://idp.example/users/7", "idp": "https://elsewhere.example/idp"}
	s := placementSSOServer(t, claims)
	s.oauth2UsernameClaim = "eppn"
	mapWith(s, idmap.StrategyGecos, idmap.StrategyUserrec)
	recs := newRecordsFake()
	s.placementOnboard.records = recs
	_, sd := sessionOf(t, s, s.ssoCallback(t, "/"))
	if !sd.IsPlacementOnly() || sd.Username != "" || sd.PlacementIdentity == "" {
		t.Fatalf("session = %+v, want an onboarding session", sd)
	}
	recs.add(t, `[User = "carol@ap.example"; _htc_SignInIdentities = {"`+sd.PlacementIdentity+`"}]`)
	if _, sd = sessionOf(t, s, s.ssoCallback(t, "/")); sd.Username != recAcct || !sd.IsUserrec() {
		t.Errorf("session = %+v, want %s through its record", sd, recAcct)
	}

	mapWith(s, idmap.StrategyGecos)
	if rec := s.ssoCallback(t, "/"); sessionCookieFrom(rec) != nil {
		t.Errorf("with gecos alone, a sign-in with no username got a session: %d", rec.Code)
	}
}
