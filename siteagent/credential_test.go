// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package siteagent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCredentialSubject(t *testing.T) {
	key, gen, ok := ParseCredentialSubject(CredentialSubject("job-key-001", 12))
	if !ok || key != "job-key-001" || gen != 12 {
		t.Fatalf("round trip: %q %d %v", key, gen, ok)
	}
	for _, bad := range []string{"", "job-key-001", "job-key-001.", "job-key-001.0", "job-key-001.-1", "job-key-001.01",
		"job-key-001.1.2", "x.1", "job-key-001.one"} {
		if _, _, ok := ParseCredentialSubject(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
}

func TestCredentialRequestCheck(t *testing.T) {
	ok := CredentialRequest{Name: "idtoken", Levels: []string{"READ", "ADVERTISE_STARTD"}}
	if err := ok.Check([]string{"out", "result.txt"}); err != nil {
		t.Fatalf("valid: %v", err)
	}
	many := make([]string, MaxCredentialLevels+1)
	for i := range many {
		many[i] = "L" + strings.Repeat("A", i)
	}
	for _, c := range []struct {
		req  CredentialRequest
		want string
	}{
		{CredentialRequest{Name: "", Levels: []string{"READ"}}, "empty"},
		{CredentialRequest{Name: "d/idtoken", Levels: []string{"READ"}}, "top of the job's directory"},
		{CredentialRequest{Name: "../idtoken", Levels: []string{"READ"}}, "leaves"},
		{CredentialRequest{Name: ".htcondor_x", Levels: []string{"READ"}}, ""},
		{CredentialRequest{Name: "out", Levels: []string{"READ"}}, "also an output"},
		{CredentialRequest{Name: "idtoken"}, "1 to"},
		{CredentialRequest{Name: "idtoken", Levels: many}, "1 to"},
		{CredentialRequest{Name: "idtoken", Levels: []string{"read"}}, "in capitals"},
		{CredentialRequest{Name: "idtoken", Levels: []string{"READ", "READ"}}, "twice"},
	} {
		err := c.req.Check([]string{"out"})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.req, err, c.want)
		}
	}
}

// The exchange refreshes the agent's token once when the server says
// it is not valid, as agent calls do.
func TestExchangeJobCredentialRefreshesOnce(t *testing.T) {
	var exchanges, refreshes atomic.Int32
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(Metadata{Issuer: srv.URL, TokenEndpoint: srv.URL + "/token",
			DeviceAuthorizationEndpoint: srv.URL + "/device"})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.PostForm.Get("grant_type") {
		case "refresh_token":
			refreshes.Add(1)
			_, _ = w.Write([]byte(`{"access_token":"fresh","refresh_token":"rt2","expires_in":3600}`))
		case GrantTypeTokenExchange:
			exchanges.Add(1)
			if r.PostForm.Get("actor_token") != "fresh" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_client","message":"The agent's token is not valid"}`))
				return
			}
			_, _ = w.Write([]byte(`{"access_token":" a.b.c ","issued_token_type":"` + TokenTypeJWT + `","token_type":"N_A","expires_in":60}`))
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()
	cl := NewClient(srv.URL, srv.Client())
	cl.Tokens = NewTokenSource(cl, nil, Token{AccessToken: "stale", RefreshToken: "rt", Expiry: time.Now().Add(time.Hour)}, nil)
	cred, err := cl.ExchangeJobCredential(t.Context(), "s", "job-key-001", 1)
	if err != nil {
		t.Fatal(err)
	}
	if cred.Token != "a.b.c" || time.Until(cred.Expiry) > time.Minute || exchanges.Load() != 2 || refreshes.Load() != 1 {
		t.Fatalf("credential %+v; %d exchanges, %d refreshes", cred, exchanges.Load(), refreshes.Load())
	}

	// With no refresh token, a refused agent token needs enrolling again.
	cl.Tokens = NewTokenSource(cl, nil, Token{AccessToken: "stale", Expiry: time.Now().Add(time.Hour)}, nil)
	if _, err := cl.ExchangeJobCredential(t.Context(), "s", "job-key-001", 1); !errors.Is(err, ErrReauthRequired) {
		t.Errorf("no refresh token: %v", err)
	}
}
