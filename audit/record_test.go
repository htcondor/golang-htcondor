package audit

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/cedar/commands"
)

// A cedar event becomes one line that parses back to the same fields, and
// the session id appears nowhere in the file.
func TestEventRoundTrip(t *testing.T) {
	const sessionID = "host.example.org:1234:1800000000:42"
	opts := testOptions(t)
	j := mustOpen(t, opts)

	cmd, ok := commands.GetCommandCode("QUERY_STARTD_ADS")
	if !ok {
		t.Fatal("no QUERY_STARTD_ADS")
	}
	when := time.Unix(1_800_000_100, 123)
	expires := time.Unix(1_800_086_400, 0)
	j.Record(context.Background(), cedaraudit.Event{
		Time:            when,
		Type:            cedaraudit.AuthzDenied,
		Outcome:         cedaraudit.Denied,
		Reason:          cedaraudit.ReasonLevelNotGranted,
		Direction:       cedaraudit.Inbound,
		Err:             errors.New("not authorized: \"bob\"\nsecond line"),
		Peer:            "192.0.2.7:40000",
		Stage:           cedaraudit.StageAuthenticate,
		SessionID:       sessionID,
		SessionPeer:     "192.0.2.7:39999",
		Command:         cmd,
		Levels:          []string{"READ", "WRITE"},
		Limits:          []string{"READ"},
		AuthMethod:      "IDTOKENS",
		CryptoMethod:    "AES",
		Authenticated:   true,
		AuthenticatedAs: "bob@pool",
		User:            "bob@example.org",
		Credential: &cedaraudit.Credential{
			Issuer:  "https://issuer.example.org",
			Subject: "bob",
			KeyID:   "POOL",
			ID:      "jti-1",
			Scopes:  []string{"condor:/READ", "condor:/WRITE"},
			Expires: expires,
		},
		Expires: expires,
		Lease:   90 * time.Second,
	})
	mustClose(t, j)

	raw := readFile(t, opts.Path)
	if bytes.Contains(raw, []byte(sessionID)) {
		t.Fatalf("session id written to the journal:\n%s", raw)
	}
	lines := readLines(t, opts.Path, 0)
	denied := ofType(lines, string(cedaraudit.AuthzDenied))
	if len(denied) != 1 {
		t.Fatalf("got %d authz.denied records, want 1", len(denied))
	}
	ad := denied[0]
	var line []byte
	for _, l := range lines {
		if l.Ad == ad {
			line = l.Raw
		}
	}
	if bytes.Count(line, []byte{'\n'}) != 1 || line[0] != '[' || line[len(line)-2] != ']' {
		t.Fatalf("record is not one bracketed line: %q", line)
	}

	wantStrings := map[string]string{
		AttrType:            "authz.denied",
		AttrOutcome:         "denied",
		AttrReason:          "level_not_granted",
		AttrDirection:       "inbound",
		AttrError:           "not authorized: \"bob\"\nsecond line",
		AttrPeer:            "192.0.2.7:40000",
		AttrStage:           "authenticate",
		AttrSessionRef:      cedaraudit.SessionRef(opts.SessionKey, sessionID),
		AttrSessionPeer:     "192.0.2.7:39999",
		AttrCommandName:     "QUERY_STARTD_ADS",
		AttrAuthMethod:      "IDTOKENS",
		AttrCryptoMethod:    "AES",
		AttrAuthenticatedAs: "bob@pool",
		AttrUser:            "bob@example.org",
		AttrHost:            "host.example.org",
		AttrSubsys:          "TEST",
	}
	for name, want := range wantStrings {
		if got := adString(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	wantInts := map[string]int64{
		AttrTime:    when.UnixNano(),
		AttrCommand: int64(cmd),
		AttrExpires: expires.Unix(),
		AttrLease:   90,
	}
	for name, want := range wantInts {
		if got, _ := adInt(ad, name); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if b, ok := ad.EvaluateAttrBool(AttrAuthenticated); !ok || !b {
		t.Errorf("Authenticated = %v, %v", b, ok)
	}
	for _, absent := range []string{AttrEncrypted, AttrValidCommands, AttrDaemonName, AttrActor} {
		if _, ok := ad.Lookup(absent); ok {
			t.Errorf("%s written for a zero value", absent)
		}
	}
	if levels, _ := classad.GetAs[[]string](ad, AttrLevels); len(levels) != 2 || levels[1] != "WRITE" {
		t.Errorf("Levels = %v", levels)
	}
	cred, ok := classad.GetAs[*classad.ClassAd](ad, AttrCredential)
	if !ok {
		t.Fatal("no Credential ad")
	}
	if got := adString(cred, CredJti); got != "jti-1" {
		t.Errorf("Credential.Jti = %q", got)
	}
	if got := adString(cred, CredKeyID); got != "POOL" {
		t.Errorf("Credential.KeyId = %q", got)
	}
	if scopes, _ := classad.GetAs[[]string](cred, CredScopes); len(scopes) != 2 {
		t.Errorf("Credential.Scopes = %v", scopes)
	}
	if _, ok := cred.Lookup(CredCertSubject); ok {
		t.Error("empty CertSubject written")
	}
}

func TestEventAdOmitsZero(t *testing.T) {
	ad := EventAd(cedaraudit.Event{Type: cedaraudit.SessionEnded}, []byte("k"))
	if got := ad.GetAttributes(); len(got) != 1 {
		t.Errorf("attributes of a bare event = %v, want only Type", got)
	}
}

func TestAppEvent(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	e := NewAppEvent("superuser.action", "admin@example.org")
	e.OnBehalfOf = "alice@example.org"
	e.Target = "alice@example.org"
	e.Subject = "123.0"
	e.Outcome = "success"
	e.Details = map[string]any{"Action": "hold", "Count": 3}
	j.RecordApp(context.Background(), e)
	mustClose(t, j)

	apps := ofType(readLines(t, opts.Path, 0), "app.superuser.action")
	if len(apps) != 1 {
		t.Fatalf("got %d app records", len(apps))
	}
	ad := apps[0]
	for name, want := range map[string]string{
		AttrActor: "admin@example.org", AttrOnBehalfOf: "alice@example.org",
		AttrTarget: "alice@example.org", AttrSubject: "123.0",
	} {
		if got := adString(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	d, ok := classad.GetAs[*classad.ClassAd](ad, AttrDetails)
	if !ok {
		t.Fatal("no Details")
	}
	if n, _ := adInt(d, "Count"); n != 3 || adString(d, "Action") != "hold" {
		t.Errorf("Details = %s", d)
	}
}

func TestPriorityOf(t *testing.T) {
	for typ, want := range map[string]Priority{
		"authz.allowed":       PriorityLow,
		"session.summary":     PriorityLow,
		"authz.denied":        PriorityHigh,
		"session.created":     PriorityHigh,
		"handshake.failed":    PriorityHigh,
		"app.superuser":       PriorityHigh,
		"audit.dropped":       PriorityReserved,
		"audit.rotated":       PriorityReserved,
		"audit.discontinuity": PriorityReserved,
	} {
		if got := PriorityOf(typ); got != want {
			t.Errorf("PriorityOf(%q) = %v, want %v", typ, got, want)
		}
	}
}

// authz.allowed is recorded only at the configured levels.
func TestCommandLevelFilter(t *testing.T) {
	opts := testOptions(t)
	j := mustOpen(t, opts)
	ctx := context.Background()
	read := lowEvent(1)
	read.Levels = []string{"READ"}
	j.Record(ctx, read)
	j.Record(ctx, lowEvent(2)) // WRITE
	admin := lowEvent(3)
	admin.Levels = []string{"READ", "ADMINISTRATOR"}
	j.Record(ctx, admin)
	flush(t, j)
	if n := j.Stats().Unrecorded["READ"]; n != 1 {
		t.Errorf("Unrecorded[READ] = %d, want 1", n)
	}
	mustClose(t, j)
	got := peers(ofType(readLines(t, opts.Path, 0), "authz.allowed"))
	if len(got) != 2 || got[0] != "10.0.1.2:9618" || got[1] != "10.0.1.3:9618" {
		t.Errorf("recorded authz.allowed from %v", got)
	}
}
