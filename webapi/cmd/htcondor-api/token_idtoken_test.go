package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestParseTokenFetchIDTokenArgs(t *testing.T) {
	cfg, _, err := parseTokenFetchArgs([]string{"https://ap.example.edu", "--idtoken", "--lifetime", "8h"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IDToken || cfg.IDTokenLifetime != 8*time.Hour {
		t.Fatalf("cfg = %+v", cfg)
	}
	cfg, _, err = parseTokenFetchArgs([]string{"https://ap.example.edu", "--idtoken"})
	if err != nil || !cfg.IDToken || cfg.IDTokenLifetime != 0 {
		t.Fatalf("--idtoken alone: cfg %+v, err %v", cfg, err)
	}
	for name, args := range map[string][]string{
		"lifetime without idtoken": {"https://a", "--lifetime", "8h"},
		"zero lifetime":            {"https://a", "--idtoken", "--lifetime", "0s"},
		"not a duration":           {"https://a", "--idtoken", "--lifetime", "8"},
	} {
		if _, _, err := parseTokenFetchArgs(args); err == nil {
			t.Errorf("%s: accepted %q", name, args)
		}
	}
}

func TestFetchIDToken(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/idtoken" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		if gotAuth == "Bearer refused" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"Forbidden","message":"minting an IDTOKEN for you is disabled","code":403}`))
			return
		}
		_ = json.NewEncoder(w).Encode(idTokenResponse{
			Token: "a.b.c", TrustDomain: "ap.example.edu", Subject: "alice@example.edu",
			Scopes: []string{"READ", "WRITE"}, ExpiresAt: "2026-12-11T00:00:00Z",
		})
	}))
	defer srv.Close()

	got, err := fetchIDToken(t.Context(), srv.Client(), srv.URL+"/", "at", 8*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got.Token != "a.b.c" || got.TrustDomain != "ap.example.edu" {
		t.Errorf("response = %+v", got)
	}
	if gotAuth != "Bearer at" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotBody["lifetime"] != float64(8*3600) {
		t.Errorf("body = %v, want lifetime 28800", gotBody)
	}

	// No --lifetime leaves the choice to the server.
	if _, err := fetchIDToken(t.Context(), srv.Client(), srv.URL, "at", 0); err != nil {
		t.Fatal(err)
	}
	if _, set := gotBody["lifetime"]; set {
		t.Errorf("body = %v, want no lifetime", gotBody)
	}

	// A refusal carries the server's reason.
	_, err = fetchIDToken(t.Context(), srv.Client(), srv.URL, "refused", 0)
	if err == nil || !strings.Contains(err.Error(), "is disabled") {
		t.Errorf("refusal: %v", err)
	}
	// A server without the endpoint says so.
	_, err = fetchIDToken(t.Context(), srv.Client(), srv.URL+"/elsewhere", "at", 0)
	if err == nil || !strings.Contains(err.Error(), "does not offer IDTOKENs") {
		t.Errorf("no endpoint: %v", err)
	}
}

func idTokenExpiring(t *testing.T, exp time.Time) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "ap.example.edu", "sub": "alice@example.edu", "exp": exp.Unix(),
	}).SignedString([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestValidIDToken(t *testing.T) {
	tokensDir := useTokenHome(t)
	now := time.Now()
	path := filepath.Join(tokensDir, "ap.example.edu"+idTokenSuffix)

	if _, ok := validIDToken("ap.example.edu", now); ok {
		t.Fatal("valid with no file")
	}
	for name, tc := range map[string]struct {
		content string
		valid   bool
	}{
		"an hour left":   {idTokenExpiring(t, now.Add(time.Hour)), true},
		"a minute left":  {idTokenExpiring(t, now.Add(time.Minute)), false},
		"expired":        {idTokenExpiring(t, now.Add(-time.Hour)), false},
		"not a JWT":      {"opaque", false},
		"trailing space": {idTokenExpiring(t, now.Add(time.Hour)) + "\n", true},
	} {
		if err := saveIDToken(path, tc.content); err != nil {
			t.Fatal(err)
		}
		if _, ok := validIDToken("ap.example.edu", now); ok != tc.valid {
			t.Errorf("%s: valid = %v, want %v", name, ok, tc.valid)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

// A valid IDTOKEN on disk ends "token fetch --idtoken" before it asks the
// network, or the store's key, for anything.
func TestTokenFetchIDTokenStopsAtAValidOne(t *testing.T) {
	useFakeKeys(t)
	tokensDir := useTokenHome(t)
	if err := saveIDToken(filepath.Join(tokensDir, "ap.example.edu"+idTokenSuffix),
		idTokenExpiring(t, time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	// Nothing listens here: reaching for it fails the test.
	if err := runTokenFetch([]string{"https://127.0.0.1:1", "--trust-domain", "ap.example.edu", "--idtoken"}); err != nil {
		t.Fatalf("token fetch --idtoken with a valid IDTOKEN: %v", err)
	}
}

func TestTokenDeleteRemovesTheIDToken(t *testing.T) {
	useFakeKeys(t)
	tokensDir := useTokenHome(t)
	storePath, _ := getTokenStorePath()
	newStore(t, storePath, protectionKeychain, "a.example.edu")
	writeAccessToken(t, tokensDir, "a.example.edu")
	idt := filepath.Join(tokensDir, "a.example.edu"+idTokenSuffix)
	if err := saveIDToken(idt, "x.y.z"); err != nil {
		t.Fatal(err)
	}
	if err := runTokenDelete([]string{"a.example.edu"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(idt); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the IDTOKEN survived token delete")
	}
}
