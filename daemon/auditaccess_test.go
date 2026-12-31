package daemon

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/audit"
)

// auditAccessServer is a daemon with a journal and SEC_* policies that leave
// authentication and encryption optional at every level. Peers authenticate
// by IDTOKENS or, added to what the configuration gives, CLAIMTOBE.
type auditAccessServer struct {
	d       *Daemon
	addr    string
	keyDir  string
	cfgFile string
	base    string
	records chan slog.Record
}

func startAuditAccessServer(t *testing.T) *auditAccessServer {
	t.Helper()
	s := &auditAccessServer{keyDir: t.TempDir(), records: make(chan slog.Record, 64)}
	// Creates the signing key the configuration names.
	if _, err := security.GenerateTestJWT(s.keyDir, "POOL", "x@test.domain", "test.domain", time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	s.base = strings.Join([]string{
		"LOG = " + t.TempDir(),
		"AUDIT_FLUSH_INTERVAL = 0",
		"SEC_DEFAULT_AUTHENTICATION = OPTIONAL",
		"SEC_DEFAULT_ENCRYPTION = OPTIONAL",
		"SEC_DEFAULT_INTEGRITY = OPTIONAL",
		"SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS",
		// AUDIT_READ negotiates under SEC_DAEMON_*, not SEC_READ_*.
		"SEC_READ_AUTHENTICATION_METHODS = FS",
		"SEC_PASSWORD_DIRECTORY = " + s.keyDir,
		"SEC_TOKEN_POOL_SIGNING_KEY_FILE = " + filepath.Join(s.keyDir, "POOL"),
		"TRUST_DOMAIN = test.domain",
		"ALLOW_READ = *",
	}, "\n") + "\n"
	s.d, s.cfgFile = newConfigDaemon(t, s.base)
	if s.d.Audit() == nil {
		t.Fatal("the daemon keeps no journal")
	}
	sc, err := s.d.ServerSecurityConfig(commands.DC_NOP, "DEFAULT")
	if err != nil {
		t.Fatal(err)
	}
	sc.SessionCache = security.NewSessionCache()
	srv := cedarserver.New(sc)
	az, err := s.d.NewAuthz(AuthzOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srv.Authorizer = az.Authorize
	if err := s.d.InstallSecurityLevels(srv); err != nil {
		t.Fatal(err)
	}
	levels := srv.SecurityConfigForCommand
	srv.SecurityConfigForCommand = func(command int) *security.SecurityConfig {
		c := *levels(command)
		c.AuthMethods = append(slices.Clone(c.AuthMethods), security.AuthClaimToBe)
		return &c
	}
	srv.Handle(commands.DC_NOP_READ, func(context.Context, *cedarserver.Conn) error { return nil }, "READ")
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	serve := az.Serve(srv, slog.New(&recordHandler{ch: s.records}))
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		<-served
		// Its writer would otherwise race the removal of LOG.
		if err := s.d.Audit().Close(); err != nil {
			t.Errorf("closing the journal: %v", err)
		}
	})
	return s
}

func (s *auditAccessServer) configure(t *testing.T, knobs string) {
	t.Helper()
	writeDaemonConfig(t, s.cfgFile, s.base+knobs+"\n")
	s.d.Reconfigure()
}

func (s *auditAccessServer) read(t *testing.T, sec *security.SecurityConfig) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	lines := 0
	err := audit.ReadRemote(ctx, s.addr, sec, audit.ReadRequest{FromSeq: 1}, audit.ReadCallbacks{
		Line: func([]byte) error { lines++; return nil },
	})
	if (err == nil) != (lines > 0) {
		t.Errorf("read %d records with error %v", lines, err)
	}
	return err
}

// tokenClient offers token and leaves authentication and encryption optional.
func tokenClient(token string) *security.SecurityConfig {
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthToken},
		Authentication: security.SecurityOptional,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		Token:          token,
		SessionCache:   security.NewSessionCache(),
	}
}

// Who may read the journal, by ALLOW_AUDIT, ALLOW_DAEMON and the scopes of the
// reader's token.
func TestAuditReadAccess(t *testing.T) {
	const auditd = "auditd@test.domain"
	s := startAuditAccessServer(t)
	for _, tc := range []struct {
		name   string
		knobs  string
		scopes []string
		refuse string // in the refusal; "" admits
		log    map[string]string
	}{
		{name: "DAEMON token, ALLOW_DAEMON", knobs: "ALLOW_DAEMON = " + auditd, scopes: []string{"DAEMON"}},
		{name: "unlimited token, ALLOW_DAEMON", knobs: "ALLOW_DAEMON = " + auditd},
		{name: "READ token, ALLOW_DAEMON", knobs: "ALLOW_DAEMON = " + auditd, scopes: []string{"READ"},
			refuse: "limited to READ", log: map[string]string{"level": "DAEMON", "authorization_limits": "READ"}},
		{name: "not in ALLOW_DAEMON", knobs: "ALLOW_DAEMON = condor@test.domain", scopes: []string{"DAEMON"},
			refuse: "does not hold DAEMON", log: map[string]string{"level": "DAEMON", "allow_knob": "ALLOW_DAEMON", "user": auditd}},

		{name: "READ token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"READ"}},
		{name: "READ token, ALLOW_AUDIT_TESTD", knobs: "ALLOW_AUDIT_TESTD = " + auditd, scopes: []string{"READ"}},
		{name: "DAEMON token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"DAEMON"}},
		{name: "ADMINISTRATOR token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"ADMINISTRATOR"}},
		{name: "unlimited token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd},
		{name: "ADVERTISE_STARTD and READ token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"ADVERTISE_STARTD", "READ"}},
		// ALLOW_AUDIT readers with token limits need READ among them: a level
		// that implies READ passes the command's READ check, not this one.
		{name: "ADVERTISE_STARTD token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"ADVERTISE_STARTD"},
			refuse: "limited to ADVERTISE_STARTD, without READ", log: map[string]string{"level": "READ", "authorization_limits": "ADVERTISE_STARTD"}},
		{name: "WRITE token, ALLOW_AUDIT", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"WRITE"},
			refuse: "limited to WRITE, without READ", log: map[string]string{"level": "READ", "authorization_limits": "WRITE"}},
		{name: "in ALLOW_DAEMON, not ALLOW_AUDIT", knobs: "ALLOW_AUDIT = other@test.domain\nALLOW_DAEMON = " + auditd, scopes: []string{"DAEMON"},
			refuse: "ALLOW_AUDIT and DENY_AUDIT", log: map[string]string{"allow_knob": "ALLOW_AUDIT", "user": auditd}},
		{name: "DENY_AUDIT", knobs: "ALLOW_AUDIT = *\nDENY_AUDIT = " + auditd, scopes: []string{"READ"},
			refuse: "ALLOW_AUDIT and DENY_AUDIT", log: map[string]string{"deny_knob": "DENY_AUDIT"}},
		{name: "token without READ", knobs: "ALLOW_AUDIT = " + auditd, scopes: []string{"CLIENT"},
			refuse: "DENIED", log: map[string]string{"level": "READ", "authorization_limits": "CLIENT"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.configure(t, tc.knobs)
			token, err := security.GenerateTestJWT(s.keyDir, "POOL", auditd, "test.domain", time.Hour, tc.scopes)
			if err != nil {
				t.Fatal(err)
			}
			err = s.read(t, tokenClient(token))
			if tc.refuse == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Fatalf("error %v, want one naming %q", err, tc.refuse)
			}
			tc.log["command"] = "AUDIT_READ"
			(&authzServer{t: t, records: s.records}).expectDenial(tc.log)
		})
	}
}

// A refusal made after cedar dispatched the read is in the journal.
func TestAuditReadRefusalJournaled(t *testing.T) {
	s := startAuditAccessServer(t)
	s.configure(t, "ALLOW_AUDIT = auditd@test.domain")
	for _, user := range []string{"mallory@test.domain", "auditd@test.domain"} {
		token, err := security.GenerateTestJWT(s.keyDir, "POOL", user, "test.domain", time.Hour, []string{"READ"})
		if err != nil {
			t.Fatal(err)
		}
		if user == "mallory@test.domain" {
			if err := s.read(t, tokenClient(token)); !errors.Is(err, audit.ErrReadRefused) {
				t.Fatalf("error %v, want ErrReadRefused", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.d.Audit().Flush(ctx); err != nil {
				t.Fatal(err)
			}
			continue
		}
		found := false
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := audit.ReadRemote(ctx, s.addr, tokenClient(token), audit.ReadRequest{FromSeq: 1}, audit.ReadCallbacks{
			Line: func(raw []byte) error {
				ad, err := audit.ParseLine(raw)
				if err != nil {
					return err
				}
				typ, _ := ad.EvaluateAttrString(audit.AttrType)
				who, _ := ad.EvaluateAttrString(audit.AttrUser)
				cmd, _ := ad.EvaluateAttrInt(audit.AttrCommand)
				found = found || (typ == "authz.denied" && who == "mallory@test.domain" && cmd == commands.AUDIT_READ)
				return nil
			},
		}); err != nil {
			t.Fatal(err)
		}
		if !found {
			t.Error("the journal does not hold the refusal")
		}
	}
}

// A peer that only claims an identity, or gives none, is refused even where
// ALLOW_AUDIT admits everyone: when it negotiates the read, and when it
// resumes a session it negotiated for a READ command.
func TestAuditReadNeedsProvenIdentity(t *testing.T) {
	s := startAuditAccessServer(t)
	s.configure(t, "ALLOW_AUDIT = *")
	claim := func() *security.SecurityConfig {
		c := tokenClient("")
		c.AuthMethods = []security.AuthMethod{security.AuthClaimToBe}
		return c
	}
	t.Run("CLAIMTOBE", func(t *testing.T) {
		// Refused in the handshake, where the method is not offered.
		if err := s.read(t, claim()); err == nil || errors.Is(err, audit.ErrReadRefused) {
			t.Fatalf("error %v, want the handshake refused", err)
		}
	})
	t.Run("no authentication", func(t *testing.T) {
		c := claim()
		c.Authentication = security.SecurityNever
		if err := s.read(t, c); err == nil {
			t.Fatal("read the journal")
		}
	})
	t.Run("resumed CLAIMTOBE session", func(t *testing.T) {
		c := claim()
		c.Authentication = security.SecurityRequired
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		nop := *c
		nop.Command = commands.DC_NOP_READ
		cl, err := client.ConnectAndAuthenticate(ctx, s.addr, &nop)
		if err != nil {
			t.Fatalf("DC_NOP_READ by CLAIMTOBE: %v", err)
		}
		c.SessionID = cl.GetSecurityNegotiation().SessionId
		_ = cl.Close()
		if c.SessionID == "" {
			t.Fatal("no session to resume")
		}
		err = s.read(t, c)
		if !errors.Is(err, audit.ErrReadRefused) || !strings.Contains(err.Error(), "proves the peer's identity") {
			t.Fatalf("error %v, want the session refused", err)
		}
	})
}
