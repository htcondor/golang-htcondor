package connectors

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// fakeTapis is the Tapis v3 Authenticator's authorization-code and
// refresh grants, as its controllers.py answers them: form bodies,
// client credentials in Basic auth, tokens in a result envelope, a new
// refresh token on every refresh, and errors as {"status":"error"}.
type fakeTapis struct {
	srv *httptest.Server

	mu        sync.Mutex
	codes     map[string]string // code -> username
	refreshes map[string]string // refresh token -> username
	issued    int
	status    int // forced status for the next token request, 0 = none
	basic     []bool
}

const (
	tapisClientID  = "htcondor-ap"
	tapisClientKey = "tapis-client-key"
)

func newFakeTapis(t *testing.T) *fakeTapis {
	t.Helper()
	f := &fakeTapis{codes: map[string]string{}, refreshes: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTapis) authorizeURL() string { return f.srv.URL + "/v3/oauth2/authorize" }
func (f *fakeTapis) tokenURL() string     { return f.srv.URL + "/v3/oauth2/tokens" }

func tapisJWT(user string, n int) string {
	enc := base64.RawURLEncoding.EncodeToString
	claims, _ := json.Marshal(map[string]any{
		"tapis/username": user, "tapis/tenant_id": "tacc", "jti": fmt.Sprint(n),
		"exp": time.Now().Add(4 * time.Hour).Unix(),
	})
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc(claims) + ".sig"
}

func (f *fakeTapis) fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "error", "message": msg, "result": nil, "version": "dev",
	})
}

func (f *fakeTapis) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/v3/oauth2/authorize":
		q := r.URL.Query()
		code := fmt.Sprintf("code-%d", len(f.codes)+1)
		f.codes[code] = "alice"
		back, _ := url.Parse(q.Get("redirect_uri"))
		bq := back.Query()
		bq.Set("code", code)
		bq.Set("state", q.Get("state"))
		back.RawQuery = bq.Encode()
		//nolint:gosec // G710: a test stand-in for the provider, redirecting to the URI the test gave it
		http.Redirect(w, r, back.String(), http.StatusFound)
		return
	case "/v3/oauth2/tokens":
	default:
		http.NotFound(w, r)
		return
	}
	if f.status != 0 {
		st := f.status
		f.status = 0
		f.fail(w, st, "Invalid refresh_token.")
		return
	}
	id, key, ok := r.BasicAuth()
	f.basic = append(f.basic, ok)
	if !ok || id != tapisClientID || key != tapisClientKey {
		f.fail(w, http.StatusBadRequest, "Invalid client credentials")
		return
	}
	if err := r.ParseForm(); err != nil {
		f.fail(w, http.StatusBadRequest, "bad form")
		return
	}
	var user string
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		if r.PostForm.Get("redirect_uri") == "" {
			f.fail(w, http.StatusBadRequest, "Required redirect_uri parameter missing.")
			return
		}
		u, ok := f.codes[r.PostForm.Get("code")]
		if !ok {
			f.fail(w, http.StatusBadRequest, "Invalid authorization code.")
			return
		}
		delete(f.codes, r.PostForm.Get("code"))
		user = u
	case "refresh_token":
		u, ok := f.refreshes[r.PostForm.Get("refresh_token")]
		if !ok {
			f.fail(w, http.StatusBadRequest, "Invalid refresh_token.")
			return
		}
		user = u
	default:
		f.fail(w, http.StatusBadRequest, "Missing the required grant_type parameter.")
		return
	}
	f.issued++
	rt := fmt.Sprintf("refresh-%d", f.issued)
	f.refreshes[rt] = user // the old one stays valid, as in Tapis
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status": "success", "message": "Token created successfully.", "version": "dev",
		"result": map[string]any{
			"access_token": map[string]any{
				"access_token": tapisJWT(user, f.issued), "expires_in": 14400,
				"expires_at": time.Now().Add(4 * time.Hour).UTC().Format(time.RFC3339),
				"jti":        fmt.Sprint(f.issued),
			},
			"refresh_token": map[string]any{
				"refresh_token": rt, "expires_in": 31536000,
			},
		},
	})
}

func tapisDef(f *fakeTapis) Definition {
	return Definition{
		ID:               MustParse("site:tacc"),
		Kind:             KindOAuth2,
		ClientID:         tapisClientID,
		AuthorizationURL: f.authorizeURL(),
		TokenURL:         f.tokenURL(),
		Groups:           []string{"*"},
		Enabled:          true,
		TokenFormat:      TokenFormatTapis,
		AuthStyle:        oauth2.AuthStyleInHeader,
	}
}

const tapisRedirect = "https://ap.example.org/api/v1/connect/site:tacc/callback"

func connectTapis(t *testing.T, f *fakeTapis, flow *Flow) Grant {
	t.Helper()
	h := &harness{flow: flow, def: tapisDef(f)}
	authURL, err := flow.Begin(h.def, tapisClientKey, started("alice"), tapisRedirect)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	q := h.browse(t, authURL)
	_, g, err := flow.Complete(t.Context(), h.def, tapisClientKey,
		q.Get("state"), q.Get("code"), tapisRedirect, bindingFor("alice"))
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	return g
}

func TestTapisExchangeReadsTheEnvelope(t *testing.T) {
	f := newFakeTapis(t)
	g := connectTapis(t, f, NewFlow())
	if g.RefreshToken != "refresh-1" {
		t.Errorf("refresh token = %q, want the one inside result.refresh_token", g.RefreshToken)
	}
	if g.AccessToken == "" || g.Expiry.IsZero() {
		t.Errorf("access token %q, expiry %v: want both from result.access_token", g.AccessToken, g.Expiry)
	}
	if g.ProviderSubject != "alice" {
		t.Errorf("provider subject = %q, want the token's tapis/username", g.ProviderSubject)
	}
	for i, b := range f.basic {
		if !b {
			t.Errorf("token request %d sent no Basic credentials", i)
		}
	}
}

func TestTapisRefreshReturnsTheRotatedToken(t *testing.T) {
	f := newFakeTapis(t)
	flow := NewFlow()
	g := connectTapis(t, f, flow)

	tok, err := flow.Refresh(t.Context(), tapisDef(f), tapisClientKey, g.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if tok.Token == "" {
		t.Fatal("no access token")
	}
	if tok.RefreshToken != "refresh-2" {
		t.Errorf("rotated refresh token = %q, want refresh-2", tok.RefreshToken)
	}
}

func TestRefreshReportsNoRotationWhenTheProviderIssuesNone(t *testing.T) {
	h := newHarness(t)
	g := h.connect(t, "alice")
	tok, err := h.flow.Refresh(t.Context(), h.def, testClientSecret, g.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if tok.RefreshToken != "" && tok.RefreshToken == g.RefreshToken {
		t.Errorf("the old refresh token came back as a rotated one")
	}
}

func TestTapisRefusalNeedsConsent(t *testing.T) {
	f := newFakeTapis(t)
	_, err := NewFlow().Refresh(t.Context(), tapisDef(f), tapisClientKey, "never-issued")
	if !errors.Is(err, ErrNeedsConsent) {
		t.Fatalf("err = %v, want ErrNeedsConsent", err)
	}
}

func TestTapisServerErrorIsNotARevocation(t *testing.T) {
	f := newFakeTapis(t)
	flow := NewFlow()
	g := connectTapis(t, f, flow)
	f.mu.Lock()
	f.status = http.StatusServiceUnavailable
	f.mu.Unlock()
	_, err := flow.Refresh(t.Context(), tapisDef(f), tapisClientKey, g.RefreshToken)
	if err == nil {
		t.Fatal("a 503 refreshed successfully")
	}
	if errors.Is(err, ErrNeedsConsent) {
		t.Fatalf("a 503 was read as a revocation: %v", err)
	}
}

func TestRewriteTapisToken(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		status     int
		wantStatus int
		wantError  string
		wantKeys   []string
	}{
		{"success", `{"status":"success","result":{"access_token":{"access_token":"a","expires_in":60},"refresh_token":{"refresh_token":"r"}}}`,
			201, 200, "", []string{"access_token", "refresh_token", "expires_in", "token_type"}},
		{"no refresh token", `{"status":"success","result":{"access_token":{"access_token":"a"}}}`,
			200, 200, "", []string{"access_token", "token_type"}},
		{"success without a token", `{"status":"success","result":{}}`,
			201, http.StatusBadGateway, "server_error", nil},
		{"bad request", `{"status":"error","message":"Invalid refresh_token.","result":null}`,
			400, 400, "invalid_grant", nil},
		{"unauthorized", `{"status":"error","message":"no","result":null}`,
			401, 401, "invalid_grant", nil},
		{"rate limited", `{"status":"error","message":"slow down","result":null}`,
			429, 429, "", nil},
		{"server error", `{"status":"error","message":"oops","result":null}`,
			500, 500, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, st := rewriteTapisToken([]byte(tc.body), tc.status)
			if st != tc.wantStatus {
				t.Errorf("status = %d, want %d", st, tc.wantStatus)
			}
			var m map[string]any
			if err := json.Unmarshal(out, &m); err != nil {
				t.Fatalf("output is not JSON: %s", out)
			}
			if got, _ := m["error"].(string); got != tc.wantError {
				t.Errorf("error = %q, want %q (%s)", got, tc.wantError, out)
			}
			for _, k := range tc.wantKeys {
				if _, ok := m[k]; !ok {
					t.Errorf("missing %q in %s", k, out)
				}
			}
		})
	}
}

func TestRewriteLeavesANonEnvelopeAlone(t *testing.T) {
	body := []byte("<html>bad gateway</html>")
	out, st := rewriteTapisToken(body, 502)
	if st != 502 || string(out) != string(body) {
		t.Errorf("got %d %q, want the response unchanged", st, out)
	}
}

func TestTheAdapterTouchesOnlyTheTokenEndpoint(t *testing.T) {
	other := `{"status":"success","result":{"access_token":{"access_token":"x"}}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(other))
	}))
	t.Cleanup(srv.Close)
	d := Definition{TokenFormat: TokenFormatTapis, TokenURL: srv.URL + "/v3/oauth2/tokens"}
	c := &http.Client{Transport: d.transport(nil)}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v3/systems", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	if _, rewritten := m["token_type"]; rewritten {
		t.Error("a request to another endpoint was rewritten")
	}
}

func TestParseTokenFormat(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want TokenFormat
	}{{"", TokenFormatOAuth2}, {"oauth2", TokenFormatOAuth2}, {" Tapis ", TokenFormatTapis}} {
		got, err := ParseTokenFormat(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseTokenFormat(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	if _, err := ParseTokenFormat("saml"); err == nil {
		t.Error("an unknown format was accepted")
	}
}

func TestBeginRefusesAnUnknownTokenFormat(t *testing.T) {
	f := newFakeTapis(t)
	d := tapisDef(f)
	d.TokenFormat = "saml"
	if _, err := NewFlow().Begin(d, tapisClientKey, started("alice"), tapisRedirect); err == nil {
		t.Fatal("Begin accepted a token format this server does not implement")
	}
}

func TestConfigReadsTokenFormatAndPinsBasicAuth(t *testing.T) {
	src := NewConfigSource(fakeParams{
		"HTTP_API_CONNECTORS":                       "site:tacc",
		"HTTP_API_CONNECTOR_SITE_TACC_TOKEN_FORMAT": "tapis",
	})
	d, ok := src.Definition(MustParse("site:tacc"))
	if !ok {
		t.Fatal("site:tacc not declared")
	}
	if d.TokenFormat != TokenFormatTapis {
		t.Errorf("token format = %q", d.TokenFormat)
	}
	if d.AuthStyle != oauth2.AuthStyleInHeader {
		t.Errorf("auth style = %v, want in header", d.AuthStyle)
	}
}
