package htcondor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func TestConfigValRejectsBadNames(t *testing.T) {
	s := NewSchedd("test", testnet.HangUpAddr(t))
	ctx := context.Background()

	t.Run("empty name", func(t *testing.T) {
		if _, _, err := s.ConfigVal(ctx, "  "); err == nil {
			t.Errorf("expected an error for an empty parameter name")
		}
	})

	t.Run("meta-query is refused", func(t *testing.T) {
		// daemon core answers "?names" with a different reply shape than a
		// parameter lookup. Silently mis-parsing that would surface as a
		// nonsense config value rather than an error, so refuse up front.
		// The check must happen before any connection attempt.
		_, _, err := s.ConfigVal(ctx, "?names")
		if err == nil {
			t.Fatalf("expected an error for a meta-query")
		}
		if !strings.Contains(err.Error(), "meta-quer") {
			t.Errorf("error = %v, want it to name the meta-query problem", err)
		}
	})
}

// TestQueueSuperUserQualification pins the identity forms the schedd actually
// compares against.
//
// QUEUE_SUPER_USERS names OS users ("root, condor") while an authenticated
// identity is "user@domain", and the schedd bridges the two by also treating
// "<name>@$(UID_DOMAIN)" as a superuser. A caller that compared an
// authenticated identity against the raw config string would never match, and
// would silently conclude nobody is a superuser.
func TestQueueSuperUserQualification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		raw       string
		uidDomain string
		want      []string
	}{
		{
			name:      "bare names gain a qualified form",
			raw:       "root, condor",
			uidDomain: "example.org",
			want:      []string{"root", "root@example.org", "condor", "condor@example.org"},
		},
		{
			name:      "already-qualified names are left alone",
			raw:       "condor@other.org",
			uidDomain: "example.org",
			want:      []string{"condor@other.org"},
		},
		{
			name:      "space separated",
			raw:       "root condor",
			uidDomain: "example.org",
			want:      []string{"root", "root@example.org", "condor", "condor@example.org"},
		},
		{
			name:      "no uid domain leaves names bare",
			raw:       "root, condor",
			uidDomain: "",
			want:      []string{"root", "condor"},
		},
		{
			name:      "duplicates collapse",
			raw:       "condor, condor, condor@example.org",
			uidDomain: "example.org",
			want:      []string{"condor", "condor@example.org"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := qualifySuperUsers(tc.raw, tc.uidDomain)
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("qualifySuperUsers(%q, %q) = %v, want %v",
					tc.raw, tc.uidDomain, got, tc.want)
			}
		})
	}
}

// fakeConfigDaemon answers DC_CONFIG_VAL with a scripted reply per
// request: the strings of one message.
func fakeConfigDaemon(t *testing.T, replies map[string][]string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		SessionCache:   security.NewSessionCache(),
	})
	srv.Handle(commands.DC_CONFIG_VAL, func(ctx context.Context, c *cedarserver.Conn) error {
		name, err := message.NewMessageFromStream(c.Stream).GetString(ctx)
		if err != nil {
			return err
		}
		reply, ok := replies[name]
		if !ok {
			return fmt.Errorf("unscripted request %q", name)
		}
		out := message.NewMessageForStream(c.Stream)
		for _, r := range reply {
			if err := out.PutString(ctx, r); err != nil {
				return err
			}
		}
		return out.FinishMessage(ctx)
	}, "READ")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })
	return fmt.Sprintf("<%s>", ln.Addr().String())
}

// The extended DC_CONFIG_VAL reply is read in full: the value, the name
// it was found under with the raw value, where it was set, the default
// and the use count. A lone value is an unknown parameter, or an older
// daemon's reply.
func TestConfigValInfoReadsTheWholeReply(t *testing.T) {
	addr := fakeConfigDaemon(t, map[string][]string{
		"MAX_JOBS_PER_OWNER": {"770", "SCHEDD.MAX_JOBS_PER_OWNER = $(BASE)0", "/etc/condor/config.d/50.conf, line 3", "100000", "2 / 1"},
		"MAX_JOBS_SUBMITTED": {"2147483647", "MAX_JOBS_SUBMITTED = 2147483647", "<Default>", "2147483647", "1"},
		"NO_SUCH_KNOB":       {""},
		"OLD_DAEMON_KNOB":    {"x"},
		"OLD_UNSET":          {"Not defined"},
	})
	s := NewSchedd("fake", addr)
	ctx := placementTestContext(t)

	v, err := s.ConfigValInfo(ctx, "MAX_JOBS_PER_OWNER")
	if err != nil {
		t.Fatal(err)
	}
	want := ConfigValue{Name: "MAX_JOBS_PER_OWNER", Value: "770", Defined: true, NameUsed: "SCHEDD.MAX_JOBS_PER_OWNER",
		Unexpanded: "$(BASE)0", Location: "/etc/condor/config.d/50.conf, line 3", Default: "100000", UseCount: "2 / 1"}
	if v != want || v.FromDefault() {
		t.Errorf("set: %+v", v)
	}
	if v, err := s.ConfigValInfo(ctx, "MAX_JOBS_SUBMITTED"); err != nil || !v.FromDefault() {
		t.Errorf("defaulted: %+v, %v", v, err)
	}
	if v, err := s.ConfigValInfo(ctx, "NO_SUCH_KNOB"); err != nil || v.Defined || v.Location != "" {
		t.Errorf("unknown: %+v, %v", v, err)
	}
	if v, err := s.ConfigValInfo(ctx, "OLD_DAEMON_KNOB"); err != nil || !v.Defined || v.Value != "x" || v.Location != "" {
		t.Errorf("an older daemon's reply: %+v, %v", v, err)
	}
	if v, err := s.ConfigValInfo(ctx, "OLD_UNSET"); err != nil || v.Defined {
		t.Errorf("CONFIG_VAL's unset reply: %+v, %v", v, err)
	}

	// ConfigVal answers as it always has.
	for name, want := range map[string]struct {
		v  string
		ok bool
	}{"MAX_JOBS_PER_OWNER": {"770", true}, "NO_SUCH_KNOB": {"", true}, "OLD_UNSET": {"", false}} {
		if v, ok, err := s.ConfigVal(ctx, name); err != nil || v != want.v || ok != want.ok {
			t.Errorf("ConfigVal(%s) = %q, %v, %v; want %q, %v", name, v, ok, err, want.v, want.ok)
		}
	}
}

// ?names: the matching names, none for a lone empty string, and the
// daemon's refusals as errors.
func TestConfigNames(t *testing.T) {
	addr := fakeConfigDaemon(t, map[string][]string{
		"?names:^A_.*$":   {"A_ONE", "SCHEDD.A_Two"},
		"?names:^NONE$":   {""},
		"?names:^(bad":    {"!error:regex:5: error code 114"},
		"?names:^unsup$":  {"!error:unsup:1: '?names' is not supported"},
		"?names:^empty2$": {},
		// The -summary listing, in its own reply shape, were it sent.
		"?names:.*|.summary": {"#SCHEDD 26.2.0", "#/etc/condor/condor_config", "MAX_JOBS_PER_OWNER"},
	})
	s := NewSchedd("fake", addr)
	ctx := placementTestContext(t)

	if got, err := s.ConfigNames(ctx, "^A_.*$"); err != nil || !slices.Equal(got, []string{"A_ONE", "SCHEDD.A_Two"}) {
		t.Errorf("names: %v, %v", got, err)
	}
	if got, err := s.ConfigNames(ctx, "^NONE$"); err != nil || len(got) != 0 {
		t.Errorf("no match: %v, %v", got, err)
	}
	if got, err := s.ConfigNames(ctx, "^empty2$"); err != nil || len(got) != 0 {
		t.Errorf("an empty message: %v, %v", got, err)
	}
	if _, err := s.ConfigNames(ctx, "^(bad"); err == nil || !strings.Contains(err.Error(), "!error:regex:5") {
		t.Errorf("bad pattern: %v", err)
	}
	if _, err := s.ConfigNames(ctx, "^unsup$"); !errors.Is(err, ErrConfigNamesUnsupported) {
		t.Errorf("unsupported: %v", err)
	}
	for _, p := range []string{"", ".*|.summary"} {
		if _, err := s.ConfigNames(ctx, p); err == nil {
			t.Errorf("pattern %q was sent", p)
		}
	}
}
