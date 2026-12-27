// Package daemon provides the common bootstrap for an HTCondor daemon written
// in Go: configuration + HTCondor-compatible logging, condor_master integration
// (DC_SET_READY readiness and the DC_CHILDALIVE keepalive loop), shared-port
// listener adoption from CONDOR_INHERIT, and a run loop driven by
// SIGTERM/SIGINT (graceful stop), SIGQUIT (fast stop) and SIGHUP (reconfigure).
//
// It is the reusable extraction of the daemon glue first written for
// htcondor-api. Build a Daemon with New, obtain a command-socket listener with
// Listener, then hand it to Serve along with whatever you want to run on it
// (a CEDAR command server, an http.Server, ...). The daemon owns the lifecycle;
// the caller owns the protocol.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/sessioncache"
	"github.com/htcondor/golang-htcondor/version"
)

// Options configures a Daemon.
type Options struct {
	// Subsys is the HTCondor subsystem/daemon name, e.g. "CCB". It selects the
	// per-daemon log knobs (<Subsys>_LOG, MAX_<Subsys>_LOG, <Subsys>_DEBUG) and
	// names the address file (<Subsys>_ADDRESS_FILE).
	Subsys string

	// LocalName is the daemon's HTCondor local-name (-local-name), when running
	// as a named instance of the subsystem. It scopes the default session-
	// database file name (see SessionDBFileName), so several instances sharing
	// a SPOOL keep separate session caches. condor_master passes it to a daemon
	// that is not one of its built-in ones. When the daemon registers its own
	// shared-port endpoint (see Sock), the generated id is named after it.
	LocalName string

	// Sock is the daemon's shared-port id (-sock), which condor_master passes
	// when the daemon's <NAME>_ARGS give one. When the daemon registers its own
	// endpoint with condor_shared_port, because none was inherited, the endpoint
	// is named exactly Sock; when Sock is empty it is named
	// <LocalName, else Subsys, lower-cased>_<pid>_<random 4 hex digits>, as a
	// DaemonCore daemon names it. An endpoint inherited from condor_master keeps
	// the name the master gave it. A Sock the shared_port server could not
	// route to (anything but letters, digits, '.', '-' and '_', or "." or "..")
	// is not registered: Listener logs why and binds the fallback instead. As
	// in DaemonCore, Sock is otherwise unchecked, and unused when shared port is
	// off or the endpoint is inherited.
	Sock string

	// Config is the HTCondor configuration. If nil, it is loaded from
	// CONDOR_CONFIG.
	Config *config.Config

	// Logger is the daemon logger. If nil, it is built from Config via
	// logging.FromConfigWithDaemon(Subsys, Config).
	Logger *logging.Logger

	// ShutdownGrace bounds how long Serve waits for the served handler to stop
	// after a termination signal before returning anyway (default 15s).
	ShutdownGrace time.Duration

	// FastShutdownGrace is the same bound for a fast shutdown: SIGQUIT, which
	// condor_master sends for condor_off -fast, DC_OFF_FAST, or ShutdownFast
	// (default 5s, and never more than ShutdownGrace).
	FastShutdownGrace time.Duration
}

// ErrFastShutdown is the cause of the handler's context, as context.Cause
// reports it, when the daemon stops fast. A handler can check it to skip work
// it would otherwise finish before returning.
var ErrFastShutdown = errors.New("daemon: fast shutdown")

// Daemon is an HTCondor daemon bootstrap. It is safe to construct once and use
// from a single Run/Serve call.
type Daemon struct {
	subsys    string
	localName string
	sock      string // Options.Sock
	// cfg is swapped atomically on SIGHUP reconfigure; readers (Config) load it
	// without locking, so a reconfigure never races a concurrent reader.
	cfg       atomic.Pointer[config.Config]
	log       *logging.Logger
	grace     time.Duration
	fastGrace time.Duration

	master *htcondor.Master // nil when running standalone

	sessionStore    sessioncache.SessionStore // nil unless session persistence enabled
	sessionInterval time.Duration

	audit *audit.Journal // nil when the daemon keeps no audit journal; see openAudit

	shutdownCh   chan struct{} // closed by Shutdown to request a graceful stop
	shutdownOnce sync.Once
	fastCh       chan struct{} // closed by ShutdownFast to request a fast stop
	fastOnce     sync.Once

	mu                   sync.Mutex
	sharedPortName       string       // shared-port "sock" id, set by Listener when adopted or self-registered
	sharedPortAdvertised string       // advertised sinful when self-registered (master address unavailable)
	adoptedInherited     bool         // Listener returned an inherited socket (shared-port or #119), not the fallback
	boundFallback        bool         // Listener returned the caller's fallback bind, not a shared-port/inherited socket
	commandListener      net.Listener // the socket Listener returned, whatever its provenance
	stopAlive            func()
	onReconfig           []func(*config.Config)

	// startTime is the daemon's construction time (DaemonStartTime); lastReconfig is the last
	// SIGHUP reconfigure (DaemonLastReconfigTime), 0 until the first. Both feed PublishAd.
	startTime    time.Time
	lastReconfig atomic.Int64
}

// New constructs a Daemon: it loads configuration and logging, and — when
// running under condor_master — connects to the master for readiness and
// keepalive signaling. Failure to reach the master is logged but not fatal:
// condor_master's own hang detection will eventually act, and a transient
// master glitch should not prevent the daemon from starting.
func New(opts Options) (*Daemon, error) {
	if opts.Subsys == "" {
		return nil, fmt.Errorf("daemon: Subsys is required")
	}

	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = config.New()
		if err != nil {
			return nil, fmt.Errorf("daemon: loading config: %w", err)
		}
	}

	// Drop privileges (if running as root and DROP_PRIVILEGES is enabled) before
	// building the logger or opening any other owned resource, so they belong to
	// the dropped-to user. The outcome is logged once the logger exists.
	drop, err := maybeDropPrivileges(cfg)
	if err != nil {
		return nil, fmt.Errorf("daemon: %w", err)
	}

	logger := opts.Logger
	if logger == nil {
		var err error
		logger, err = logging.FromConfigWithDaemon(opts.Subsys, cfg)
		if err != nil {
			return nil, fmt.Errorf("daemon: building logger: %w", err)
		}
	}
	// Under condor_master our stdout/stderr are wired to /dev/null, so anything that
	// escapes the logger -- a panic stack, a library writing to stderr, a bare fmt.Print
	// from a misconfiguration path -- vanishes. As soon as the log file exists, redirect
	// the process's stdout/stderr fds into it (and re-point on rotation) so that output is
	// captured. No-op when logging to a std stream or on a non-unix platform.
	if UnderCondorMaster() {
		captureStdoutStderr(logger)
	}
	switch {
	case drop.dropped:
		logger.Info(logging.DestinationGeneral, "dropped privileges", "euid", drop.uid, "egid", drop.gid)
	case drop.note != "":
		logger.Warn(logging.DestinationGeneral, drop.note)
	}

	grace := opts.ShutdownGrace
	if grace == 0 {
		grace = 15 * time.Second
	}
	fastGrace := opts.FastShutdownGrace
	if fastGrace == 0 {
		fastGrace = 5 * time.Second
	}
	fastGrace = min(fastGrace, grace)

	d := &Daemon{
		subsys:     opts.Subsys,
		localName:  opts.LocalName,
		sock:       opts.Sock,
		log:        logger,
		grace:      grace,
		fastGrace:  fastGrace,
		shutdownCh: make(chan struct{}),
		fastCh:     make(chan struct{}),
		startTime:  time.Now(),
	}
	d.cfg.Store(cfg)

	logEnvDiagnostic(logger)
	if UnderCondorMaster() {
		master, err := htcondor.MasterFromEnv()
		if err != nil {
			logger.Warn(logging.DestinationGeneral, "running under condor_master but master env unusable; readiness/keepalive disabled", "error", err)
		} else {
			// The master learns the daemon's name from the DC_SET_READY ad's
			// DaemonName. HTCondor does not export _CONDOR_DAEMON_NAME, so without
			// this the master logs an empty name ("Setting ready state 'Ready' for
			// "). Fall back to the subsystem, matching how C++ daemons name
			// themselves (e.g. the startd sends DaemonName = "STARTD").
			if master.DaemonName() == "" {
				master.SetDaemonName(opts.Subsys)
			}
			d.master = master
			logger.Info(logging.DestinationGeneral, "detected condor_master parent",
				"parent_pid", master.ParentPID(), "master_addr", master.Address())
		}
	}

	// The startup banner every Go HTCondor daemon logs, without each
	// main() reinventing it. Modeled on what a C++ daemon writes through
	// dprintf at startup (daemon_core_main.cpp): subsystem, version,
	// platform, pid and uid. That banner is the first thing anyone looks
	// for when asking "what is actually running here", and answering it
	// from the log beats going to find the binary.
	//
	// Emitted as separate lines rather than one, because each carries
	// structured attributes a log consumer can filter on; the "**"
	// prefix keeps it recognizable to eyes trained on condor logs.
	// Apply the configured log levels BEFORE the banner, so the banner
	// is subject to the same levels every later line is.
	//
	// This used to happen only in reconfigure(), which meant a daemon
	// ran at whatever level its caller happened to put in the
	// logging.Config until something sent it a SIGHUP. A Config built
	// without an explicit DefaultLevel gets the zero value, which is
	// VerbosityError -- so every Info line, this banner included, was
	// discarded on a daemon that had never been reconfigured. Startup
	// now matches the steady state instead of differing from it.
	logger.ApplyLevels(logging.ParseDestinationLevels(opts.Subsys, cfg), logging.DefaultDaemonLevel)

	b := version.GetBuild()
	logger.Info(logging.DestinationGeneral, "** "+strings.ToUpper(opts.Subsys)+" starting",
		"subsystem", opts.Subsys, "module", b.Module)
	logger.Info(logging.DestinationGeneral, "** "+CondorVersion(),
		"version", b.Version, "revision", b.ShortRevision(), "dirty", b.Dirty)
	logger.Info(logging.DestinationGeneral, "** "+CondorPlatform(),
		"goos", runtime.GOOS, "goarch", runtime.GOARCH)
	// Only the components actually linked in: an empty version reads as
	// "this is broken" rather than "not part of this build".
	stackAttrs := []any{"go", b.Stack.Go}
	if v := b.Stack.GolangHTCondor; v != "" {
		stackAttrs = append(stackAttrs, "golang_htcondor", v)
	}
	if v := b.Stack.ClassAd; v != "" {
		stackAttrs = append(stackAttrs, "classad", v)
	}
	if v := b.Stack.Cedar; v != "" {
		stackAttrs = append(stackAttrs, "cedar", v)
	}
	logger.Info(logging.DestinationGeneral, "** Go stack: "+b.Stack.String(), stackAttrs...)
	// pid is on every line already (see logging.buildFilteredLogger), so
	// it is in the message here for the benefit of eyes scanning for the
	// familiar C++ banner, not repeated as an attribute.
	logger.Info(logging.DestinationGeneral,
		fmt.Sprintf("** PID = %d RealUID = %d", os.Getpid(), os.Getuid()),
		"uid", os.Getuid(), "under_master", UnderCondorMaster())

	// After privileges are dropped, so the journal belongs to the service
	// account.
	d.openAudit(cfg)

	return d, nil
}

// Subsys returns the daemon's subsystem name.
func (d *Daemon) Subsys() string { return d.subsys }

// Config returns the daemon's configuration.
func (d *Daemon) Config() *config.Config { return d.cfg.Load() }

// Logger returns the daemon's logger.
func (d *Daemon) Logger() *logging.Logger { return d.log }

// UnderMaster reports whether the daemon is running under condor_master with a
// usable master connection (readiness/keepalive available).
func (d *Daemon) UnderMaster() bool { return d.master != nil }

// Master returns the condor_master client, or nil when running standalone.
func (d *Daemon) Master() *htcondor.Master { return d.master }

// OnReconfig registers a callback invoked (with freshly reloaded config) when
// the daemon receives SIGHUP.
func (d *Daemon) OnReconfig(fn func(*config.Config)) {
	d.mu.Lock()
	d.onReconfig = append(d.onReconfig, fn)
	d.mu.Unlock()
}

// Listener resolves the command-socket listener. Under condor_master with
// shared port on, it adopts the inherited shared-port fd from CONDOR_INHERIT.
// Otherwise (or when no shared-port token was passed) it calls fallback to bind
// a normal listener.
func (d *Daemon) Listener(fallback func() (net.Listener, error)) (net.Listener, error) {
	ln, err := d.listen(fallback)
	if err != nil {
		return nil, err
	}
	// Remembered so AdvertisedAddress can answer for a daemon that is not behind a
	// shared port, where the listener's own address is the only reachable one.
	d.mu.Lock()
	d.commandListener = ln
	d.mu.Unlock()
	return ln, nil
}

// listen is Listener's body: it picks the command socket but records nothing.
func (d *Daemon) listen(fallback func() (net.Listener, error)) (net.Listener, error) {
	spln, endpoint, err := resolveSharedPortListener(d.log)
	if err != nil {
		return nil, err
	}
	if spln != nil {
		d.mu.Lock()
		d.sharedPortName = endpoint
		d.adoptedInherited = true
		d.mu.Unlock()
		return spln, nil
	}
	// Non-shared-port under condor_master: adopt the command socket the master pre-created
	// and inherited to us, rather than binding our own (which would EADDRINUSE against the
	// master's already-bound port). See issue #119.
	if iln := resolveInheritedListener(d.log); iln != nil {
		d.warnSockUnused(iln)
		d.mu.Lock()
		d.adoptedInherited = true
		d.mu.Unlock()
		return iln, nil
	}
	// No socket was inherited, but shared port may still be in use (e.g. started outside
	// condor_master, or the master didn't pass a socket). Rather than a standalone bind
	// that peers can't reach through the shared port, self-register our own named socket
	// in the shared-port socket directory so the shared_port server routes to us.
	id := sharedPortID(d.subsys, d.localName, d.sock)
	if spln, sock, advertised, err := selfRegisterSharedPort(d.Config(), d.subsys, id, d.log); err != nil {
		d.log.Warn(logging.DestinationGeneral,
			"shared-port self-registration failed; falling back to standalone bind", "err", err.Error())
	} else if spln != nil {
		d.mu.Lock()
		d.sharedPortName = sock
		d.sharedPortAdvertised = advertised
		d.mu.Unlock()
		d.log.Info(logging.DestinationGeneral, "self-registered shared-port endpoint",
			"sock", sock, "address", advertised)
		return spln, nil
	}
	if fallback == nil {
		return nil, fmt.Errorf("daemon: no shared-port listener inherited and no fallback provided")
	}
	ln, err := fallback()
	if err != nil {
		return nil, err
	}
	d.warnSockUnused(ln)
	d.mu.Lock()
	d.boundFallback = true
	d.mu.Unlock()
	return ln, nil
}

// warnSockUnused logs that -sock names nothing when the command socket ln is not behind
// condor_shared_port: shared port is off, the socket directory is not writable, or the
// endpoint could not be registered.
func (d *Daemon) warnSockUnused(ln net.Listener) {
	if d.sock == "" {
		return
	}
	addr := ""
	if ln != nil && ln.Addr() != nil {
		addr = ln.Addr().String()
	}
	d.log.Warn(logging.DestinationGeneral,
		"-sock is not used: the command socket is not behind condor_shared_port",
		"sock", d.sock, "command_socket", addr)
}

// AdoptedInheritedListener reports whether Listener returned a socket inherited from
// condor_master (a shared-port endpoint or a pre-created command socket, issue #119)
// rather than one it bound itself. Valid only after Listener has been called.
//
// A daemon deciding whether to bind its own directly-dialable port wants
// BoundFallbackListener instead: a self-registered shared-port socket is not inherited,
// yet it leaves that port unbound just the same.
func (d *Daemon) AdoptedInheritedListener() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.adoptedInherited
}

// BoundFallbackListener reports whether Listener bound the caller's fallback -- the
// daemon's own directly-dialable address -- rather than returning a socket it got from
// elsewhere: an inherited one (shared-port endpoint or pre-created command socket) or a
// shared-port socket it self-registered.
//
// This is the question a daemon that also wants its own port has to ask. Only the
// fallback binds that address; every other outcome leaves it unbound, and both of the
// others hand back a socket that carries CEDAR through condor_shared_port, which no
// browser can be pointed at. AdoptedInheritedListener answers a narrower question (was
// it inherited) and says nothing about self-registration, so a daemon that used it to
// decide skipped its own port whenever shared port was on but no socket was inherited.
// Valid only after Listener has been called.
func (d *Daemon) BoundFallbackListener() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.boundFallback
}

// SharedPortName returns the shared-port "sock" id this daemon listens on (the
// inherited endpoint name), or "" when not running behind shared port. Valid
// only after Listener has been called.
func (d *Daemon) SharedPortName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sharedPortName
}

// ServerSecurityConfig builds the server-side security config for commands
// served on this daemon's command socket: htcondor.GetServerSecurityConfig
// from the daemon's current config, plus what only the daemon knows. Behind a
// shared port that is its sock id (SecurityConfig.SharedPortID), which FS
// authentication requires an HTCondor 25.14+ client's channel binding to name,
// as a C++ daemon checks it against its own command sinful; without it any id
// the client reports is accepted on the ip:port check alone.
//
// Its SciTokensMapper reads CERTIFICATE_MAPFILE, and its TokenRevoked
// SEC_TOKEN_REVOCATION_EXPR, from the daemon's config at each use rather than
// when the config is built.
//
// Call it after Listener, once for the base config and once for each
// per-command config (cedar/server's SecurityConfigForCommand).
func (d *Daemon) ServerSecurityConfig(command int, secContext string) (*security.SecurityConfig, error) {
	sc, err := htcondor.GetServerSecurityConfig(d.Config(), command, secContext)
	if err != nil {
		return nil, err
	}
	sc.SharedPortID = d.SharedPortName()
	// FS channel binding accepts a client that dialed the address we advertise,
	// as C++ does through its own command sinful: behind TCP_FORWARDING_HOST or
	// a private network the client names that address, not our local socket.
	// Empty until Listener has run, which leaves the local-address check alone.
	if addr := d.AdvertisedAddress(); addr != "" {
		sc.CommandSinful = "<" + addr + ">"
	}
	if id, ok := d.Config().Get("SHARED_PORT_DEFAULT_ID"); ok {
		sc.SharedPortDefaultID = strings.TrimSpace(id)
	}
	// Map SciTokens through the CERTIFICATE_MAPFILE of the daemon's current
	// config, so a reconfig that sets or moves it applies to configs built
	// before it.
	sc.SciTokensMapper = htcondor.SciTokensMapper(d.Config)
	// Likewise SEC_TOKEN_REVOCATION_EXPR, read at each IDTOKEN as HTCondor
	// reads it at each authentication: a reconfig that revokes a token
	// applies to configs built at startup, not only to the per-level ones
	// rebuilt on reconfig.
	sc.TokenRevoked = htcondor.TokenRevocationCheck(d.Config)
	return sc, nil
}

// AdvertisedSinful derives this daemon's externally reachable command address
// when it is running behind shared port: the shared-port server's host:port
// (taken from the inherited master command address, which shares the shared-port
// server's TCP endpoint) with this daemon's "sock" id. It returns ("", false)
// when not behind shared port, or when the master address is unavailable or
// unparseable.
//
// This assumes the common deployment where the daemon's shared-port server is
// the same one fronting condor_master (USE_SHARED_PORT with the master's
// shared_port). If a separate routable address is required (e.g.
// TCP_FORWARDING_HOST), supply it explicitly rather than relying on this.
func (d *Daemon) AdvertisedSinful() (string, bool) {
	sock := d.SharedPortName()
	if sock == "" {
		return "", false
	}
	// When we self-registered (no inherited socket), the reachable address was derived
	// from the shared_port server's ad file at bind time; the master address may not be
	// available. Prefer that.
	d.mu.Lock()
	advertised := d.sharedPortAdvertised
	d.mu.Unlock()
	if advertised == "" {
		if d.master == nil {
			return "", false
		}
		var ok bool
		if advertised, ok = deriveAdvertisedSinful(d.master.Address(), sock); !ok {
			return "", false
		}
	}
	// Both paths, not just the master-derived one: a self-registered daemon takes its
	// address from the shared_port server's ad file, which needs the alias just as much.
	return WithHostAlias(advertised, d.Config()), true
}

// AdvertisedAddress is this daemon's externally reachable command address, unbracketed:
// the shared-port sinful (AdvertisedSinful) when behind a shared port, otherwise the
// address of the command socket Listener returned. It is "" only when Listener has not
// run or produced nothing to advertise.
//
// Every Go daemon needs this, and before it existed every Go daemon wrote it out
// longhand -- the same six-line "shared-port sinful, else ln.Addr()" helper copied into
// the collector, the negotiator, the schedd, the startd, htcondordb and the pelican
// manager. PublishAd could not do it for them because it had only AdvertisedSinful,
// which is empty off the shared port, so a daemon with a plain bind advertised no
// MyAddress at all and each one patched that up in its own augment callback. One copy
// here is one place to be right about the alias, and one place to fix next time.
func (d *Daemon) AdvertisedAddress() string {
	if sinful, ok := d.AdvertisedSinful(); ok && sinful != "" {
		return sinful
	}
	d.mu.Lock()
	ln := d.commandListener
	d.mu.Unlock()
	return d.ListenerAddress(ln)
}

// ListenerAddress is the address a peer dials to reach ln, a socket this daemon bound
// itself, unbracketed: ln's address with a wildcard host replaced as deWildcard does and
// HOST_ALIAS attached as WithHostAlias does. It is "" for a nil listener. A daemon that
// serves commands on a socket other than the one Listener returned advertises that
// socket with it.
func (d *Daemon) ListenerAddress(ln net.Listener) string {
	if ln == nil || ln.Addr() == nil {
		return ""
	}
	return WithHostAlias(deWildcard(ln.Addr().String(), d.Config()), d.Config())
}

// deWildcard replaces an unspecified host in a bound address with one a
// peer can actually dial, leaving anything else alone.
//
// A wildcard bind is the ordinary case -- BIND_ALL_INTERFACES defaults
// to true, so both non-shared-port paths produce one: the command socket
// inherited from condor_master and the caller's own fallback bind. Its
// Addr() is "[::]:PORT" or "0.0.0.0:PORT", and publishing that verbatim
// put MyAddress = "<[::]:PORT?alias=...>" in the collector ad, which is
// not an address: a peer that dials it reaches its own loopback or is
// refused. The alias does not rescue it, being checked against the SSL
// certificate rather than dialled.
//
// C++ never publishes one, because condor_getsockname_ex substitutes the
// host's local IP before Sock::get_sinful builds the string, and
// get_sinful_public lets TCP_FORWARDING_HOST override that. This is the
// same ladder:
//
//  1. TCP_FORWARDING_HOST, the operator's explicit answer;
//  2. the detected local address OF THE SAME FAMILY -- an IPv6 wildcard
//     must not come back as an IPv4 literal, or an IPv6-only peer has
//     nothing to dial;
//  3. FULL_HOSTNAME, which is already what the ad's Machine attribute is
//     built from.
//
// If none of those is available the address is returned untouched: a
// wrong address is bad, an invented one is worse.
func deWildcard(addr string, cfg *config.Config) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if host != "" && (ip == nil || !ip.IsUnspecified()) {
		return addr // a concrete host the operator or the OS chose
	}

	// Order the detected addresses by the bound family, but check every
	// candidate's family before taking it: IP_ADDRESS is whichever of
	// the two the machine happens to prefer, so an IPv4 wildcard could
	// otherwise come back as an IPv6 literal. A candidate that is not an
	// IP literal is a hostname and resolves to either.
	candidates := []string{"TCP_FORWARDING_HOST"}
	if ip != nil && ip.To4() == nil {
		candidates = append(candidates, "IPV6_ADDRESS", "IP_ADDRESS")
	} else {
		candidates = append(candidates, "IPV4_ADDRESS", "IP_ADDRESS")
	}
	candidates = append(candidates, "FULL_HOSTNAME")

	for _, key := range candidates {
		h := configGet(cfg, key)
		if h == "" {
			continue
		}
		if hip := net.ParseIP(h); hip != nil && ip != nil && (hip.To4() == nil) != (ip.To4() == nil) {
			continue // right address, wrong family
		}
		return net.JoinHostPort(h, port)
	}
	return addr
}

// deriveAdvertisedSinful builds this daemon's reachable address from the command address
// of the shared-port server fronting us and our own sock id. Returns ("", false) if
// serverAddr has no usable host:port or sock is empty.
//
// The result is the server's address with sock= replaced, NOT a fresh host:port+sock:
// everything else the server published is how it is reached, and rebuilding from the
// parsed host and port silently dropped all of it -- alias= (the name an SSL client
// checks the certificate against), addrs= (the IPv6 address, so an IPv6-only peer had
// nothing to dial), noUDP, PrivNet= and CCBID=. That is golang-htcondor#896, and
// inheriting the parameters is also what C++ does: SharedPortEndpoint derives a
// daemon's address from the shared-port server's own, adding only the sock id.
//
// A PrivAddr gets our sock id too, as SharedPortEndpoint::InitRemoteAddress
// sets it on the private address. Inheriting the server's PrivAddr unchanged
// advertised the master's (or no) sock there, so a peer on our private network,
// which dials PrivAddr, reached the master instead of us.
//
// The address comes back unbracketed, as it always has: callers write it into ad
// attributes and address files that bracket it themselves.
func deriveAdvertisedSinful(serverAddr, sock string) (string, bool) {
	if sock == "" {
		return "", false
	}
	info, err := addresses.ParseSinful(serverAddr)
	if err != nil || info.Host == "" || info.Port == "" {
		return "", false
	}
	advertised := addresses.WithParam(serverAddr, "sock", sock)
	if priv := strings.TrimSpace(info.PrivateAddr); priv != "" {
		if !strings.HasPrefix(priv, "<") {
			priv = "<" + priv + ">"
		}
		advertised = addresses.WithParam(advertised, "PrivAddr", addresses.WithParam(priv, "sock", sock))
	}
	return trimAngle(advertised), true
}

// WithHostAlias attaches the sinful "alias" parameter -- the host an SSL client checks
// the daemon's certificate against -- when addr does not already name one.
//
// Behind a shared port the address host is the shared-port server's IP, and HTCondor
// host certificates carry DNS names and no IP SANs, so without an alias every SSL
// authentication from off the machine fails the certificate check. Inheriting the
// shared-port server's parameters usually supplies one already; this covers what that
// cannot -- a daemon with a plain bind, and a shared-port server whose own address
// carries no alias.
//
// The value is HOST_ALIAS, which parameter defaults make $(FULL_HOSTNAME), the same
// knob and default the C++ daemons use (Sock::get_sinful and SharedPortEndpoint set the
// alias from HOST_ALIAS and nothing else). An operator serving a certificate under some
// other name -- a load balancer, a CNAME -- sets HOST_ALIAS and is believed, exactly as
// in C++. WithParam applies HTCondor's own %XX escaping, so a value holding '?', '&' or
// '=' cannot make the rest of the address parse as something else.
//
// Exported because a daemon that advertises an address this package did not pick cannot
// otherwise get the alias right: golang-ccb prefers a directly-bound public port for its
// CCB contact, and copying three lines of this rule into it is how the bug it comes from
// spread in the first place.
func WithHostAlias(addr string, cfg *config.Config) string {
	if cfg == nil || strings.TrimSpace(addr) == "" {
		return addr
	}
	if info, err := addresses.ParseSinful(addr); err == nil && info.Alias != "" {
		return addr
	}
	alias := configGet(cfg, "HOST_ALIAS")
	// '#' is the one character that must be rejected rather than escaped: cedar's
	// encoder treats it as safe (it is legal in a sinful), but a CCB contact string is
	// this address followed by "#<id>" and is split on the LAST '#', so an alias
	// carrying one would silently redirect the hop. No host name contains '#'.
	if alias == "" || strings.ContainsRune(alias, '#') {
		return addr
	}
	return trimAngle(addresses.WithParam(addr, "alias", alias))
}

// trimAngle is ensureAngle's inverse: the unbracketed form these addresses are passed
// around in.
func trimAngle(addr string) string {
	addr = strings.TrimSpace(addr)
	if strings.HasPrefix(addr, "<") && strings.HasSuffix(addr, ">") {
		return addr[1 : len(addr)-1]
	}
	return addr
}

// Serve runs the daemon lifecycle. It starts serve(ctx, ln) in the background,
// notifies condor_master that initialization is complete (DC_SET_READY), runs
// the keepalive loop (DC_CHILDALIVE), and blocks until:
//
//   - serve returns (its error is returned), or
//   - ctx is cancelled, or
//   - a termination signal (SIGTERM/SIGINT) arrives — Serve cancels the served
//     handler, waits up to ShutdownGrace for it to stop, and returns nil, or
//   - SIGQUIT arrives — the same, but the handler's context has the cause
//     ErrFastShutdown and Serve waits at most FastShutdownGrace. SIGQUIT during
//     a graceful stop shortens the wait to FastShutdownGrace.
//
// SIGHUP reloads the configuration and invokes any OnReconfig callbacks.
//
// serve must honor ctx cancellation (return promptly once ctx is done); a
// cedar/server Server.Serve and a wrapped http.Server both satisfy this.
func (d *Daemon) Serve(ctx context.Context, ln net.Listener, serve func(context.Context, net.Listener) error) error {
	return d.ServeListeners(ctx, serve, ln)
}

// ServeListeners is Serve generalized to more than one listener: it runs serve(ctx, ln)
// concurrently on each listener, all sharing the same handler, and returns when the first
// serve loop errors, when ctx is cancelled, or on a termination signal (draining every serve
// loop within ShutdownGrace on the graceful paths). Use it when a daemon must accept on
// several sockets at once — e.g. a CCB that inherits its managed command socket from
// condor_master AND binds its own directly-dialable public port. serve must be safe to run
// concurrently across listeners (a cedar/server Server is: its Serve is a stateless
// accept-loop over a shared dispatcher). Requires at least one listener.
func (d *Daemon) ServeListeners(ctx context.Context, serve func(context.Context, net.Listener) error, lns ...net.Listener) error {
	if len(lns) == 0 {
		return fmt.Errorf("daemon: ServeListeners requires at least one listener")
	}

	// Single-knob session persistence (SEC_PERSIST_SESSIONS, default off):
	// restore/persist the CEDAR session cache without any per-binary wiring (see
	// sessionPersistenceFromConfig). Runs before the serve loops so the first
	// request can already resume a session.
	//
	// The store comes from whichever backend is linked. An ordinary build
	// links SQLite (sessionstore_sqlite.go); one built with
	// -tags condor_nosqlite links none and fails here rather than starting
	// without the persistence that was configured.
	closeSessions, err := d.sessionPersistenceFromConfig()
	if err != nil {
		return err
	}
	if closeSessions != nil {
		defer closeSessions()
	}
	// The serve loops have stopped by the time this runs (defers run in
	// reverse), so no event arrives after the journal closes.
	defer d.closeAudit()

	ctx, cancelCause := context.WithCancelCause(ctx)
	cancel := func() { cancelCause(nil) }
	defer cancel()

	sigCh := make(chan os.Signal, 4)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sigCh)
	// SIGQUIT is the fast stop. Unhandled, Go's runtime answers it by printing
	// every goroutine's stack and exiting with status 2. It has its own channel
	// so a graceful wait can watch for it.
	quitCh := make(chan os.Signal, 1)
	signal.Notify(quitCh, syscall.SIGQUIT)
	defer signal.Stop(quitCh)

	serveErr := make(chan error, len(lns))
	for _, ln := range lns {
		ln := ln
		go func() { serveErr <- serve(ctx, ln) }()
	}

	d.signalReady(ctx)
	d.startKeepAlive(ctx)
	defer d.stopKeepAlive()

	// Parent-death monitor. A C++ DaemonCore daemon exits when its condor_master
	// parent vanishes; ours must too. If the master dies without gracefully
	// signaling us (a crash, or a test harness killing it), no SIGTERM is
	// delivered — we are silently reparented (to launchd on macOS, init/a
	// subreaper on Linux) and would otherwise spin forever. This monitor notices
	// the master is gone and drives the same graceful shutdown path as SIGTERM.
	// It runs ONLY under condor_master, where the contract "our parent pid
	// changing ⇒ the master exited" holds; a standalone daemon's parent is a
	// shell/test that may legitimately change, so the monitor is disabled there.
	// Complementary to keepalive: keepalive tells the master we are alive; this
	// notices the master dying.
	masterGoneCh := make(chan struct{})
	if d.UnderMaster() {
		originalPPID := d.master.ParentPID()
		if originalPPID <= 0 {
			originalPPID = os.Getppid()
		}
		stopMonitor := make(chan struct{})
		monitorDone := make(chan struct{})
		go d.masterMonitor(originalPPID, stopMonitor, monitorDone, masterGoneCh)
		// Stop the monitor on any Serve exit. This defer is registered after the
		// ctx cancel defer, so (LIFO) it runs first: we halt and join the monitor
		// goroutine before anything else tears down.
		defer func() {
			close(stopMonitor)
			<-monitorDone
		}()
	}

	// Session-cache persistence: snapshot periodically, and on shutdown stop the
	// loop, wait for it to exit, then take a final snapshot — so no snapshot can
	// race the caller's store Close.
	if d.sessionStore != nil {
		sctx, scancel := context.WithCancel(ctx)
		loopDone := make(chan struct{})
		go func() { defer close(loopDone); d.sessionSnapshotLoop(sctx) }()
		defer func() {
			scancel()
			<-loopDone
			d.finalSessionSnapshot()
		}()
	}

	for {
		select {
		case err := <-serveErr:
			// One serve loop exited (a listener failed). Cancel the rest, wait for them
			// within grace, and surface the first error.
			cancel()
			d.waitServe(serveErr, len(lns)-1, false, quitCh)
			return err
		case <-ctx.Done():
			d.waitServe(serveErr, len(lns), false, quitCh)
			return ctx.Err()
		case <-d.shutdownCh:
			// Shutdown() was called (e.g. by a DC_OFF command handler); treat it
			// like a termination signal: graceful, returns nil.
			d.log.Info(logging.DestinationGeneral, "shutdown requested; shutting down")
			cancel()
			d.waitServe(serveErr, len(lns), false, quitCh)
			d.logStopped("shutdown requested")
			return nil
		case <-d.fastCh:
			// ShutdownFast() was called (e.g. by DC_OFF_FAST).
			d.log.Info(logging.DestinationGeneral, "fast shutdown requested; shutting down fast")
			cancelCause(ErrFastShutdown)
			d.waitServe(serveErr, len(lns), true, nil)
			d.logStopped("fast shutdown requested")
			return nil
		case sig := <-quitCh:
			d.log.Info(logging.DestinationGeneral, "received fast shutdown signal; shutting down fast", "signal", sig.String())
			cancelCause(ErrFastShutdown)
			d.waitServe(serveErr, len(lns), true, nil)
			d.logStopped("signal " + sig.String())
			return nil
		case <-masterGoneCh:
			// The condor_master parent died without signaling us. Treat it like a
			// termination signal: graceful, returns nil. (The monitor already
			// logged the specifics.)
			cancel()
			d.waitServe(serveErr, len(lns), false, quitCh)
			return nil
		case sig := <-sigCh:
			switch sig {
			case syscall.SIGHUP:
				d.reconfigure()
			default: // SIGTERM / SIGINT
				d.log.Info(logging.DestinationGeneral, "received termination signal; shutting down", "signal", sig.String())
				cancel()
				d.waitServe(serveErr, len(lns), false, quitCh)
				d.logStopped("signal " + sig.String())
				return nil
			}
		}
	}
}

// Shutdown requests a graceful stop of a running Serve: it cancels the served
// handler, waits up to ShutdownGrace, and makes Serve return nil. Safe to call
// from a command handler (e.g. DC_OFF) or any goroutine; idempotent and a no-op
// before Serve starts (the request is latched and observed once Serve runs).
func (d *Daemon) Shutdown() {
	d.shutdownOnce.Do(func() { close(d.shutdownCh) })
}

// ShutdownFast requests a fast stop of a running Serve, as SIGQUIT does: it
// cancels the served handler with the cause ErrFastShutdown, waits up to
// FastShutdownGrace, and makes Serve return nil. During a graceful stop it
// shortens the wait to FastShutdownGrace. Like Shutdown, it is safe from any
// goroutine, idempotent, and latched until Serve runs.
func (d *Daemon) ShutdownFast() {
	d.fastOnce.Do(func() { close(d.fastCh) })
}

// Reconfigure reloads the configuration and runs OnReconfig callbacks, the same
// work SIGHUP triggers. Safe to call from a command handler (e.g. DC_RECONFIG).
func (d *Daemon) Reconfigure() {
	d.reconfigure()
}

// waitServe waits for n serve loops to finish, bounded (in total) by ShutdownGrace, or by
// FastShutdownGrace when fast, so a hung handler cannot delay shutdown past the grace
// period regardless of listener count. A graceful wait watches for a fast stop
// (ShutdownFast, or SIGQUIT on quit) and then waits at most FastShutdownGrace more.
func (d *Daemon) waitServe(serveErr <-chan error, n int, fast bool, quit <-chan os.Signal) {
	// Announce the drain so the (possibly long, possibly noisy) shutdown window has
	// context in the log: a daemon draining active work -- e.g. a collector flushing
	// ads to a database that may itself be down -- otherwise looks like an unexplained
	// burst of errors after a silent stop.
	grace := d.grace
	fastReq := d.fastCh
	if fast {
		grace = d.fastGrace
		fastReq, quit = nil, nil
	}
	if n > 0 {
		d.log.Info(logging.DestinationGeneral, "draining active work before shutdown",
			"grace", grace.String(), "pending", n)
	}
	deadline := time.Now().Add(grace)
	timer := time.NewTimer(grace)
	defer timer.Stop()
	shorten := func(why string) {
		fastReq, quit = nil, nil
		if time.Until(deadline) <= d.fastGrace {
			return
		}
		d.log.Info(logging.DestinationGeneral, why+"; shortening the drain",
			"grace", d.fastGrace.String())
		grace, deadline = d.fastGrace, time.Now().Add(d.fastGrace)
		timer.Reset(d.fastGrace)
	}
	for i := 0; i < n; {
		select {
		case <-serveErr:
			i++
		case <-fastReq:
			shorten("fast shutdown requested")
		case sig := <-quit:
			shorten("received fast shutdown signal " + sig.String())
		case <-timer.C:
			d.log.Warn(logging.DestinationGeneral, "served handler(s) did not stop within grace period",
				"grace", grace.String(), "pending", n-i)
			return
		}
	}
	if n > 0 {
		d.log.Info(logging.DestinationGeneral, "shutdown drain complete")
	}
}

// reconfigure reloads config from CONDOR_CONFIG and runs OnReconfig callbacks.
func (d *Daemon) reconfigure() {
	d.log.Info(logging.DestinationGeneral, "received SIGHUP; reloading configuration")
	// Reload preserving the original options (subsystem/local name) so <SUBSYS>.PARAM
	// overrides still resolve after a reconfig; a bare config.New() would drop them.
	cfg, err := config.NewWithOptions(d.cfg.Load().Options())
	if err != nil {
		d.log.Warn(logging.DestinationGeneral, "reconfigure: reloading config failed; keeping current", "error", err)
		return
	}
	d.cfg.Store(cfg)
	d.lastReconfig.Store(time.Now().Unix())
	// HTCondor re-reads CERTIFICATE_MAPFILE after every reconfig.
	htcondor.ReloadCertificateMapFile()
	// And it reads the SSL host cert/key and token signing keys from disk on
	// every handshake, so a reconfig has to drop what this process cached of
	// them. Without this a rotated signing key went on being honoured until
	// the daemon restarted.
	htcondor.ReloadCredentials()
	// Re-apply per-destination log levels from the reloaded config, so condor_reconfig
	// changes log verbosity on the running daemon (the levels are held in a live atomic
	// snapshot the installed handlers read).
	d.log.ApplyLevels(logging.ParseDestinationLevels(d.subsys, cfg), logging.DefaultDaemonLevel)
	d.mu.Lock()
	cbs := append([]func(*config.Config){}, d.onReconfig...)
	d.mu.Unlock()
	for _, fn := range cbs {
		fn(cfg)
	}
}

// signalReady tells the master initialization is complete. No-op when standalone.
func (d *Daemon) signalReady(ctx context.Context) {
	if d.master == nil {
		return
	}
	if err := d.master.SendReady(ctx, nil); err != nil {
		d.log.Warn(logging.DestinationGeneral, "DC_SET_READY failed", "error", err, "master_addr", d.master.Address())
		return
	}
	d.log.Info(logging.DestinationGeneral, "DC_SET_READY sent", "master_addr", d.master.Address())
}

// startKeepAlive begins the DC_CHILDALIVE loop. No-op when standalone.
func (d *Daemon) startKeepAlive(ctx context.Context) {
	if d.master == nil {
		return
	}
	stop, errs, err := d.master.StartKeepAlive(ctx, nil)
	if err != nil {
		d.log.Warn(logging.DestinationGeneral, "initial DC_CHILDALIVE failed; keepalive loop not started", "error", err)
		return
	}
	d.mu.Lock()
	d.stopAlive = stop
	d.mu.Unlock()
	go func() {
		for e := range errs {
			d.log.Warn(logging.DestinationGeneral, "DC_CHILDALIVE error", "error", e)
		}
	}()
}

// masterPollInterval is how often the parent-death monitor checks whether the
// condor_master parent is still alive. Small enough that tests don't wait long,
// but a poll (not a busy loop).
const masterPollInterval = 2 * time.Second

// masterMonitor polls for the condor_master parent dying and closes goneCh when
// it does, driving Serve down the graceful-shutdown path. originalPPID is our
// parent pid recorded at Serve start (the master pid). stop halts the loop
// (closed by Serve on exit); done is closed when the goroutine returns so Serve
// can join it. It runs only under condor_master; see the call site in Serve.
func (d *Daemon) masterMonitor(originalPPID int, stop <-chan struct{}, done chan<- struct{}, goneCh chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(masterPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			currentPPID := os.Getppid()
			if masterGone(originalPPID, currentPPID, func() bool { return pidAlive(originalPPID) }) {
				d.log.Info(logging.DestinationGeneral, "condor_master parent exited; shutting down",
					"master_pid", originalPPID, "current_ppid", currentPPID)
				close(goneCh)
				return
			}
		}
	}
}

// masterGone decides whether the condor_master parent has died, given the parent
// pid recorded at Serve start (originalPPID), the current parent pid, and a probe
// that reports whether the recorded master pid is still alive.
//
// The parent changing (currentPPID != originalPPID) is the primary, race-free
// signal: under condor_master the only way our parent pid changes is the master
// exiting and us being reparented (to launchd=1 on macOS, init/a subreaper on
// Linux). It is portable across those platforms and never has a false negative —
// once reparented, os.Getppid() no longer equals the master pid. We deliberately
// do NOT key on PPID==1, since a subreaper could adopt us to a non-1 pid.
//
// As a belt-and-suspenders secondary check, a recorded master pid that no longer
// exists (masterAlive false, i.e. kill(pid,0)→ESRCH) also means gone; this covers
// the (theoretical) case where reparenting hasn't yet updated PPID.
func masterGone(originalPPID, currentPPID int, masterAlive func() bool) bool {
	if currentPPID != originalPPID {
		return true
	}
	if masterAlive != nil && !masterAlive() {
		return true
	}
	return false
}

// pidAlive reports whether pid names a live process, via signal 0. ESRCH means
// gone; EPERM means it exists but we may not signal it (still alive).
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// stopKeepAlive halts the keepalive loop. Idempotent.
func (d *Daemon) stopKeepAlive() {
	d.mu.Lock()
	stop := d.stopAlive
	d.stopAlive = nil
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// logStopped closes the banner the daemon opened at startup.
//
// A daemon that stops without saying so is indistinguishable in the log
// from one that was killed, crashed, or is still running and merely
// quiet -- and the uptime is the first thing asked when something
// restarted unexpectedly.
func (d *Daemon) logStopped(reason string) {
	up := time.Since(d.startTime).Round(time.Second)
	d.log.Info(logging.DestinationGeneral,
		fmt.Sprintf("** %s stopped after %s (%s)", strings.ToUpper(d.subsys), up, reason),
		"subsystem", d.subsys, "uptime", up.String(), "reason", reason)
}
