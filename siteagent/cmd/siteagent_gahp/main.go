// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Command siteagent_gahp is the GAHP that runs HTCondor's
// `grid_resource = batch site` jobs on clusters served by site agents,
// through the HTCondor API server. It speaks the blahp's protocol on
// stdin and stdout:
//
//	# condor_config
//	SITE_GAHP         = /usr/libexec/condor/siteagent_gahp
//	SITE_GAHP_SERVERS = https://ap.example.edu
//
//	# submit file
//	universe            = grid
//	grid_resource       = batch site
//	+remote_SiteServer  = "https://ap.example.edu"
//	+remote_SiteCluster = "anvil"
//
// SITE_GAHP_SERVERS lists the API servers a job may name in SiteServer;
// a job that names none goes to the first.
//
// Each setting is read, in order of precedence, from a command-line
// flag, an environment variable of the same name, or the HTCondor
// configuration.
//
// The gridmanager runs one per user per schedd, and stops with it: a
// GAHP that exits takes the gridmanager down, so a setting that is
// wrong fails each submit (the job is held with the reason) rather
// than the process.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bbockelm/golang-gahp/blah"
	"github.com/bbockelm/golang-gahp/ratelimit"
	"github.com/bbockelm/golang-gahp/server"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

// settings resolves a knob from flags, the environment, then HTCondor
// configuration.
type settings struct {
	flags  map[string]*string
	condor *config.Config
}

func (s *settings) get(name string) string {
	if p, ok := s.flags[name]; ok && *p != "" {
		return *p
	}
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	if s.condor != nil {
		if v, ok := s.condor.Get(name); ok {
			return v
		}
	}
	return ""
}

func (s *settings) boolean(name string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(s.get(name))) {
	case "true", "yes", "1", "on", "t", "y":
		return true
	case "false", "no", "0", "off", "f", "n":
		return false
	}
	return def
}

func (s *settings) integer(name string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s.get(name))); err == nil {
		return n
	}
	return def
}

func (s *settings) seconds(name string, def time.Duration) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(s.get(name))); err == nil {
		return time.Duration(n) * time.Second
	}
	return def
}

// knobs are the settings, each also a flag named for it without the
// prefix (SITE_GAHP_STATE_DIR is -state-dir).
var knobs = []struct{ name, help string }{
	{"SITE_GAHP_SERVERS", "the HTCondor API servers a job may name, separated by commas or spaces, the first the default; e.g. https://ap.example.edu"},
	{"SITE_GAHP_STATE_DIR", "job records and the input digest cache (default ~/.siteagent_gahp)"},
	{"SITE_GAHP_LOG", "log file (default: stderr, which the gridmanager copies into its log)"},
	{"SITE_GAHP_LOG_LEVEL", "debug, info, warn or error (default warn on stderr, info to a file)"},
	{"SITE_GAHP_STATUS_CACHE_TTL", "seconds a job's status is reused before one bulk query refreshes every job's (default 30; negative: query each job)"},
	{"SITE_GAHP_SUBMIT_WAIT", "seconds a submit waits for the agent's verdict (default 60, at most 60)"},
	{"SITE_GAHP_MAX_TRANSFERS", "inputs sent and outputs fetched at once (default 4)"},
	{"SITE_GAHP_MAX_REQUESTS_PER_SECOND", "requests per second to the servers, together (default 10; 0: unlimited)"},
	{"SITE_GAHP_MAX_REQUESTS_IN_FLIGHT", "concurrent requests to the servers, together (default 32; 0: unlimited)"},
	{"SITE_GAHP_TOKEN_LIFETIME", "seconds the IDTOKEN fetched from the schedd lasts (default 3600)"},
	{"SITE_GAHP_TOKEN_AUTHZ", "authorization levels the IDTOKEN is limited to, e.g. READ,WRITE (default: none, as condor_token_fetch)"},
	{"SITE_GAHP_USE_CREDD", "read the token from the job owner's credd entry instead of fetching one from the schedd"},
	{"SITE_GAHP_CREDD_SERVICE", "credd service name of that token (default " + gahp.DefaultCreddService + ")"},
	{"SITE_GAHP_CREDD_HANDLE", "credd handle of that token (default none)"},
	{"SITE_GAHP_TOKEN_FILE", "read the token from this file instead"},
	{"SITE_GAHP_CA_FILE", "PEM certificates to trust for the servers, besides the system's"},
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil && !errors.Is(err, server.ErrQuit) && !errors.Is(err, io.EOF) {
		fmt.Fprintln(os.Stderr, "siteagent_gahp:", err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	s := &settings{flags: map[string]*string{}}
	fs := flag.NewFlagSet("siteagent_gahp", flag.ContinueOnError)
	for _, k := range knobs {
		name := strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(k.name, "SITE_GAHP_"), "_", "-"))
		s.flags[k.name] = fs.String(name, "", k.help+" ("+k.name+")")
	}
	noCondor := fs.Bool("no-condor-config", false, "do not read the HTCondor configuration")
	showVersion := fs.Bool("version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		_, err := fmt.Fprintln(out, "siteagent_gahp", version)
		return err
	}
	// The gridmanager passes the words after the batch type; "site"
	// has none, and any there are ignored.
	if !*noCondor {
		if cfg, err := config.NewWithOptions(config.ConfigOptions{Subsystem: "SITE_GAHP"}); err == nil {
			s.condor = cfg
		} else {
			// A GAHP must start even without condor_config.
			fmt.Fprintln(os.Stderr, "siteagent_gahp: reading HTCondor configuration:", err)
		}
	}
	log, closeLog := newLogger(s)
	defer closeLog()

	bcfg := gahp.Config{
		StateDir:     stateDir(s),
		Logger:       log,
		SubmitWait:   min(s.seconds("SITE_GAHP_SUBMIT_WAIT", gahp.DefaultSubmitWait), siteagent.MaxWaitSeconds*time.Second),
		MaxTransfers: s.integer("SITE_GAHP_MAX_TRANSFERS", gahp.DefaultMaxTransfers),
		FileMode:     0o666 &^ currentUmask(),
	}
	servers, err := newClients(s, log)
	if err != nil {
		// Not fatal: every submit fails with it, and the job is held
		// saying what to fix.
		log.Error("not set up", "err", err)
		bcfg.Unavailable = err
	}
	bcfg.Servers = servers
	if s.condor != nil {
		bcfg.Usage = &gahp.ScheddUsage{Config: s.condor}
	}
	be, err := gahp.New(bcfg)
	if err != nil {
		// The state directory is unusable: run without one, failing
		// every submit with the reason.
		log.Error("starting", "err", err)
		dir, derr := os.MkdirTemp("", "siteagent_gahp")
		if derr != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		bcfg.StateDir, bcfg.Unavailable = dir, fmt.Errorf("the state directory: %w", err)
		if be, err = gahp.New(bcfg); err != nil {
			return err
		}
	}
	defer be.Close()

	if s.condor != nil {
		for _, w := range blah.IdentityWarnings(s.condor.Get) {
			log.Warn(w)
		}
	}
	srv := blah.NewServer(be, blah.Options{Logger: log,
		StatusCacheTTL: s.seconds("SITE_GAHP_STATUS_CACHE_TTL", blah.DefaultStatusCacheTTL)})
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	log.Info("siteagent_gahp starting", "version", version, "servers", s.get("SITE_GAHP_SERVERS"), "pid", os.Getpid())
	err = srv.Serve(ctx, in, out)
	log.Info("siteagent_gahp exiting", "reason", err)
	return err
}

// serverURLs reads SITE_GAHP_SERVERS, normalized.
func serverURLs(s *settings) ([]string, error) {
	raw := strings.TrimSpace(s.get("SITE_GAHP_SERVERS"))
	if raw == "" {
		if strings.TrimSpace(s.get("SITE_GAHP_SERVER_URL")) != "" {
			return nil, errors.New("SITE_GAHP_SERVER_URL is replaced by SITE_GAHP_SERVERS, the list of API servers jobs may name; " +
				"the HTCondor administrator sets SITE_GAHP_SERVERS instead")
		}
		return nil, errors.New("SITE_GAHP_SERVERS is not set; the HTCondor administrator sets it to the API servers' URLs")
	}
	urls, err := gahp.ParseServers(raw)
	if err != nil {
		return nil, fmt.Errorf("SITE_GAHP_SERVERS: %w", err)
	}
	return urls, nil
}

// newClients builds a client for each server, all with the configured
// credential and one rate limit.
func newClients(s *settings, log *slog.Logger) ([]*siteagent.UserClient, error) {
	urls, err := serverURLs(s)
	if err != nil {
		return nil, err
	}
	for _, u := range urls {
		if strings.HasPrefix(u, "http://") && !isLoopback(hostOnly(u)) {
			log.Warn("a server in SITE_GAHP_SERVERS is not https: the credential goes to it unencrypted", "url", u)
		}
	}
	tokens, err := tokenSource(s, log)
	if err != nil {
		return nil, err
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	if ca := s.get("SITE_GAHP_CA_FILE"); ca != "" {
		pem, err := os.ReadFile(expandHome(ca)) //nolint:gosec // the administrator's setting
		if err != nil {
			return nil, fmt.Errorf("SITE_GAHP_CA_FILE: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("SITE_GAHP_CA_FILE %s holds no PEM certificates", ca)
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	limited := ratelimit.NewTransport(base, ratelimit.Options{
		RequestsPerSecond: float64(s.integer("SITE_GAHP_MAX_REQUESTS_PER_SECOND", 10)),
		MaxInFlight:       s.integer("SITE_GAHP_MAX_REQUESTS_IN_FLIGHT", 32),
		Logger:            log,
	})
	hc := gahp.NewHTTPClient(limited, tokens)
	clients := make([]*siteagent.UserClient, len(urls))
	for i, u := range urls {
		clients[i] = siteagent.NewUserClient(u, hc, nil)
		clients[i].UserAgent = "siteagent_gahp/" + version
	}
	return clients, nil
}

// hostOnly is a normalized URL's host, without its port.
func hostOnly(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Hostname()
}

// tokenSource is the configured credential: a file, the credd, or (by
// default) an IDTOKEN from the local schedd.
func tokenSource(s *settings, log *slog.Logger) (gahp.TokenSource, error) {
	file := s.get("SITE_GAHP_TOKEN_FILE")
	useCredd := s.boolean("SITE_GAHP_USE_CREDD", false)
	switch {
	case file != "" && useCredd:
		return nil, errors.New("set SITE_GAHP_TOKEN_FILE or SITE_GAHP_USE_CREDD, not both")
	case file != "":
		log.Info("using the token in " + file)
		return &gahp.FileTokens{Path: expandHome(file)}, nil
	case s.condor == nil:
		return nil, errors.New("the GAHP needs the HTCondor configuration to fetch a token from the schedd (or set SITE_GAHP_TOKEN_FILE)")
	case useCredd:
		return &gahp.CreddTokens{Config: s.condor, Service: s.get("SITE_GAHP_CREDD_SERVICE"), Handle: s.get("SITE_GAHP_CREDD_HANDLE")}, nil
	}
	req := htcondor.SessionTokenRequest{Lifetime: s.seconds("SITE_GAHP_TOKEN_LIFETIME", time.Hour)}
	for _, a := range strings.FieldsFunc(s.get("SITE_GAHP_TOKEN_AUTHZ"), func(r rune) bool { return r == ',' || r == ' ' }) {
		req.Authorizations = append(req.Authorizations, strings.ToUpper(a))
	}
	return &gahp.ScheddTokens{Config: s.condor, Request: req}, nil
}

func isLoopback(host string) bool {
	return host == "localhost" || strings.HasPrefix(host, "127.") || host == "::1"
}

func stateDir(s *settings) string {
	if d := s.get("SITE_GAHP_STATE_DIR"); d != "" {
		return expandHome(d)
	}
	return filepath.Join(homeDir(), ".siteagent_gahp")
}

// currentUmask reads the process umask. Umask can only be read by
// setting it, so this runs once, before any other goroutine makes
// files.
func currentUmask() os.FileMode {
	old := syscall.Umask(0o022)
	syscall.Umask(old)
	return os.FileMode(old) //nolint:gosec // a umask fits
}

// homeDir is the job owner's home directory; the gridmanager may start
// the GAHP without HOME.
func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	if u, err := user.Current(); err == nil {
		return u.HomeDir
	}
	return os.TempDir()
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		return filepath.Join(homeDir(), p[1:])
	}
	return p
}

func newLogger(s *settings) (*slog.Logger, func()) {
	var level slog.Level
	explicit := true
	switch strings.ToLower(strings.TrimSpace(s.get("SITE_GAHP_LOG_LEVEL"))) {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		explicit = false
		level = slog.LevelInfo
	}
	var w io.Writer = os.Stderr
	closer := func() {}
	if p := s.get("SITE_GAHP_LOG"); p != "" {
		f, err := os.OpenFile(expandHome(p), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // the administrator's setting
		if err == nil {
			w = f
			closer = func() { _ = f.Close() }
		} else {
			fmt.Fprintf(os.Stderr, "siteagent_gahp: SITE_GAHP_LOG: %v; logging to stderr\n", err)
			if !explicit {
				level = slog.LevelWarn
			}
		}
	} else if !explicit {
		// The gridmanager copies every stderr line into its log; keep
		// that to warnings unless asked.
		level = slog.LevelWarn
	}
	// Libraries (the CEDAR stack) log through the default logger.
	slog.SetDefault(slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: max(level, slog.LevelWarn)})))
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})), closer
}
