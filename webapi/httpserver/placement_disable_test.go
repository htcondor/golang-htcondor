package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// placementEnableServer is a server with a reachable placementd, its own
// OAuth2 provider, and SSO to a provider whose claims map to no local
// account, built with HTTP_API_PLACEMENT_DISABLE = disabled.
func placementEnableServer(t *testing.T, disabled bool) *onboardingServer {
	t.Helper()
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "nobody-here"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(idp.Close)

	fake := newOnboardFake()
	srv, err := NewServer(Config{
		Logger:            newTestLogger(t),
		ScheddName:        "ap.example",
		ScheddAddr:        testnet.HangUpAddr(t),
		EnableMCP:         true,
		OAuth2DBPath:      t.TempDir() + "/oauth2.db",
		OAuth2Issuer:      "http://localhost:8080",
		SigningKeyPath:    writeTestSigningKey(t),
		TrustDomain:       "test.domain",
		UIDDomain:         "ap.example",
		SessionTTL:        time.Hour,
		Placementd:        fake,
		PlacementDisabled: disabled,
		AccountDirectory:  AccountDirectoryRecords,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	srv.oauth2Config = &oauth2.Config{ClientID: "c", ClientSecret: "s",
		Endpoint: oauth2.Endpoint{AuthURL: idp.URL + "/auth", TokenURL: idp.URL + "/token"}}
	srv.oauth2UserInfoURL = idp.URL + "/userinfo"
	srv.localIdentity = newLocalIdentity([]idmap.Strategy{idmap.StrategyGecos}, nil, writePasswd(t), time.Minute, false, testLogger(t))
	srv.webuiAdminGroups = newGroupSet("condor-admins")
	recs := &fakeRecords{}
	srv.placementOnboard.records = recs
	srv.setupRoutes()
	return &onboardingServer{Server: srv, fake: fake, records: recs}
}

// With HTTP_API_PLACEMENT_DISABLE true, a reachable placementd is not
// used: every placement surface answers as it does with none, and says
// why. With it false (the default) the same server offers all of them.
func TestPlacementDisableKnob(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
	}{{"on", false}, {"off", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := placementEnableServer(t, tc.disabled)
			admin := s.userCookie(t, "admin", "admin@idp.example", "condor-admins")
			user := s.userCookie(t, aliceAcct, aliceIdentity)

			if tc.disabled && s.placementd != nil {
				t.Errorf("placementd = %v; want none with placement off", s.placementd)
			}

			// The admin status probe.
			rec := s.do(t, admin, http.MethodGet, "/api/v1/placement/status", "")
			var status placementStatusResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &status) != nil {
				t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
			}
			if status.Available == tc.disabled || status.Disabled != tc.disabled {
				t.Errorf("status = %+v", status)
			}
			if tc.disabled && !strings.Contains(status.Reason, "HTTP_API_PLACEMENT_DISABLE") {
				t.Errorf("status reason %q does not name the knob", status.Reason)
			}

			// An admin endpoint that needs the placementd.
			rec = s.do(t, admin, http.MethodGet, "/api/v1/placement/users", "")
			if tc.disabled {
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "HTTP_API_PLACEMENT_DISABLE") {
					t.Errorf("users: %d %s", rec.Code, rec.Body.String())
				}
			} else if rec.Code != http.StatusOK {
				t.Errorf("users: %d %s", rec.Code, rec.Body.String())
			}

			// The user-facing endpoints. With placement off the records
			// still answer for onboarding, but issue no placement token.
			rec = s.do(t, user, http.MethodGet, "/api/v1/placement/me", "")
			if rec.Code != http.StatusOK {
				t.Errorf("me: %d: %s", rec.Code, rec.Body.String())
			}
			if tc.disabled {
				if rec := s.do(t, user, http.MethodPost, "/api/v1/placement/me/token", `{"project":"p","authorizations":["READ"]}`); rec.Code != http.StatusForbidden {
					t.Errorf("token with placement off: %d %s", rec.Code, rec.Body.String())
				}
			}

			// What the SPA is told.
			rec = s.do(t, user, http.MethodGet, "/api/v1/auth/me", "")
			var me AuthMeResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &me) != nil {
				t.Fatalf("auth/me: %d %s", rec.Code, rec.Body.String())
			}
			if me.PlacementDisabled != tc.disabled || (me.Placement != nil) == tc.disabled {
				t.Errorf("auth/me placement_disabled=%v placement=%+v", me.PlacementDisabled, me.Placement)
			}

			// An unmapped sign-in: an onboarding (placement-only) session,
			// from the placementd or, with placement off, the records.
			rec = s.ssoCallback(t, "/")
			c := sessionCookieFrom(rec)
			{
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
				if c != nil {
					req.AddCookie(c)
				}
				if sess, ok := s.getAnySessionFromRequest(req); !ok || !sess.IsPlacementOnly() {
					t.Errorf("unmapped login: %d session=%+v", rec.Code, sess)
				}
			}

			// The device flow's placement scope.
			rec = s.form(t, nil, s.oauth2EndpointPath("device/authorize"),
				url.Values{"client_id": {placementClientID}, "scope": {"placement offline_access"}})
			if tc.disabled {
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_scope") {
					t.Errorf("device authorize: %d %s", rec.Code, rec.Body.String())
				}
			} else if rec.Code != http.StatusOK {
				t.Errorf("device authorize: %d %s", rec.Code, rec.Body.String())
			}

			// pdwebapp's device endpoint.
			rec = s.form(t, nil, "/auth/device_authorization", url.Values{"client_id": {placementClientID}})
			if want := map[bool]int{false: http.StatusOK, true: http.StatusServiceUnavailable}[tc.disabled]; rec.Code != want {
				t.Errorf("/auth/device_authorization: %d, want %d: %s", rec.Code, want, rec.Body.String())
			}
		})
	}
}

// A placement device request made before placement was turned off cannot
// be approved after.
func TestPlacementOffRefusesAPendingDeviceRequest(t *testing.T) {
	s := placementEnableServer(t, true)
	// Made as the server would have before the restart.
	s.placementDisabled = false
	rec := s.form(t, nil, s.oauth2EndpointPath("device/authorize"),
		url.Values{"client_id": {placementClientID}, "scope": {"placement"}})
	var dev DeviceAuthorizationResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &dev) != nil {
		t.Fatalf("device authorize: %d %s", rec.Code, rec.Body.String())
	}
	s.placementDisabled = true

	user := s.userCookie(t, aliceAcct, aliceIdentity)
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet,
		s.deviceVerifyPath()+"?user_code="+url.QueryEscape(dev.UserCode), nil)
	req.AddCookie(user)
	page := httptest.NewRecorder()
	s.ServeHTTP(page, req)
	if !strings.Contains(page.Body.String(), "HTTP_API_PLACEMENT_DISABLE") || csrfFieldRE.MatchString(page.Body.String()) {
		t.Errorf("verify page: %d %s", page.Code, page.Body.String())
	}

	rec = s.form(t, user, s.deviceVerifyPath(), url.Values{"user_code": {dev.UserCode}, "action": {"approve"}})
	if strings.Contains(rec.Body.String(), "approved") || !strings.Contains(rec.Body.String(), "HTTP_API_PLACEMENT_DISABLE") {
		t.Errorf("approve: %d %s", rec.Code, rec.Body.String())
	}
}

// Placement off does not look for a placementd at all: this host's
// address file names one, and it is not read.
func TestPlacementOffSkipsDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
	}{{"on", false}, {"off", true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, logDir := discoveryConfig(t, thisAPHost)
			writeAddressFile(t, logDir, ".placementd_address", addressFileSinful)
			srv, err := NewServer(Config{
				Logger:            newTestLogger(t),
				ScheddName:        thisAPHost,
				ScheddAddr:        testnet.HangUpAddr(t),
				OAuth2DBPath:      t.TempDir() + "/oauth2.db",
				HTCondorConfig:    cfg,
				SessionTTL:        time.Hour,
				PlacementDisabled: tc.disabled,
				AccountDirectory:  AccountDirectoryRecords,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			found := srv.placementdLocator != nil && srv.placementdAvailable.Load()
			if found == tc.disabled {
				t.Errorf("placementd found = %v with placement disabled = %v", found, tc.disabled)
			}
		})
	}
}

// placementd as an identity mapping needs placement on.
func TestPlacementOffRefusesPlacementdIdentityMap(t *testing.T) {
	for _, strategies := range [][]idmap.Strategy{
		{idmap.StrategyPlacementd},
		{idmap.StrategyGecos, idmap.StrategyPlacementd},
	} {
		_, err := NewServer(Config{
			Logger:                newTestLogger(t),
			ScheddName:            "ap.example",
			ScheddAddr:            testnet.HangUpAddr(t),
			OAuth2DBPath:          t.TempDir() + "/oauth2.db",
			SessionTTL:            time.Hour,
			IdentityMapStrategies: strategies,
			PlacementDisabled:     true,
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP_API_IDENTITY_MAP") || !strings.Contains(err.Error(), "HTTP_API_PLACEMENT_DISABLE") {
			t.Errorf("%v: NewServer error = %v", strategies, err)
		}
	}
	if err := checkPlacementConfig(HandlerConfig{
		IdentityMapStrategies: []idmap.Strategy{idmap.StrategyGecos},
		PlacementDisabled:     true,
		AccountDirectory:      AccountDirectoryRecords,
	}); err != nil {
		t.Errorf("gecos with placement off: %v", err)
	}
	if err := checkPlacementConfig(HandlerConfig{
		IdentityMapStrategies: []idmap.Strategy{idmap.StrategyPlacementd},
	}); err != nil {
		t.Errorf("placementd with placement on: %v", err)
	}
}

// Placement off leaves accounts, projects and approvals nowhere to go unless
// the records are the account directory: the server refuses to start with
// the directory at placementd, whether set or by default, and names both
// settings.
func TestPlacementOffRefusesThePlacementdDirectory(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{"", "placementd", "PlacementD"} {
		_, err := NewServer(Config{
			Logger:            newTestLogger(t),
			ScheddName:        "ap.example",
			ScheddAddr:        testnet.HangUpAddr(t),
			OAuth2DBPath:      t.TempDir() + "/oauth2.db",
			SessionTTL:        time.Hour,
			PlacementDisabled: true,
			AccountDirectory:  dir,
		})
		if err == nil || !strings.Contains(err.Error(), "HTTP_API_ACCOUNT_DIRECTORY") ||
			!strings.Contains(err.Error(), "HTTP_API_PLACEMENT_DISABLE") || !strings.Contains(err.Error(), "records") {
			t.Errorf("directory %q with placement off: NewServer error = %v", dir, err)
		}
	}
	for _, cfg := range []HandlerConfig{
		{PlacementDisabled: true, AccountDirectory: "records"},
		{AccountDirectory: "placementd"},
		{AccountDirectory: "records"},
		{},
	} {
		if err := checkPlacementConfig(cfg); err != nil {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
	if err := checkPlacementConfig(HandlerConfig{AccountDirectory: "ldap"}); err == nil ||
		!strings.Contains(err.Error(), "HTTP_API_ACCOUNT_DIRECTORY") {
		t.Errorf("an unknown directory: %v", err)
	}
}
