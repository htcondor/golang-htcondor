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

//go:build integration

package htcondor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os/user"
	"strings"
	"testing"
	"time"
)

// The schedd issues this process's user an IDTOKEN, authenticated by
// FS, as condor_token_fetch gets one.
func TestFetchSessionTokenIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	h := SetupCondorHarnessWithConfig(t, "DAEMON_LIST = MASTER, COLLECTOR, SCHEDD\n")
	if err := h.WaitForSchedd(30 * time.Second); err != nil {
		t.Fatal(err)
	}
	cfg, err := h.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	resolve, _, err := LocalDaemonAddress(cfg, "SCHEDD")
	if err != nil {
		t.Fatal(err)
	}
	addr, err := resolve()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tok, err := FetchSessionToken(ctx, cfg, addr, SessionTokenRequest{Lifetime: 10 * time.Minute, Authorizations: []string{"READ", "WRITE"}})
	if err != nil {
		t.Fatalf("FetchSessionToken: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Sub   string  `json:"sub"`
		Iss   string  `json:"iss"`
		Exp   float64 `json:"exp"`
		Iat   float64 `json:"iat"`
		Scope string  `json:"scope"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatal(err)
	}
	me, _ := user.Current()
	if !strings.HasPrefix(claims.Sub, me.Username+"@") || claims.Iss != HarnessTrustDomain {
		t.Fatalf("claims %+v, want sub %s@..., iss %s", claims, me.Username, HarnessTrustDomain)
	}
	if life := claims.Exp - claims.Iat; life <= 0 || life > 600 {
		t.Fatalf("lifetime %v s, asked for 600", life)
	}
	if !strings.Contains(claims.Scope, "READ") || !strings.Contains(claims.Scope, "WRITE") || strings.Contains(claims.Scope, "ADMINISTRATOR") {
		t.Fatalf("scope %q", claims.Scope)
	}
}
