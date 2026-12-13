package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// placeAuditJournal is auditJournalBesideDB, saying in the log what it did.
func placeAuditJournal(cfg *config.Config, subsys, dbPath string, logger *logging.Logger) {
	p, err := auditJournalBesideDB(cfg, subsys, dbPath)
	switch {
	case err != nil:
		logger.Error(logging.DestinationSecurity, "the LOG directory does not exist and the audit journal cannot be placed beside the database",
			"error", err.Error(), "setting", audit.LogParam(subsys))
	case p != "":
		logger.Warn(logging.DestinationSecurity, "the LOG directory does not exist; the audit journal is beside the database",
			"path", p, "setting", audit.LogParam(subsys))
	}
}

// auditJournalBesideDB points subsys's audit journal at an audit directory
// beside the application database, when the configuration names no journal
// file and the LOG directory the default would use does not exist.
//
// The journal does not create its directory. With no condor user and no
// config file -- the release container image -- LOG is $(LOCAL_DIR)/log
// under the /usr that fixConfigDefaults supplies, which does not exist, so
// the default journal can never open. The database has to be on writable
// storage that survives a restart for the server to run at all, which makes
// the directory beside it a usable home for the journal.
//
// <SUBSYS>_AUDIT_LOG set, even to nothing (the journal off), or a LOG
// directory that exists, leaves the configuration alone. It returns the path
// it chose, or "" when it changed nothing.
func auditJournalBesideDB(cfg *config.Config, subsys, dbPath string) (string, error) {
	param := audit.LogParam(subsys)
	if _, ok := cfg.Get(param); ok {
		return "", nil
	}
	if dir, ok := cfg.Get("LOG"); ok && strings.TrimSpace(dir) != "" {
		if _, err := os.Stat(strings.TrimSpace(dir)); !errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
	}
	if !filepath.IsAbs(dbPath) {
		return "", nil
	}
	dir := filepath.Join(filepath.Dir(dbPath), "audit")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("creating %s for the audit journal: %w", dir, err)
	}
	path := filepath.Join(dir, audit.FileName(subsys))
	cfg.Set(param, path)
	return path, nil
}
