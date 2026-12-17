package htcondor

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	cedarversion "github.com/htcondor/cedar/version"
	"github.com/htcondor/golang-htcondor/version"
)

// checkAdvertised fails unless got is the version string this library
// publishes everywhere else, and a C++-style parse of it yields HTCondorCompat.
func checkAdvertised(t *testing.T, side, got string) {
	t.Helper()
	if want := version.CondorVersionString(version.GetBuild().BuildID()); got != want {
		t.Errorf("%s advertised %q, want %q", side, got, want)
	}
	v, ok := cedarversion.Parse(got)
	if !ok {
		t.Fatalf("%s advertised %q, which does not parse", side, got)
	}
	if v.String() != version.HTCondorCompat {
		t.Errorf("%s advertised release %s, want %s", side, v, version.HTCondorCompat)
	}
}

// TestClientHandshakeAdvertisesHTCondorCompat: a client built from HTCondor
// configuration tells the daemon it is HTCondorCompat, not cedar's default.
func TestClientHandshakeAdvertisesHTCondorCompat(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		SessionCache:   security.NewSessionCache(),
	})
	peer := make(chan string, 1)
	srv.Handle(int(commands.DC_NOP), func(_ context.Context, c *cedarserver.Conn) error {
		peer <- c.PeerVersion()
		return nil
	}, "READ")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })

	addr := fmt.Sprintf("<%s>", ln.Addr().String())
	if _, err := NewCollector(addr).WithConfig(mustConfig(t, fsOnlyConfig)).Ping(daemonContext(t)); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	checkAdvertised(t, "client", <-peer)
}

// TestServerHandshakeAdvertisesHTCondorCompat: a daemon's command socket built
// with GetServerSecurityConfig tells a connecting client it is HTCondorCompat.
func TestServerHandshakeAdvertisesHTCondorCompat(t *testing.T) {
	sc, err := GetServerSecurityConfig(mustConfig(t, `
SEC_DEFAULT_AUTHENTICATION = REQUIRED
SEC_DEFAULT_AUTHENTICATION_METHODS = FS
SEC_DEFAULT_CRYPTO_METHODS = AES
`), int(commands.DC_NOP), "DEFAULT")
	if err != nil {
		t.Fatalf("GetServerSecurityConfig: %v", err)
	}
	sc.SessionCache = security.NewSessionCache()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := cedarserver.New(sc)
	srv.Handle(int(commands.DC_NOP), func(context.Context, *cedarserver.Conn) error { return nil }, "ALLOW")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })

	hc, err := client.ConnectAndAuthenticate(daemonContext(t), fmt.Sprintf("<%s>", ln.Addr().String()), &security.SecurityConfig{
		Command:        int(commands.DC_NOP),
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
	})
	if err != nil {
		t.Fatalf("ConnectAndAuthenticate: %v", err)
	}
	defer func() { _ = hc.Close() }()
	neg := hc.GetSecurityNegotiation()
	if neg == nil || neg.ServerConfig == nil {
		t.Fatal("no negotiation recorded")
	}
	checkAdvertised(t, "server", neg.ServerConfig.RemoteVersion)
}
