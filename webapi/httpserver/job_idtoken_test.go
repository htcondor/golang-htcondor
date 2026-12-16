package httpserver

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/golang-jwt/jwt/v5"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

const (
	pilotTestUIDDomain   = "uid.example.org"
	pilotTestTrustDomain = "ap.example.org"
)

// idTokenTestHandler is a handler able to mint, allowing the levels a
// pilot startd needs, logging at debug level to a file the test can read.
func idTokenTestHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i*11 + 3)
	}
	if err := writeKey(keyPath, key); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "server.log")
	logger, err := logging.New(&logging.Config{
		OutputPath:        logPath,
		DefaultLevel:      logging.VerbosityDebug,
		SkipGlobalInstall: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{
		logger:           logger,
		signingKeyPath:   keyPath,
		trustDomain:      pilotTestTrustDomain,
		uidDomain:        pilotTestUIDDomain,
		jobIDTokenScopes: []string{"READ", "WRITE", "ADVERTISE_STARTD", "ADVERTISE_MASTER"},
		jobIDTokenGroups: []string{jobIDTokenEveryone},
	}, logPath
}

// idTokenForm is a parsed multipart form carrying the htcondor_idtoken
// field (omitted when spec is empty) and the named uploads.
func idTokenForm(t *testing.T, spec string, files map[string]string) *multipart.Form {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if spec != "" {
		if err := w.WriteField(jobIDTokenField, spec); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		fw, err := w.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if err := req.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}
	return req.MultipartForm
}

// sessionCaller is a request and context as a browser session presents
// them: an identity, no bearer, no scopes.
func sessionCaller(t *testing.T) (context.Context, *http.Request) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/jobs/7.0/input/multipart", nil)
	return htcondor.WithAuthenticatedUser(r.Context(), "alice"), r
}

func idTokenSpec(name string, scopes []string, lifetime int64) string {
	b, _ := json.Marshal(jobIDTokenRequest{Name: name, Scopes: scopes, Lifetime: lifetime})
	return string(b)
}

func wantRefusal(t *testing.T, refusal *jobIDTokenError, status int, contains string) {
	t.Helper()
	if refusal == nil {
		t.Fatalf("request was accepted; want %d", status)
	}
	if refusal.status != status {
		t.Errorf("status = %d, want %d (%s)", refusal.status, status, refusal.msg)
	}
	if contains != "" && !strings.Contains(refusal.msg, contains) {
		t.Errorf("message %q does not mention %q", refusal.msg, contains)
	}
}

func TestJobIDTokenAbsentFieldMintsNothing(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	plan, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, "", map[string]string{"pilot.sh": "x"}))
	if plan != nil || refusal != nil {
		t.Fatalf("a form without %s gave plan=%v refusal=%v", jobIDTokenField, plan, refusal)
	}
}

func TestJobIDTokenDisabledByDefault(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	h.jobIDTokenScopes = nil
	ctx, r := sessionCaller(t)
	_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3600), nil))
	wantRefusal(t, refusal, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_SCOPES")
}

func TestJobIDTokenNoGroupsIsNobody(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	h.jobIDTokenGroups = nil
	ctx, r := sessionCaller(t)
	_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3600), nil))
	wantRefusal(t, refusal, http.StatusForbidden, "HTTP_API_JOB_IDTOKEN_GROUPS")
}

// groupCaller is alice's request, with a session cookie for sessionUser
// in sessionGroups when sessionUser is not empty.
func groupCaller(t *testing.T, h *Handler, sessionUser string, sessionGroups []string) (context.Context, *http.Request) {
	t.Helper()
	ctx, r := sessionCaller(t)
	if sessionUser != "" {
		if h.sessionStore == nil {
			h.sessionStore = createTestSessionStore(t, time.Hour)
		}
		sid, _, err := h.sessionStore.Create(sessionUser, sessionGroups)
		if err != nil {
			t.Fatal(err)
		}
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid}) //nolint:gosec // test cookie
	}
	return ctx, r
}

func TestJobIDTokenGroups(t *testing.T) {
	spec := idTokenSpec("idtoken", []string{"READ"}, 3600)
	for _, tc := range []struct {
		name          string
		sessionUser   string
		sessionGroups []string
		system        map[string][]string // nil: no account database
		allowed       bool
		says          string
	}{
		{name: "session in the group", sessionUser: "alice", sessionGroups: []string{"Annex-Testers"}, allowed: true},
		{name: "session outside it", sessionUser: "alice", sessionGroups: []string{"staff"}, says: "not available to you"},
		{name: "no session, system says yes", system: map[string][]string{"alice": {"annex-testers"}}, allowed: true},
		{name: "no session, system says no", system: map[string][]string{"alice": {"staff"}}, says: "not available to you"},
		{name: "nothing can say", says: "cannot read yours"},
		// A cookie for somebody else says nothing about alice.
		{name: "another user's session", sessionUser: "bob", sessionGroups: []string{"annex-testers"}, says: "cannot read yours"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := idTokenTestHandler(t)
			h.jobIDTokenGroups = []string{"annex-testers"}
			if tc.system != nil {
				h.localIdentity = &localIdentity{groups: &fakeGroups{groups: tc.system}}
			}
			ctx, r := groupCaller(t, h, tc.sessionUser, tc.sessionGroups)
			plan, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, spec, nil))
			if tc.allowed {
				if refusal != nil || plan == nil {
					t.Fatalf("refused: %v", refusal)
				}
				return
			}
			wantRefusal(t, refusal, http.StatusForbidden, tc.says)
			if strings.Contains(refusal.msg, "annex-testers") {
				t.Errorf("refusal names the permitted group: %q", refusal.msg)
			}
		})
	}
}

// TestJobIDTokenNeverUnscoped pins the rule that makes an empty scope
// list fatal rather than harmless: HTCondor reads an IDTOKEN with no
// scope claim as carrying every level its subject holds, and there is
// no "no permissions" scope to write instead.
func TestJobIDTokenNeverUnscoped(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	for _, scopes := range [][]string{nil, {}} {
		_, err := h.mintJobIDToken(&jobIDTokenPlan{
			Name: "idtoken", Scopes: scopes, Lifetime: time.Hour, Subject: "alice@" + pilotTestUIDDomain,
		}, "7.0")
		if err == nil {
			t.Fatalf("minted a token with scopes %#v", scopes)
		}
	}
	minted, err := h.mintJobIDToken(&jobIDTokenPlan{
		Name: "idtoken", Scopes: []string{"READ"}, Lifetime: time.Hour, Subject: "alice@" + pilotTestUIDDomain,
	}, "7.0")
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(minted.token, claims); err != nil {
		t.Fatal(err)
	}
	if claims["scope"] != "condor:/READ" {
		t.Errorf("scope claim = %#v, want condor:/READ", claims["scope"])
	}
}

func TestJobIDTokenRefusedInMultiAPMode(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	h.multi = &multiAPMode{}
	ctx, r := sessionCaller(t)
	_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3600), nil))
	wantRefusal(t, refusal, http.StatusNotImplemented, "multi-AP")
}

// An account a directory assigned gets an IDTOKEN within the credential
// its request presents to the schedd, naming that credential's project;
// one outside UID_DOMAIN gets none.
func TestJobIDTokenForAnAssignedAccount(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	_, r := sessionCaller(t)
	caller := func(account string, levels []string, project string) context.Context {
		ctx := ownerscope.WithUserScope(htcondor.WithAuthenticatedUser(r.Context(), account))
		if levels == nil {
			return ctx
		}
		tok, err := generateMCPAccessJWTWithClaims(filepath.Dir(h.signingKeyPath), filepath.Base(h.signingKeyPath),
			account, h.trustDomain, time.Now().Unix(), time.Now().Add(time.Hour).Unix(), levels, placementProjectClaim(project))
		if err != nil {
			t.Fatal(err)
		}
		return htcondor.WithSecurityConfig(ctx, &security.SecurityConfig{Token: tok})
	}
	local, remote := "alice@"+pilotTestUIDDomain, "alice@remote.example"
	plan := func(ctx context.Context, level string) (*jobIDTokenPlan, *jobIDTokenError) {
		return h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{level}, 3600), nil))
	}

	p, refusal := plan(caller(local, []string{"READ"}, "lab"), "READ")
	if refusal != nil {
		t.Fatalf("within its levels: %s", refusal.msg)
	}
	minted, err := h.mintJobIDToken(p, "7.0")
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(minted.token, claims); err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != local || claims["scope"] != "condor:/READ" || claims["project"] != "lab" {
		t.Errorf("claims %v", claims)
	}

	_, refusal = plan(caller(local, []string{"READ"}, ""), "WRITE")
	wantRefusal(t, refusal, http.StatusForbidden, "WRITE exceeds what your account holds here, which is READ")
	// The other levels are the operator's settings to grant.
	if _, refusal = plan(caller(local, []string{"READ"}, ""), "ADVERTISE_STARTD"); refusal != nil {
		t.Errorf("ADVERTISE_STARTD, which the settings allow: %s", refusal.msg)
	}
	_, refusal = plan(caller(local, nil, ""), "ADVERTISE_STARTD")
	wantRefusal(t, refusal, http.StatusForbidden, "no HTCondor authorization")
	_, refusal = plan(caller(local, nil, ""), "READ")
	wantRefusal(t, refusal, http.StatusForbidden, "no HTCondor authorization")
	_, refusal = plan(caller(remote, []string{"READ"}, ""), "READ")
	wantRefusal(t, refusal, http.StatusForbidden, "not in this access point's domain ("+pilotTestUIDDomain+")")

	// No project claim for anyone a directory did not assign.
	ctx, r := sessionCaller(t)
	p, refusal = h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3600), nil))
	if refusal != nil || p.Project != "" {
		t.Errorf("a local session: %+v %v", p, refusal)
	}
}

func TestJobIDTokenMalformedRequests(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	for name, spec := range map[string]string{
		"not JSON":      "READ",
		"unknown field": `{"name":"idtoken","scopes":["READ"],"lifetime":60,"subject":"bob"}`,
		"two values":    `{"name":"idtoken","scopes":["READ"],"lifetime":60} {}`,
		"no scopes":     idTokenSpec("idtoken", nil, 60),
		"scope shape":   idTokenSpec("idtoken", []string{"condor:/READ"}, 60),
		"zero lifetime": idTokenSpec("idtoken", []string{"READ"}, 0),
		"negative":      idTokenSpec("idtoken", []string{"READ"}, -5),
	} {
		t.Run(name, func(t *testing.T) {
			_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, spec, nil))
			wantRefusal(t, refusal, http.StatusBadRequest, "")
		})
	}
}

func TestJobIDTokenScopeOutsideAllowlist(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	_, refusal := h.planJobIDToken(ctx, r,
		idTokenForm(t, idTokenSpec("idtoken", []string{"READ", "ADMINISTRATOR"}, 3600), nil))
	wantRefusal(t, refusal, http.StatusForbidden, "ADMINISTRATOR")
}

func TestJobIDTokenLifetimeCap(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)

	week := int64(DefaultJobIDTokenMaxLifetime / time.Second)
	if _, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, week), nil)); refusal != nil {
		t.Fatalf("the default cap itself was refused: %s", refusal.msg)
	}
	_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, week+1), nil))
	wantRefusal(t, refusal, http.StatusBadRequest, "HTTP_API_JOB_IDTOKEN_MAX_LIFETIME")

	// A configured cap is a cap, not a hint: over it is refused, not
	// clamped.
	h.jobIDTokenMaxLifetime = time.Hour
	_, refusal = h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3601), nil))
	wantRefusal(t, refusal, http.StatusBadRequest, "3600")
	plan, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec("idtoken", []string{"READ"}, 3600), nil))
	if refusal != nil {
		t.Fatalf("a lifetime at the cap was refused: %s", refusal.msg)
	}
	if plan.Lifetime != time.Hour {
		t.Errorf("Lifetime = %v, want 1h", plan.Lifetime)
	}
}

func TestJobIDTokenBadNames(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	for _, name := range []string{"", ".", "..", "dir/idtoken", "../idtoken", "/etc/idtoken", `a\b`, "a\x00b"} {
		t.Run(name, func(t *testing.T) {
			_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t, idTokenSpec(name, []string{"READ"}, 60), nil))
			wantRefusal(t, refusal, http.StatusBadRequest, "")
		})
	}
}

func TestJobIDTokenNameCollidesWithUpload(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	_, refusal := h.planJobIDToken(ctx, r, idTokenForm(t,
		idTokenSpec("idtoken", []string{"READ"}, 60),
		map[string]string{"idtoken": "a file the caller uploaded"}))
	wantRefusal(t, refusal, http.StatusBadRequest, "uploaded file")
}

// spoolAd is a proc ad as fetchProcAdForSpool returns it.
func spoolAd(t *testing.T, proc int, transferInput string) *classad.ClassAd {
	t.Helper()
	ad := classad.New()
	for k, v := range map[string]any{
		"ClusterId":          int64(7),
		"ProcId":             int64(proc),
		"Cmd":                "pilot.sh",
		"TransferExecutable": true,
		"TransferInput":      transferInput,
	} {
		if err := ad.Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	return ad
}

func TestJobIDTokenNameMustBeInAllowSet(t *testing.T) {
	expects := spoolAd(t, 0, "config.ini,idtoken")
	if refusal := checkJobIDTokenAllowSet("idtoken", []*classad.ClassAd{expects}); refusal != nil {
		t.Fatalf("a name in the allow-set was refused: %s", refusal.msg)
	}

	// One proc of a cluster that would drop it is enough to refuse:
	// the token is the same for every proc, and that proc's pilot
	// would start without one.
	other := spoolAd(t, 1, "config.ini")
	refusal := checkJobIDTokenAllowSet("idtoken", []*classad.ClassAd{expects, other})
	wantRefusal(t, refusal, http.StatusBadRequest, "7.1")
	if strings.Contains(refusal.msg, "7.0") {
		t.Errorf("the refusal blames a proc that would accept the file: %s", refusal.msg)
	}
}

// A scoped credential cannot mint past itself, whatever the operator
// allows: the levels are bounded by the token the request came in with.
func TestJobIDTokenBoundedByCallerScopes(t *testing.T) {
	h, _ := idTokenTestHandler(t)
	spec := func(scopes ...string) *multipart.Form {
		return idTokenForm(t, idTokenSpec("idtoken", scopes, 3600), nil)
	}

	t.Run("session holds everything allowed", func(t *testing.T) {
		ctx, r := sessionCaller(t)
		if _, refusal := h.planJobIDToken(ctx, r, spec("READ", "ADVERTISE_STARTD", "ADVERTISE_MASTER")); refusal != nil {
			t.Fatalf("a browser session was refused: %s", refusal.msg)
		}
	})

	t.Run("API key with condor:/READ", func(t *testing.T) {
		ctx, r := sessionCaller(t)
		ctx = withAPIKeyScopes(ctx, []string{"condor:/READ"})
		if _, refusal := h.planJobIDToken(ctx, r, spec("READ")); refusal != nil {
			t.Fatalf("a level the key holds was refused: %s", refusal.msg)
		}
		_, refusal := h.planJobIDToken(ctx, r, spec("READ", "ADVERTISE_STARTD"))
		wantRefusal(t, refusal, http.StatusForbidden, "ADVERTISE_STARTD")
		_, refusal = h.planJobIDToken(ctx, r, spec("WRITE"))
		wantRefusal(t, refusal, http.StatusForbidden, "WRITE")
	})

	t.Run("OAuth2 grant with mcp:write", func(t *testing.T) {
		ctx, r := sessionCaller(t)
		ctx = withAPIKeyScopes(ctx, []string{"openid", "mcp:write"})
		if _, refusal := h.planJobIDToken(ctx, r, spec("READ", "WRITE")); refusal != nil {
			t.Fatalf("a level the grant holds was refused: %s", refusal.msg)
		}
		_, refusal := h.planJobIDToken(ctx, r, spec("ADVERTISE_STARTD"))
		wantRefusal(t, refusal, http.StatusForbidden, "ADVERTISE_STARTD")
	})

	t.Run("grant approved for nothing", func(t *testing.T) {
		ctx, r := sessionCaller(t)
		ctx = withAPIKeyScopes(ctx, nil)
		_, refusal := h.planJobIDToken(ctx, r, spec("READ"))
		wantRefusal(t, refusal, http.StatusForbidden, "no HTCondor authorization")
	})

	forwarded := func(t *testing.T, limits []string) (context.Context, *http.Request) {
		t.Helper()
		now := time.Now()
		var tok string
		var err error
		if limits == nil {
			tok, err = mintUnlimitedTestToken(h, now)
		} else {
			tok, err = generateMCPAccessJWT(filepath.Dir(h.signingKeyPath), "POOL", "alice@"+pilotTestUIDDomain,
				pilotTestTrustDomain, now.Unix(), now.Add(time.Hour).Unix(), limits)
		}
		if err != nil {
			t.Fatal(err)
		}
		ctx, r := sessionCaller(t)
		r.Header.Set("Authorization", "Bearer "+tok)
		return ctx, r
	}

	t.Run("forwarded IDTOKEN limited to READ", func(t *testing.T) {
		ctx, r := forwarded(t, []string{"READ"})
		if _, refusal := h.planJobIDToken(ctx, r, spec("READ")); refusal != nil {
			t.Fatalf("a level the token holds was refused: %s", refusal.msg)
		}
		_, refusal := h.planJobIDToken(ctx, r, spec("ADVERTISE_STARTD"))
		wantRefusal(t, refusal, http.StatusForbidden, "ADVERTISE_STARTD")
	})

	t.Run("forwarded IDTOKEN without limits", func(t *testing.T) {
		ctx, r := forwarded(t, nil)
		if _, refusal := h.planJobIDToken(ctx, r, spec("ADVERTISE_STARTD")); refusal != nil {
			t.Fatalf("an unlimited IDTOKEN was refused: %s", refusal.msg)
		}
	})

	t.Run("bearer that is not a JWT", func(t *testing.T) {
		ctx, r := sessionCaller(t)
		r.Header.Set("Authorization", "Bearer opaque-and-unknown")
		_, refusal := h.planJobIDToken(ctx, r, spec("READ"))
		wantRefusal(t, refusal, http.StatusForbidden, "")
	})
}

// mintUnlimitedTestToken is an IDTOKEN with no scope claim, the shape
// condor_token_create gives by default.
func mintUnlimitedTestToken(h *Handler, now time.Time) (string, error) {
	claims := jwt.MapClaims{
		"sub": "alice@" + pilotTestUIDDomain,
		"iss": pilotTestTrustDomain,
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tok.Header["kid"] = filepath.Base(h.signingKeyPath)
	return tok.SignedString([]byte("not the pool key; only the claims are read"))
}

// uploadTarEntries builds the tar the upload would spool and reads back
// each entry's content and mode by name.
func uploadTarEntries(t *testing.T, form *multipart.Form, extra ...spoolTarEntry) (map[string][]byte, map[string]int64) {
	t.Helper()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- writeMultipartTar(pw, form, extra...) }()
	entries := map[string][]byte{}
	modes := map[string]int64{}
	tr := tar.NewReader(pr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = b
		modes[hdr.Name] = hdr.Mode
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	return entries, modes
}

// The token that would be spooled, read back out of the tar the upload
// builds: its file, its mode, its claims and its signature -- and that it
// appears nowhere else.
func TestJobIDTokenMintedIntoTheTar(t *testing.T) {
	h, logPath := idTokenTestHandler(t)
	ctx, r := sessionCaller(t)
	form := idTokenForm(t,
		idTokenSpec("idtoken", []string{"read", "ADVERTISE_STARTD", "ADVERTISE_STARTD"}, 86400),
		map[string]string{"pilot.sh": "#!/bin/sh\n"})

	plan, refusal := h.planJobIDToken(ctx, r, form)
	if refusal != nil {
		t.Fatalf("refused: %s", refusal.msg)
	}
	if refusal := checkJobIDTokenAllowSet(plan.Name,
		[]*classad.ClassAd{spoolAd(t, 0, "idtoken")}); refusal != nil {
		t.Fatalf("allow-set refused: %s", refusal.msg)
	}
	before := time.Now()
	minted, err := h.mintJobIDToken(plan, "7.0")
	if err != nil {
		t.Fatal(err)
	}

	entries, modes := uploadTarEntries(t, form, minted.tarEntry())
	if _, ok := entries["pilot.sh"]; !ok {
		t.Error("the uploaded file is missing from the tar")
	}
	raw, ok := entries["idtoken"]
	if !ok {
		t.Fatalf("no idtoken entry in the tar; entries: %v", entries)
	}
	if modes["idtoken"] != 0o600 {
		t.Errorf("idtoken mode = %o, want 600", modes["idtoken"])
	}
	token := string(raw)
	if !htcondorSignatureValid(t, filepath.Dir(h.signingKeyPath), "POOL", token) {
		t.Error("the token is not signed with the pool key")
	}

	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		t.Fatal(err)
	}
	if got := claims["sub"]; got != "alice@"+pilotTestUIDDomain {
		t.Errorf("sub = %v, want alice@%s", got, pilotTestUIDDomain)
	}
	if got := claims["iss"]; got != pilotTestTrustDomain {
		t.Errorf("iss = %v, want %s", got, pilotTestTrustDomain)
	}
	if got := claims["scope"]; got != "condor:/READ condor:/ADVERTISE_STARTD" {
		t.Errorf("scope = %v, want condor:/READ condor:/ADVERTISE_STARTD", got)
	}
	exp, _ := claims["exp"].(float64)
	if want := before.Add(24 * time.Hour).Unix(); int64(exp) < want-1 || int64(exp) > want+5 {
		t.Errorf("exp = %d, want about %d", int64(exp), want)
	}
	jti, _ := claims["jti"].(string)
	if jti == "" || jti != minted.JTI {
		t.Errorf("jti = %q, recorded %q", jti, minted.JTI)
	}

	// The response says what was added, never the credential.
	info, err := json.Marshal(minted.info())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(info), token) || strings.Contains(string(info), strings.Split(token, ".")[2]) {
		t.Errorf("the response body carries the token: %s", info)
	}
	for _, want := range []string{`"name":"idtoken"`, "ADVERTISE_STARTD", "expires_at"} {
		if !strings.Contains(string(info), want) {
			t.Errorf("the response body does not say %s: %s", want, info)
		}
	}

	// The audit line names the jti and not the token.
	logged, err := os.ReadFile(logPath) //nolint:gosec // test log under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), strings.Split(token, ".")[2]) || strings.Contains(string(logged), token) {
		t.Error("the log carries the token")
	}
	if !strings.Contains(string(logged), jti) || !strings.Contains(string(logged), "Minted an IDTOKEN") {
		t.Errorf("the log has no audit line naming the jti:\n%s", logged)
	}
}

func TestParseJobIDTokenScopes(t *testing.T) {
	levels, rejected := ParseJobIDTokenScopes([]string{"read", " ADVERTISE_STARTD", "READ", "ADMINISTRATOR", "", "advertise_master"})
	if strings.Join(levels, ",") != "READ,ADVERTISE_STARTD,ADVERTISE_MASTER" {
		t.Errorf("levels = %v", levels)
	}
	if strings.Join(rejected, ",") != "ADMINISTRATOR" {
		t.Errorf("rejected = %v", rejected)
	}
}
