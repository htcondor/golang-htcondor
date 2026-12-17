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

package startd

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/version"
)

// checkAdvertised fails unless got is the CondorVersion this library
// publishes everywhere else.
func checkAdvertised(t *testing.T, got string) {
	t.Helper()
	if want := version.CondorVersionString(version.GetBuild().BuildID()); got != want {
		t.Errorf("peer saw version %q, want %q", got, want)
	}
}

// TestClaimSessionAdvertisesHTCondorCompat: a command resumed on a claim
// session tells the startd we are HTCondorCompat.
func TestClaimSessionAdvertisesHTCondorCompat(t *testing.T) {
	f := newFakeStartd(t)
	got := make(chan string, 1)
	f.srv.Handle(cmdReleaseClaim, func(ctx context.Context, c *cedarserver.Conn) error {
		if _, err := message.NewMessageFromStream(c.Stream).GetString(ctx); err != nil {
			return err
		}
		got <- c.PeerVersion()
		return nil
	}, "READ")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.client(t).ReleaseClaim(ctx); err != nil {
		t.Fatalf("ReleaseClaim: %v", err)
	}
	select {
	case v := <-got:
		checkAdvertised(t, v)
	case <-ctx.Done():
		t.Fatal("startd never received RELEASE_CLAIM")
	}
}

// TestAdminCapabilityAdvertisesHTCondorCompat: a command sent on the
// administrative capability tells the startd we are HTCondorCompat.
func TestAdminCapabilityAdvertisesHTCondorCompat(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := fmt.Sprintf("<%s>", ln.Addr().String())
	capability := "admin_" + addr + "#1762500000#3#" + testSessionInfo + testSecret

	cache := security.NewSessionCache()
	if _, err := security.ImportClaimSession(cache, capability, security.ClaimSessionOptions{
		PeerAddr:           addr,
		PeerFQU:            collectorSideFQU,
		ExtraValidCommands: []int{cmdVacateClaim},
	}); err != nil {
		t.Fatalf("server ImportClaimSession: %v", err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityOptional,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		SessionCache:   cache,
	})
	got := make(chan string, 1)
	srv.Handle(cmdVacateClaim, func(ctx context.Context, c *cedarserver.Conn) error {
		if _, err := message.NewMessageFromStream(c.Stream).GetString(ctx); err != nil {
			return err
		}
		got <- c.PeerVersion()
		return nil
	}, "ADMINISTRATOR")
	sctx, scancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(sctx, ln) }()
	t.Cleanup(func() { scancel(); _ = ln.Close() })

	a, err := NewAdminFromAd(adWith(map[string]any{"MyAddress": addr, AdminCapabilityAttr: capability}), true, nil)
	if err != nil {
		t.Fatalf("NewAdminFromAd: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.VacateClaim(ctx, "slot1@host", false); err != nil {
		t.Fatalf("VacateClaim: %v", err)
	}
	select {
	case v := <-got:
		checkAdvertised(t, v)
	case <-ctx.Done():
		t.Fatal("startd never received VACATE_CLAIM")
	}
}
