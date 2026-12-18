package httpserver

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

func TestScheddAdminIdentity(t *testing.T) {
	for _, tc := range []struct{ configured, uid, want string }{
		{"", "chtc.wisc.edu", "condor@chtc.wisc.edu"},
		{"  ", "chtc.wisc.edu", "condor@chtc.wisc.edu"},
		{"htcondor-api", "chtc.wisc.edu", "htcondor-api@chtc.wisc.edu"},
		{"admin@other.example", "chtc.wisc.edu", "admin@other.example"},
		{"admin@other.example", "", "admin@other.example"},
		{"", "", ""},
	} {
		if got := scheddAdminIdentity(tc.configured, tc.uid); got != tc.want {
			t.Errorf("scheddAdminIdentity(%q, %q) = %q, want %q", tc.configured, tc.uid, got, tc.want)
		}
	}
}

// adminPool is an access point in miniature: a signing key the schedd
// verifies, a daemon token that is NOT the schedd's administrator (as on a
// containerised access point, where it is a pool token issued for another
// daemon), and a schedd that reports who each record command came from.
type adminPool struct {
	keyDir string
	cfg    *config.Config
	addr   string

	mu    sync.Mutex
	calls []adminCall
}

type adminCall struct {
	cmd    int
	user   string
	limits []string
}

const adminPoolDaemonIdentity = "SCHEDD_ap@cm.pool.example"

// adminPoolConfig is the schedd's configuration as DC_CONFIG_VAL reports
// it; any other name is not defined.
var adminPoolConfig = map[string]string{
	"QUEUE_SUPER_USERS": "condor, alice",
	"UID_DOMAIN":        "pool.example",
	"GENERIC_POOL":      "gen%02d:1-3",
}

func newAdminPool(t *testing.T) *adminPool {
	t.Helper()
	p := &adminPool{keyDir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(p.keyDir, "POOL"), []byte("admin-pool-test-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	daemonTok, err := security.GenerateJWT(p.keyDir, "POOL", adminPoolDaemonIdentity, "pool.example",
		now.Add(-time.Minute).Unix(), now.Add(time.Hour).Unix(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tokenDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(tokenDir, "daemon"), []byte(daemonTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.cfg = clientConfigFrom(t, `
SEC_CLIENT_AUTHENTICATION = REQUIRED
SEC_CLIENT_AUTHENTICATION_METHODS = IDTOKENS
SEC_CLIENT_CRYPTO_METHODS = AES
SEC_TOKEN_DIRECTORY = `+tokenDir+`
TRUST_DOMAIN = pool.example
UID_DOMAIN = pool.example
`)

	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:             []security.AuthMethod{security.AuthToken},
		Authentication:          security.SecurityRequired,
		CryptoMethods:           []security.CryptoMethod{security.CryptoAES},
		Encryption:              security.SecurityOptional,
		Integrity:               security.SecurityOptional,
		TrustDomain:             "pool.example",
		TokenPoolSigningKeyFile: filepath.Join(p.keyDir, "POOL"),
		SessionCache:            security.NewSessionCache(),
	})
	record := func(cmd int, c *cedarserver.Conn) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.calls = append(p.calls, adminCall{cmd: cmd, user: c.AuthorizationUser(), limits: c.AuthorizationLimits()})
	}
	srv.Handle(commands.QUERY_USERREC_ADS, func(ctx context.Context, c *cedarserver.Conn) error {
		record(commands.QUERY_USERREC_ADS, c)
		if _, err := message.NewMessageFromStream(c.Stream).GetClassAd(ctx); err != nil {
			return err
		}
		out := message.NewMessageForStream(c.Stream)
		summary := classad.New()
		_ = summary.Set("MyType", "Summary")
		if err := out.PutClassAd(ctx, summary); err != nil {
			return err
		}
		return out.FinishMessage(ctx)
	}, "READ")
	srv.Handle(int(commands.DC_CONFIG_VAL), func(ctx context.Context, c *cedarserver.Conn) error {
		record(int(commands.DC_CONFIG_VAL), c)
		name, err := message.NewMessageFromStream(c.Stream).GetString(ctx)
		if err != nil {
			return err
		}
		val, ok := adminPoolConfig[name]
		if !ok {
			val = "Not defined"
		}
		out := message.NewMessageForStream(c.Stream)
		if err := out.PutString(ctx, val); err != nil {
			return err
		}
		return out.FinishMessage(ctx)
	}, "READ")
	srv.Handle(commands.ENABLE_USERREC, func(ctx context.Context, c *cedarserver.Conn) error {
		record(commands.ENABLE_USERREC, c)
		in := message.NewMessageFromStream(c.Stream)
		n, err := in.GetInt(ctx)
		if err != nil {
			return err
		}
		for range n {
			if _, err := in.GetClassAd(ctx); err != nil {
				return err
			}
		}
		reply := classad.New()
		_ = reply.Set("Result", 0)
		_ = reply.Set("NumAds", 1)
		out := message.NewMessageForStream(c.Stream)
		if err := out.PutClassAd(ctx, reply); err != nil {
			return err
		}
		return out.FinishMessage(ctx)
	}, "ADMINISTRATOR")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })
	p.addr = fmt.Sprintf("<%s>", ln.Addr().String())
	return p
}

func (p *adminPool) recorded() []adminCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func (p *adminPool) handler(t *testing.T, signingKey, adminIdentity string) *Handler {
	t.Helper()
	h := &Handler{
		signingKeyPath: signingKey,
		trustDomain:    "pool.example",
		uidDomain:      "pool.example",
		clientConfig:   p.cfg,
	}
	h.placementOnboard.records = htcondor.NewSchedd("ap", p.addr).WithConfig(p.cfg)
	h.initScheddAdminCredential(adminIdentity)
	return h
}

// The record calls reach the schedd as the administrator identity, limited
// to READ and ADMINISTRATOR, even from a context that asks for the daemon's
// credential -- which the schedd sees as a different identity.
func TestRecordsUseTheScheddAdminCredential(t *testing.T) {
	p := newAdminPool(t)
	h := p.handler(t, filepath.Join(p.keyDir, "POOL"), "")
	ctx := htcondor.WithDaemonCredential(context.Background(), "test")

	records := h.placementRecords()
	if _, err := records.QueryUserRecords(ctx, &htcondor.UserRecordQueryOptions{Constraint: "true"}); err != nil {
		t.Fatalf("QueryUserRecords: %v", err)
	}
	if _, err := records.EnableUserRecord(ctx, htcondor.UserRecordOwner, "alice@pool.example"); err != nil {
		t.Fatalf("EnableUserRecord: %v", err)
	}

	calls := p.recorded()
	if len(calls) != 2 {
		t.Fatalf("schedd saw %d calls, want 2: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.user != "condor@pool.example" {
			t.Errorf("command %d authenticated as %q, want condor@pool.example (the daemon is %s)", c.cmd, c.user, adminPoolDaemonIdentity)
		}
		if !slices.Equal(c.limits, []string{"READ", "ADMINISTRATOR"}) {
			t.Errorf("command %d limits = %v, want [READ ADMINISTRATOR]", c.cmd, c.limits)
		}
	}
}

func TestScheddAdminIdentityIsConfigurable(t *testing.T) {
	p := newAdminPool(t)
	h := p.handler(t, filepath.Join(p.keyDir, "POOL"), "htcondor-api")
	if _, err := h.placementRecords().QueryProjectRecords(context.Background(), &htcondor.UserRecordQueryOptions{Constraint: "true"}); err != nil {
		t.Fatalf("QueryProjectRecords: %v", err)
	}
	if calls := p.recorded(); len(calls) != 1 || calls[0].user != "htcondor-api@pool.example" {
		t.Fatalf("calls = %+v, want one as htcondor-api@pool.example", calls)
	}
}

// Without a signing key there is no administrator credential, and a record
// call goes out on the credential its caller chose -- here the daemon's.
func TestRecordsWithoutSigningKeyUseTheCallersCredential(t *testing.T) {
	p := newAdminPool(t)
	h := p.handler(t, "", "")
	if h.scheddAdmin != nil {
		t.Fatal("an administrator credential was set up without a signing key")
	}
	ctx := htcondor.WithDaemonCredential(context.Background(), "test")
	if _, err := h.placementRecords().QueryUserRecords(ctx, &htcondor.UserRecordQueryOptions{Constraint: "true"}); err != nil {
		t.Fatalf("QueryUserRecords: %v", err)
	}
	if calls := p.recorded(); len(calls) != 1 || calls[0].user != adminPoolDaemonIdentity {
		t.Fatalf("calls = %+v, want one as %s", calls, adminPoolDaemonIdentity)
	}
}

// A token that cannot be minted fails the call. It does not fall back to
// the daemon's credential.
func TestScheddAdminMintFailureDoesNotFallBack(t *testing.T) {
	p := newAdminPool(t)
	h := p.handler(t, filepath.Join(t.TempDir(), "missing-key"), "")
	ctx := htcondor.WithDaemonCredential(context.Background(), "test")
	if _, err := h.placementRecords().QueryUserRecords(ctx, &htcondor.UserRecordQueryOptions{Constraint: "true"}); err == nil {
		t.Fatal("QueryUserRecords succeeded with no key to mint the administrator credential")
	}
	if calls := p.recorded(); len(calls) != 0 {
		t.Fatalf("the schedd was reached anyway: %+v", calls)
	}
}

// The revocation oracle's single-record read uses the administrator
// credential too.
func TestUserRecordLookupUsesTheScheddAdminCredential(t *testing.T) {
	p := newAdminPool(t)
	h := p.handler(t, filepath.Join(p.keyDir, "POOL"), "")
	h.placementOnboard.records = nil
	h.schedd = htcondor.NewSchedd("ap", p.addr).WithConfig(p.cfg)
	_, _ = h.userRecordLookup().GetUserRecord(context.Background(), "alice@pool.example")
	if calls := p.recorded(); len(calls) != 1 || calls[0].user != "condor@pool.example" {
		t.Fatalf("calls = %+v, want one as condor@pool.example", calls)
	}
}

// configReadHandler is p.handler with the schedd the configuration is read
// from.
func (p *adminPool) configReadHandler(t *testing.T, signingKey string) *Handler {
	t.Helper()
	h := p.handler(t, signingKey, "")
	h.placementOnboard.records = nil
	h.schedd = htcondor.NewSchedd("ap", p.addr).WithConfig(p.cfg)
	return h
}

// configReads makes the two configuration reads: the generic account pool
// and AP_GENERIC_OS_USERS (from the access point's knob), and the queue
// superusers.
func configReads(ctx context.Context, t *testing.T, h *Handler) {
	t.Helper()
	h.genericOS = genericPool{knob: "GENERIC_POOL"}
	names, _, err := h.genericPoolNames(ctx)
	if err != nil {
		t.Fatalf("genericPoolNames: %v", err)
	}
	if !slices.Equal(names, []string{"gen01", "gen02", "gen03"}) {
		t.Fatalf("pool = %v, want gen01..gen03", names)
	}
	users, err := h.queueSuperUserSource().QueueSuperUsers(ctx)
	if err != nil {
		t.Fatalf("QueueSuperUsers: %v", err)
	}
	if !slices.Contains(users, "alice@pool.example") {
		t.Fatalf("queue superusers = %v, want alice@pool.example among them", users)
	}
}

// The access point's configuration is read as the administrator identity,
// not the daemon's.
func TestConfigReadsUseTheScheddAdminCredential(t *testing.T) {
	p := newAdminPool(t)
	h := p.configReadHandler(t, filepath.Join(p.keyDir, "POOL"))
	configReads(htcondor.WithDaemonCredential(context.Background(), "test"), t, h)
	calls := p.recorded()
	// GENERIC_POOL, AP_GENERIC_OS_USERS, QUEUE_SUPER_USERS, UID_DOMAIN.
	if len(calls) != 4 {
		t.Fatalf("schedd saw %d calls, want 4: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.cmd != int(commands.DC_CONFIG_VAL) || c.user != "condor@pool.example" {
			t.Errorf("command %d authenticated as %q, want DC_CONFIG_VAL as condor@pool.example", c.cmd, c.user)
		}
	}
}

// Without an administrator credential the reads use the daemon's, even
// from a request made for somebody else.
func TestConfigReadsWithoutSigningKeyUseTheDaemonCredential(t *testing.T) {
	p := newAdminPool(t)
	h := p.configReadHandler(t, "")
	configReads(htcondor.WithUserRequest(context.Background(), "test"), t, h)
	calls := p.recorded()
	if len(calls) != 4 {
		t.Fatalf("schedd saw %d calls, want 4: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.user != adminPoolDaemonIdentity {
			t.Errorf("command %d authenticated as %q, want %s", c.cmd, c.user, adminPoolDaemonIdentity)
		}
	}
}

// A token that cannot be minted fails the reads; they do not fall back to
// the daemon's credential.
func TestConfigReadsMintFailureDoesNotFallBack(t *testing.T) {
	p := newAdminPool(t)
	h := p.configReadHandler(t, filepath.Join(t.TempDir(), "missing-key"))
	h.genericOS = genericPool{knob: "GENERIC_POOL"}
	ctx := htcondor.WithDaemonCredential(context.Background(), "test")
	if _, _, err := h.genericPoolNames(ctx); err == nil {
		t.Error("genericPoolNames succeeded with no key to mint the administrator credential")
	}
	if _, err := h.queueSuperUserSource().QueueSuperUsers(ctx); err == nil {
		t.Error("QueueSuperUsers succeeded with no key to mint the administrator credential")
	}
	if calls := p.recorded(); len(calls) != 0 {
		t.Fatalf("the schedd was reached anyway: %+v", calls)
	}
}

// Superuser mode's policy reads the queue superusers as the administrator
// identity.
func TestSuperuserPolicyReadsAsTheScheddAdmin(t *testing.T) {
	p := newAdminPool(t)
	h := p.configReadHandler(t, filepath.Join(p.keyDir, "POOL"))
	logger, err := logging.New(&logging.Config{OutputPath: "stderr"})
	if err != nil {
		t.Fatal(err)
	}
	h.initSuperuserMode(HandlerConfig{SuperuserGroup: "admins"}, logger)
	if h.superuserPolicy == nil {
		t.Fatal("superuser mode did not start")
	}
	if err := h.superuserPolicy.Refresh(htcondor.WithDaemonCredential(context.Background(), "test")); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	calls := p.recorded()
	if len(calls) == 0 {
		t.Fatal("the schedd was not asked")
	}
	for _, c := range calls {
		if c.user != "condor@pool.example" {
			t.Errorf("command %d authenticated as %q, want condor@pool.example", c.cmd, c.user)
		}
	}
}
