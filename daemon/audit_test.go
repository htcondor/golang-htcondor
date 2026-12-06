package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	cedaraudit "github.com/htcondor/cedar/audit"
	"github.com/htcondor/cedar/commands"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
)

// TestServeRecordsAuditJournal: a daemon with a LOG directory keeps a
// journal, Serve records its server's events in it, the result verifies,
// and the daemon ad names the stream.
func TestServeRecordsAuditJournal(t *testing.T) {
	logDir := t.TempDir()
	as := startAuthzServer(t, map[string]string{
		"LOG":                  logDir,
		"ALLOW_READ":           "*",
		"ALLOW_DAEMON":         "nobody@nowhere",
		"AUDIT_COMMAND_LEVELS": "READ",
	}, nil)
	j := as.d.Audit()
	if j == nil {
		t.Fatal("daemon with LOG set has no audit journal")
	}
	alice := as.as("alice@pool")
	if !as.run(alice, authzReadCmd) {
		t.Fatal("READ command did not run")
	}
	if as.run(alice, authzDaemonCmd) {
		t.Fatal("DAEMON command ran")
	}
	as.expectRecord("PERMISSION DENIED", map[string]string{"command_id": "81102"})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := j.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(logDir, "TestdAuditLog")
	r, err := audit.NewReader(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	type seen struct {
		typ string
		cmd int64
	}
	var got []seen
	for {
		l, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		typ, _ := l.Ad.EvaluateAttrString("Type")
		cmd, _ := l.Ad.EvaluateAttrInt("Command")
		got = append(got, seen{typ, cmd})
		if bytes.Contains(l.Raw, []byte("<127.0.0.1:1>#")) {
			t.Errorf("a session id reached the journal: %s", l.Raw)
		}
	}
	for _, want := range []seen{{"authz.allowed", authzReadCmd}, {"authz.denied", authzDaemonCmd}} {
		if !slices.Contains(got, want) {
			t.Errorf("journal %v lacks %v", got, want)
		}
	}
	if rep := audit.Verify(path); !rep.OK() {
		t.Errorf("journal does not verify: %v", rep.Breaks)
	}

	ad := classad.New()
	as.d.PublishAd(ad)
	if id, _ := ad.EvaluateAttrString("AuditStreamId"); id == "" || id != j.Stats().StreamID {
		t.Errorf("AuditStreamId %q, want %q", id, j.Stats().StreamID)
	}
	if head, ok := ad.EvaluateAttrInt("AuditSeqHead"); !ok || head <= 0 {
		t.Errorf("AuditSeqHead %d, %t", head, ok)
	}
}

// TestNoLogNoJournal: a daemon with no LOG directory runs without a journal.
func TestNoLogNoJournal(t *testing.T) {
	as := startAuthzServer(t, map[string]string{"ALLOW_READ": "*"}, nil)
	if as.d.Audit() != nil {
		t.Error("journal opened with no LOG directory")
	}
	if perms := as.srv.CommandPerms(commands.AUDIT_READ); len(perms) != 0 {
		t.Errorf("AUDIT_READ registered at %v without a journal", perms)
	}
	if !as.run(as.as("alice@pool"), authzReadCmd) {
		t.Error("command did not run without a journal")
	}
}

// TestEmptyAuditLogDisables: an empty <SUBSYS>_AUDIT_LOG turns the journal
// off even with a LOG directory.
func TestEmptyAuditLogDisables(t *testing.T) {
	logDir := t.TempDir()
	as := startAuthzServer(t, map[string]string{"LOG": logDir, "TESTD_AUDIT_LOG": "", "ALLOW_READ": "*"}, nil)
	if as.d.Audit() != nil {
		t.Error("journal opened with TESTD_AUDIT_LOG empty")
	}
	if _, err := os.Stat(filepath.Join(logDir, "TestdAuditLog")); err == nil {
		t.Error("journal file created with TESTD_AUDIT_LOG empty")
	}
}

// TestServeKeepsExistingHook: a hook the server already had still receives
// every event once Serve installs its own.
func TestServeKeepsExistingHook(t *testing.T) {
	a, err := NewAuthz(config.NewEmpty(), AuthzOptions{Subsys: "TESTD"})
	if err != nil {
		t.Fatal(err)
	}
	var got []cedaraudit.Type
	srv := cedarserver.New(nil)
	srv.Audit = func(_ context.Context, e cedaraudit.Event) { got = append(got, e.Type) }
	_ = a.Serve(srv, slog.New(slog.DiscardHandler))
	srv.Audit(context.Background(), cedaraudit.Event{Type: cedaraudit.AuthzAllowed})
	srv.Audit(context.Background(), cedaraudit.Event{Type: cedaraudit.AuthzDenied, Reason: cedaraudit.ReasonCommandNotFound})
	if !slices.Equal(got, []cedaraudit.Type{cedaraudit.AuthzAllowed, cedaraudit.AuthzDenied}) {
		t.Errorf("existing hook saw %v", got)
	}
}

// TestSessionKey: the key is made once, 0600, and read back after.
func TestSessionKey(t *testing.T) {
	path := sessionKeyPath(filepath.Join(t.TempDir(), "TestdAuditLog"))
	k1, err := loadSessionKey(path)
	if err != nil || len(k1) != sessionKeySize {
		t.Fatalf("first load: %d bytes, %v", len(k1), err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file %v, %v; want mode 0600", fi, err)
	}
	k2, err := loadSessionKey(path)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Errorf("second load differs: %v", err)
	}
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSessionKey(path); err == nil {
		t.Error("a key of the wrong size was accepted")
	}
}
