package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
)

// The release image has no condor user and no config file, so LOG resolved
// to /usr/log, which does not exist, and every deployment of it ran with no
// audit journal: opening one failed at startup, one ERROR line said so, and
// the server went on without it.
func TestAuditJournalBesideDBWhenLOGIsMissing(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "db", "htcondor-api.db")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.NewEmpty()
	cfg.Set("LOG", filepath.Join(root, "usr", "log"))

	got, err := auditJournalBesideDB(cfg, "HTTP_API", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "db", "audit", "HttpApiAuditLog")
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Dir(want)); err != nil || !info.IsDir() {
		t.Fatalf("audit directory not created: %v", err)
	}

	// The journal reads the path from the configuration, so that is where
	// the change has to land.
	opts, err := audit.OptionsFromConfig(cfg, "HTTP_API")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Path != want {
		t.Errorf("OptionsFromConfig path = %q, want %q", opts.Path, want)
	}
	j, err := audit.Open(opts)
	if err != nil {
		t.Fatalf("journal at the chosen path does not open: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestAuditJournalBesideDBWhenLOGIsUnset(t *testing.T) {
	root := t.TempDir()
	cfg := config.NewEmpty()
	got, err := auditJournalBesideDB(cfg, "HTTP_API", filepath.Join(root, "htcondor-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "audit", "HttpApiAuditLog"); got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
}

// An install with a LOG directory -- every RPM one -- keeps the default.
func TestAuditJournalStaysInExistingLOG(t *testing.T) {
	root := t.TempDir()
	cfg := config.NewEmpty()
	cfg.Set("LOG", root)
	got, err := auditJournalBesideDB(cfg, "HTTP_API", filepath.Join(root, "spool", "htcondor-api.db"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Errorf("changed the journal to %q with LOG present", got)
	}
	if _, ok := cfg.Get("HTTP_API_AUDIT_LOG"); ok {
		t.Error("set HTTP_API_AUDIT_LOG with LOG present")
	}
	if _, err := os.Stat(filepath.Join(root, "spool")); err == nil {
		t.Error("created a directory beside the database with LOG present")
	}
}

// A journal the operator named, or turned off, is theirs.
func TestAuditJournalSettingWins(t *testing.T) {
	for _, v := range []string{"/srv/audit/HttpApiAuditLog", ""} {
		root := t.TempDir()
		cfg := config.NewEmpty()
		cfg.Set("LOG", filepath.Join(root, "missing"))
		cfg.Set("HTTP_API_AUDIT_LOG", v)
		got, err := auditJournalBesideDB(cfg, "HTTP_API", filepath.Join(root, "htcondor-api.db"))
		if err != nil {
			t.Fatal(err)
		}
		if got != "" {
			t.Errorf("HTTP_API_AUDIT_LOG=%q: moved the journal to %q", v, got)
		}
		if p, _ := cfg.Get("HTTP_API_AUDIT_LOG"); p != v {
			t.Errorf("HTTP_API_AUDIT_LOG=%q: now %q", v, p)
		}
	}
}

// A relative database path names no directory worth trusting.
func TestAuditJournalNotBesideRelativeDB(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("LOG", filepath.Join(t.TempDir(), "missing"))
	got, err := auditJournalBesideDB(cfg, "HTTP_API", "htcondor-api.db")
	if err != nil || got != "" {
		t.Errorf("relative database path: got %q, %v; want no change", got, err)
	}
}

func TestAuditJournalBesideUnwritableDB(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	root := t.TempDir()
	ro := filepath.Join(root, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) //nolint:gosec // G302: a directory needs its search bit to be removed
	cfg := config.NewEmpty()
	cfg.Set("LOG", filepath.Join(root, "missing"))
	if _, err := auditJournalBesideDB(cfg, "HTTP_API", filepath.Join(ro, "htcondor-api.db")); err == nil {
		t.Error("no error for a database directory the journal cannot be made in")
	}
	if _, ok := cfg.Get("HTTP_API_AUDIT_LOG"); ok {
		t.Error("set HTTP_API_AUDIT_LOG to a directory that could not be made")
	}
}

// The configuration the release image starts with: no condor user, no config
// file, so fixConfigDefaults puts LOCAL_DIR at /usr and LOG at /usr/log.
func TestAuditJournalInTheContainerConfiguration(t *testing.T) {
	cfg := config.NewEmpty()
	if tilde, ok := cfg.Get("TILDE"); ok && tilde != "" {
		t.Skipf("this host has a condor user (TILDE=%s)", tilde)
	}
	fixConfigDefaults(cfg, false)
	logDir, _ := cfg.Get("LOG")
	if logDir != "/usr/log" {
		t.Fatalf("LOG = %q; the container case this test reproduces has /usr/log", logDir)
	}
	if _, err := os.Stat(logDir); err == nil {
		t.Skipf("%s exists on this host", logDir)
	}
	dbPath := filepath.Join(t.TempDir(), "htcondor-api.db")
	got, err := auditJournalBesideDB(cfg, "HTTP_API", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(filepath.Dir(dbPath), "audit", "HttpApiAuditLog"); got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
}
