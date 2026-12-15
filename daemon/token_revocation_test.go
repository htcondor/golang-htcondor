package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/cedar/stream"
)

// A daemon's server security configs, built at startup and installed per
// level, refuse an IDTOKEN once a reconfig revokes it with
// SEC_TOKEN_REVOCATION_EXPR, and accept it again once a reconfig clears it --
// in the TOKEN handshake and in security.VerifyIDToken (a bearer IDTOKEN, as
// htc-ccb's WebSocket carrier checks one).
func TestServerSecurityConfigTokenRevocationFollowsReconfig(t *testing.T) {
	keyDir := t.TempDir()
	token, err := security.GenerateTestJWT(keyDir, "POOL", "alice@test.domain", "test.domain", time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	jti := jwtStringClaim(t, token, "jti")

	base := strings.Join([]string{
		"SEC_DEFAULT_AUTHENTICATION = REQUIRED",
		"SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS",
		"SEC_DEFAULT_ENCRYPTION = OPTIONAL",
		"SEC_DEFAULT_INTEGRITY = OPTIONAL",
		"SEC_PASSWORD_DIRECTORY = " + keyDir,
		"SEC_TOKEN_POOL_SIGNING_KEY_FILE = " + filepath.Join(keyDir, "POOL"),
		"TRUST_DOMAIN = test.domain",
	}, "\n") + "\n"
	d, cfgFile := newConfigDaemon(t, base)
	sc, err := d.ServerSecurityConfig(commands.DC_NOP, "DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	srv := cedarserver.New(sc)
	srv.Authorizer = func(_, _, user string) bool { return user == "alice@test.domain" }
	srv.Handle(commands.DC_NOP_READ, func(context.Context, *cedarserver.Conn) error { return nil }, "READ")
	if err := d.InstallSecurityLevels(srv); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ctx, l) }()

	expect := func(t *testing.T, revoked bool) {
		t.Helper()
		_, verr := security.VerifyIDToken(token, sc)
		herr := tokenHandshake(t, l.Addr().String(), token)
		if revoked {
			if !errors.Is(verr, security.ErrTokenRevoked) {
				t.Errorf("VerifyIDToken: %v, want ErrTokenRevoked", verr)
			}
			if herr == nil {
				t.Error("handshake with a revoked token succeeded")
			}
			return
		}
		if verr != nil {
			t.Errorf("VerifyIDToken: %v", verr)
		}
		if herr != nil {
			t.Errorf("handshake: %v", herr)
		}
	}

	t.Run("unset", func(t *testing.T) { expect(t, false) })

	writeDaemonConfig(t, cfgFile, base+`SEC_TOKEN_REVOCATION_EXPR = jti =?= "`+jti+`"`+"\n")
	d.Reconfigure()
	t.Run("revoked by jti", func(t *testing.T) { expect(t, true) })

	writeDaemonConfig(t, cfgFile, base+`SEC_TOKEN_REVOCATION_EXPR = jti =?= "something-else"`+"\n")
	d.Reconfigure()
	t.Run("expression changed", func(t *testing.T) { expect(t, false) })

	writeDaemonConfig(t, cfgFile, base+`SEC_TOKEN_BLACKLIST_EXPR = sub =?= "alice@test.domain"`+"\n")
	d.Reconfigure()
	t.Run("revoked by sub, old name", func(t *testing.T) { expect(t, true) })

	writeDaemonConfig(t, cfgFile, base)
	d.Reconfigure()
	t.Run("cleared", func(t *testing.T) { expect(t, false) })
}

// tokenHandshake authenticates to addr by IDTOKENS alone, with token.
func tokenHandshake(t *testing.T, addr, token string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = security.NewAuthenticator(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthToken},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		Command:        commands.DC_NOP_READ,
		Token:          token,
		SessionCache:   security.NewSessionCache(),
	}, stream.NewStream(conn)).ClientHandshake(ctx)
	return err
}

func jwtStringClaim(t *testing.T, token, name string) string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", token)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(b, &claims); err != nil {
		t.Fatal(err)
	}
	s, _ := claims[name].(string)
	if s == "" {
		t.Fatalf("token has no %s claim", name)
	}
	return s
}
