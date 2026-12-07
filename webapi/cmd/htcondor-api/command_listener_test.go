package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"
	"github.com/htcondor/golang-htcondor/logging"
)

// newCommandTestDaemon builds an HTTP_API daemon from knobs, with its log
// and audit journal in a temporary LOG.
func newCommandTestDaemon(t *testing.T, knobs map[string]string) *daemon.Daemon {
	t.Helper()
	var sb strings.Builder
	sb.WriteString("LOCAL_CONFIG_FILE =\nLOCAL_CONFIG_DIR =\nUSE_SHARED_PORT = false\n")
	sb.WriteString("LOG = " + t.TempDir() + "\n")
	for k, v := range knobs {
		fmt.Fprintf(&sb, "%s = %s\n", k, v)
	}
	cfgFile := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(cfgFile, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_CONFIG", cfgFile)
	cfg, err := config.NewWithOptions(config.ConfigOptions{Subsystem: "HTTP_API"})
	if err != nil {
		t.Fatal(err)
	}
	log, err := logging.New(&logging.Config{OutputPath: filepath.Join(t.TempDir(), "log")})
	if err != nil {
		t.Fatal(err)
	}
	d, err := daemon.New(daemon.Options{Subsys: "HTTP_API", Config: cfg, Logger: log, ShutdownGrace: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// claimSessionAs returns a client security config that resumes a session the
// daemon's command server attributes to identity.
func claimSessionAs(t *testing.T, identity string) *security.SecurityConfig {
	t.Helper()
	minted, err := security.MintClaimSession(security.GetSessionCache(), security.MintClaimOptions{
		Sinful:  "<127.0.0.1:1>",
		PeerFQU: identity,
	})
	if err != nil {
		t.Fatal(err)
	}
	cc := security.NewSessionCache()
	sid, err := security.ImportClaimSession(cc, minted.ClaimID(), security.ClaimSessionOptions{PeerFQU: "http_api@pool"})
	if err != nil {
		t.Fatal(err)
	}
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthToken},
		Authentication: security.SecurityOptional,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		SessionID:      sid,
		SessionCache:   cc,
	}
}

// TestCommandListenerServesAuditRead: with HTTP_API_COMMAND_LISTEN_ADDR set,
// a DAEMON identity reads the daemon's audit journal over AUDIT_READ on the
// command socket, and a READ identity is refused.
func TestCommandListenerServesAuditRead(t *testing.T) {
	d := newCommandTestDaemon(t, map[string]string{
		"AUDIT_FLUSH_INTERVAL": "0",
		"ALLOW_READ":           "*",
		"ALLOW_DAEMON":         "reader@pool",
	})
	j := d.Audit()
	if j == nil {
		t.Fatal("the daemon keeps no audit journal")
	}
	httpLn, err := d.Listener(func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := newCommandListener(context.Background(), d, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if cmd == nil {
		t.Fatal("no command listener for a set address")
	}

	const marker = "marker@pool"
	j.Record(context.Background(), cedaraudit.Event{
		Type:    cedaraudit.SessionCreated,
		Outcome: cedaraudit.Success,
		Peer:    "192.0.2.1:9618",
		User:    marker,
	})
	fctx, fcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer fcancel()
	if err := j.Flush(fctx); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	httpServed := make(chan struct{}, 1)
	go func() {
		served <- serveDaemon(ctx, d, httpLn, cmd, func(ctx context.Context, l net.Listener) error {
			if l != httpLn {
				t.Errorf("the HTTP server was handed %v, want %v", l.Addr(), httpLn.Addr())
			}
			httpServed <- struct{}{}
			<-ctx.Done()
			return nil
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-served
	})
	select {
	case <-httpServed:
	case <-time.After(10 * time.Second):
		t.Fatal("the HTTP listener was not served")
	}

	addr := cmd.ln.Addr().String()
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	errFound := errors.New("found")
	err = audit.ReadRemote(rctx, addr, claimSessionAs(t, "reader@pool"), audit.ReadRequest{FromSeq: 1}, audit.ReadCallbacks{
		Line: func(raw []byte) error {
			ad, err := audit.ParseLine(raw)
			if err != nil {
				return err
			}
			if user, _ := ad.EvaluateAttrString(audit.AttrUser); user == marker {
				return errFound
			}
			return nil
		},
	})
	if !errors.Is(err, errFound) {
		t.Fatalf("reading the journal over AUDIT_READ: %v; want the recorded event", err)
	}

	rctx, rcancel = context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	if err := audit.ReadRemote(rctx, addr, claimSessionAs(t, "alice@pool"), audit.ReadRequest{FromSeq: 1}, audit.ReadCallbacks{}); err == nil {
		t.Fatal("AUDIT_READ as alice@pool (READ) succeeded, want refused")
	}

	// The collector ad names the command socket as MyAddress.
	ad := classad.New()
	ad.InsertAttrString("MyAddress", "<"+httpLn.Addr().String()+">")
	cmd.augment(d, nil)(ad)
	got, _ := ad.EvaluateAttrString("MyAddress")
	if !strings.HasPrefix(got, "<"+addr) {
		t.Errorf("MyAddress = %q, want the command socket %s", got, addr)
	}
}

// TestCommandListenerUnset: with no address there is no command socket and
// the advertisement is left as it was.
func TestCommandListenerUnset(t *testing.T) {
	d := newCommandTestDaemon(t, nil)
	for _, addr := range []string{"", "  "} {
		cmd, err := newCommandListener(context.Background(), d, addr)
		if err != nil || cmd != nil {
			t.Fatalf("newCommandListener(%q) = %v, %v; want nil, nil", addr, cmd, err)
		}
		if cmd.augment(d, nil) != nil {
			t.Fatalf("augment with no command socket is not the base augment")
		}
	}
}
