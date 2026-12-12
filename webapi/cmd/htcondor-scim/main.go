// Command htcondor-scim serves SCIM 2.0 over an access point's user and
// project records, for an access point without htcondor-api. It runs under
// condor_master with a credential the schedd accepts at ADMINISTRATOR, and
// authenticates its clients with bearer secrets from
// HTCONDOR_SCIM_CLIENTS_FILE.
//
// Configuration (HTCondor config):
//
//	HTCONDOR_SCIM_CLIENTS_FILE          required: <name> <sha256> <read|write> [constraint] per line
//	HTCONDOR_SCIM_LISTEN                address to listen on; default 127.0.0.1:8443
//	HTCONDOR_SCIM_TLS_CERTIFICATE/_KEY  serve HTTPS; required unless listening on loopback
//	HTCONDOR_SCIM_UID_DOMAIN            default UID_DOMAIN
//	HTCONDOR_SCIM_MAX_RESULTS           default 200
//	HTCONDOR_SCIM_MIRROR                auto (the htcondordb mirror the collector advertises) or false
//	HTCONDOR_SCIM_MIRROR_MAX_STALENESS  seconds; default 30
//	HTCONDOR_SCIM_PLACEMENTD_ADDRESS    a placementd at API version 2 serves Groups
//	HTCONDOR_SCIM_AUDIT_LOG             the audit journal; default $(LOG)/HTCondorScimAuditLog
//	HTCONDOR_SCIM_USER                  the account to run as when started as root (required then)
//	HTCONDOR_SCIM_PROTECTED_USERS       accounts SCIM must not change, as shell patterns,
//	                                    beyond root, condor, QUEUE_SUPER_USERS and the daemon's own
//
// The schedd is the local one, found through its address file.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"strconv"
	"strings"
	"syscall"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/dbmirror"
	"github.com/htcondor/golang-htcondor/webapi/scim"
)

const subsys = "HTCONDOR_SCIM"

func main() {
	flag.Parse()
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "htcondor-scim:", err)
		os.Exit(1)
	}
}

func get(cfg *config.Config, name, def string) string {
	if v, ok := cfg.Get(subsys + "_" + name); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func run() error {
	cfg, err := config.New()
	if err != nil {
		return fmt.Errorf("reading the HTCondor configuration: %w", err)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := dropRoot(cfg, logger); err != nil {
		return err
	}

	clientsPath := get(cfg, "CLIENTS_FILE", "")
	if clientsPath == "" {
		return fmt.Errorf("%s_CLIENTS_FILE is not set", subsys)
	}
	clients := &scim.ClientsFile{Path: clientsPath}
	if err := clients.LoadError(); err != nil {
		return err
	}

	domain := get(cfg, "UID_DOMAIN", "")
	if domain == "" {
		domain, _ = cfg.Get("UID_DOMAIN")
	}
	if domain == "" {
		return fmt.Errorf("neither %s_UID_DOMAIN nor UID_DOMAIN is set", subsys)
	}
	maxResults, err := strconv.Atoi(get(cfg, "MAX_RESULTS", "200"))
	if err != nil || maxResults <= 0 {
		return fmt.Errorf("%s_MAX_RESULTS must be a positive whole number", subsys)
	}
	staleSecs, err := strconv.Atoi(get(cfg, "MIRROR_MAX_STALENESS", "30"))
	if err != nil || staleSecs <= 0 {
		return fmt.Errorf("%s_MIRROR_MAX_STALENESS must be a positive number of seconds", subsys)
	}

	resolve, source, err := htcondor.LocalDaemonAddress(cfg, "SCHEDD")
	if err != nil {
		return fmt.Errorf("finding the schedd: %w", err)
	}
	logger.Info("schedd address", "source", source)

	var collector *htcondor.Collector
	if host, ok := cfg.Get("COLLECTOR_HOST"); ok && host != "" {
		collector = htcondor.NewCollector(strings.SplitN(host, ",", 2)[0])
	}
	var mirror scim.Mirror
	if !strings.EqualFold(get(cfg, "MIRROR", "auto"), "false") {
		if l := dbmirror.NewLocator(collector, cfg); l.Enabled() {
			mirror = locatorMirror{l: l}
		}
	}

	var placement scim.Placement
	var groupsServed func(context.Context) bool
	if addr := get(cfg, "PLACEMENTD_ADDRESS", ""); addr != "" {
		placement = htcondor.NewPlacementd(addr)
		groupsServed = func(ctx context.Context) bool {
			if collector == nil {
				return false
			}
			v, err := htcondor.QueryPlacementdAPIVersion(ctx, collector, addr)
			return err == nil && v >= htcondor.PlacementdAPIVersionDirectory
		}
	}

	dir := scim.NewAPDirectory(scim.APDirectoryConfig{
		Records:      scheddRecords{resolve: resolve},
		Mirror:       mirror,
		Domain:       domain,
		MaxStaleness: time.Duration(staleSecs) * time.Second,
		Placement:    placement,
		GroupsServed: groupsServed,
	})

	opts, err := audit.OptionsFromConfig(cfg, subsys)
	if err != nil {
		return fmt.Errorf("the audit configuration: %w", err)
	}
	var journal *audit.Journal
	if opts.Path != "" {
		opts.DaemonName = "htcondor-scim"
		if journal, err = audit.Open(opts); err != nil {
			return fmt.Errorf("opening the audit journal: %w", err)
		}
		defer func() { _ = journal.Close() }()
	} else {
		logger.Warn("the audit journal is turned off (" + subsys + "_AUDIT_LOG is empty)")
	}
	var rec audit.AppRecorder
	if journal != nil {
		rec = journal
	}

	handler := scim.NewHandler(scim.Config{
		Directory:  dir,
		Authorizer: clients,
		BasePath:   "/scim/v2",
		MaxResults: maxResults,
		Audit:      rec,
		Protected:  protected(cfg, domain).Check,
		Log: func(r *http.Request, msg string, kv ...any) {
			logger.Info(msg, append(kv, "path", r.URL.Path, "peer", r.RemoteAddr)...)
		},
	})
	mux := http.NewServeMux()
	mux.Handle("/scim/v2/", handler)

	listen := get(cfg, "LISTEN", "127.0.0.1:8443")
	cert, key := get(cfg, "TLS_CERTIFICATE", ""), get(cfg, "TLS_KEY", "")
	if cert == "" && !loopback(listen) {
		return fmt.Errorf("%s_LISTEN=%s is not a loopback address: set %s_TLS_CERTIFICATE and %s_TLS_KEY", subsys, listen, subsys, subsys)
	}
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		logger.Info("serving SCIM", "listen", listen, "tls", cert != "", "domain", domain, "mirror", mirror != nil, "placementd", placement != nil)
		if cert != "" {
			errc <- srv.ListenAndServeTLS(cert, key)
		} else {
			errc <- srv.ListenAndServe()
		}
	}()
	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// scheddRecords is the local schedd, at whatever address its address file
// names now.
type scheddRecords struct{ resolve func() (string, error) }

func (s scheddRecords) schedd() (*htcondor.Schedd, error) {
	addr, err := s.resolve()
	if err != nil {
		return nil, fmt.Errorf("finding the schedd: %w", err)
	}
	return htcondor.NewSchedd("", addr), nil
}

func (s scheddRecords) QueryUserRecords(ctx context.Context, o *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.QueryUserRecords(ctx, o)
}

func (s scheddRecords) QueryProjectRecords(ctx context.Context, o *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.QueryProjectRecords(ctx, o)
}

func (s scheddRecords) CreateUserRecord(ctx context.Context, user string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.CreateUserRecord(ctx, user, enabled, attrs)
}

func (s scheddRecords) CreateProjectRecord(ctx context.Context, name string, enabled bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.CreateProjectRecord(ctx, name, enabled, attrs)
}

func (s scheddRecords) UpdateUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name string, enabled *bool, attrs htcondor.UserRecordAttrs) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.UpdateUserRecord(ctx, kind, name, enabled, attrs)
}

func (s scheddRecords) DisableUserRecord(ctx context.Context, kind htcondor.UserRecordKind, name, reason string) (*htcondor.UserRecordActionResult, error) {
	sc, err := s.schedd()
	if err != nil {
		return nil, err
	}
	return sc.DisableUserRecord(ctx, kind, name, reason)
}

// locatorMirror opens sessions on the mirror the collector advertises.
type locatorMirror struct{ l *dbmirror.Locator }

func (m locatorMirror) Session(ctx context.Context) (scim.MirrorSession, func(error), error) {
	cl, release, _, err := m.l.Client(ctx)
	if err != nil {
		return nil, nil, err
	}
	return cl, func(error) { release() }, nil
}

// protected is the accounts SCIM must not change: root, condor,
// QUEUE_SUPER_USERS, the account this daemon runs as, and
// HTCONDOR_SCIM_PROTECTED_USERS.
func protected(cfg *config.Config, domain string) scim.ProtectedAccounts {
	p := scim.ProtectedAccounts{Domain: domain, Names: []string{"root", "condor"}}
	if v, ok := cfg.Get("QUEUE_SUPER_USERS"); ok {
		p.Names = append(p.Names, strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })...)
	}
	if u, err := user.Current(); err == nil {
		p.Names = append(p.Names, u.Username)
	}
	if v := get(cfg, "PROTECTED_USERS", ""); v != "" {
		p.Globs = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	}
	return p
}

// dropRoot switches to HTCONDOR_SCIM_USER when started as root, and refuses
// to run as root without one.
func dropRoot(cfg *config.Config, logger *slog.Logger) error {
	if os.Geteuid() != 0 {
		return nil
	}
	name := get(cfg, "USER", "")
	if name == "" {
		return fmt.Errorf("started as root: set %s_USER to the account to run as", subsys)
	}
	u, err := user.Lookup(name)
	if err != nil {
		return fmt.Errorf("%s_USER=%s: %w", subsys, name, err)
	}
	uid, err1 := strconv.Atoi(u.Uid)
	gid, err2 := strconv.Atoi(u.Gid)
	if err1 != nil || err2 != nil || uid == 0 {
		return fmt.Errorf("%s_USER=%s is not an unprivileged account", subsys, name)
	}
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return fmt.Errorf("dropping groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("switching to gid %d: %w", gid, err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("switching to uid %d: %w", uid, err)
	}
	if os.Geteuid() == 0 {
		return fmt.Errorf("still root after switching to %s", name)
	}
	logger.Info("running as", "user", name, "uid", uid, "gid", gid)
	return nil
}
