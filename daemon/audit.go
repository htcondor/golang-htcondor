package daemon

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// cacheJournal is the journal the global session cache reports to. The cache
// is one per process; with several daemons in it (as in tests), the last one
// opened has it, and closing another leaves it alone.
var (
	cacheJournalMu sync.Mutex
	cacheJournal   *audit.Journal
)

// sessionKeySize is the length of the key that keys the journal's session
// references.
const sessionKeySize = 32

// openAudit opens the daemon's audit journal as cfg configures it (see
// audit.OptionsFromConfig) and reports the global session cache's imports
// and ends to it. A daemon whose journal cannot be opened runs without one,
// and says so in its log.
func (d *Daemon) openAudit(cfg *config.Config) {
	opts, err := audit.OptionsFromConfig(cfg, d.subsys)
	if err != nil {
		d.log.Warn(logging.DestinationSecurity, "audit journal disabled", "reason", err.Error())
		return
	}
	if opts.Path == "" {
		d.log.Info(logging.DestinationSecurity, "audit journal disabled by configuration")
		return
	}
	key, err := loadSessionKey(sessionKeyPath(opts.Path))
	if err != nil {
		d.log.Warn(logging.DestinationSecurity,
			"audit journal session key unusable; session references will not join across restarts",
			"error", err.Error())
	}
	opts.SessionKey = key
	opts.Host = configGet(cfg, "FULL_HOSTNAME")
	opts.DaemonName = d.adName(cfg)
	opts.Logger = d.log.Slog(logging.DestinationSecurity)

	j, err := audit.Open(opts)
	if err != nil {
		d.log.Error(logging.DestinationSecurity, "opening audit journal failed; running without one",
			"path", opts.Path, "error", err.Error())
		return
	}
	d.audit = j
	cacheJournalMu.Lock()
	cacheJournal = j
	security.GetSessionCache().SetAudit(j.Record)
	cacheJournalMu.Unlock()
	d.log.Info(logging.DestinationSecurity, "audit journal open", "path", opts.Path)
}

// Audit returns the daemon's audit journal, or nil when it has none. A nil
// journal records nothing, so callers need not check.
func (d *Daemon) Audit() *audit.Journal { return d.audit }

// closeAudit stops reporting to the journal and closes it.
func (d *Daemon) closeAudit() {
	if d.audit == nil {
		return
	}
	cacheJournalMu.Lock()
	if cacheJournal == d.audit {
		security.GetSessionCache().SetAudit(nil)
		cacheJournal = nil
	}
	cacheJournalMu.Unlock()
	if err := d.audit.Close(); err != nil {
		d.log.Error(logging.DestinationSecurity, "closing audit journal", "error", err.Error())
	}
}

// publishAudit adds the journal's stream to the daemon ad, so a consumer can
// find it and see how far it has been written.
func (d *Daemon) publishAudit(ad *classad.ClassAd) {
	if d.audit == nil {
		return
	}
	st := d.audit.Stats()
	if st.StreamID == "" {
		return
	}
	ad.InsertAttrString("AuditStreamId", st.StreamID)
	ad.InsertAttr("AuditSeqHead", st.Seq)
	ad.InsertAttr("AuditSeqOldest", st.OldestSeq)
}

// sessionKeyPath is where the key for the journal at path is kept: beside
// it, under a name the journal's rotation never matches.
func sessionKeyPath(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".sessionkey")
}

// loadSessionKey reads the key at path, creating it if it does not exist.
// It returns nil and an error when the key cannot be read or made; the
// journal then uses a key of its own for this run.
func loadSessionKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path) //nolint:gosec // G304: path is derived from the daemon's audit log setting
	if err == nil {
		if len(key) != sessionKeySize {
			return nil, fmt.Errorf("%s holds %d bytes, want %d", path, len(key), sessionKeySize)
		}
		return key, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key = make([]byte, sessionKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: as above
	if errors.Is(err, fs.ErrExist) {
		// Another process made it first; use that one.
		return loadSessionKey(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return key, f.Close()
}
