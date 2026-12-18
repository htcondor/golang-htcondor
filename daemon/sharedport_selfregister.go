package daemon

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/addresses"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/sharedport"
)

// selfRegisterSharedPort binds this daemon's own named socket in the shared-port socket
// directory so the shared_port server routes forwarded connections to it. It is used when
// the daemon was NOT handed an inherited shared-port fd (started outside condor_master, or
// the master did not pass one) but shared port is in use -- rather than falling back to a
// standalone TCP bind that peers cannot reach through the shared port.
//
// This is the client-created-socket half of HTCondor's SharedPortEndpoint: bind a UDS at
// <DAEMON_SOCKET_DIR>/<sock>, and the shared_port server (which connects as root and tries
// the on-disk socket directory even on Linux) forwards accepted TCP connections to it via
// SCM_RIGHTS. The receive side is the same protocol sharedport.Listen already speaks for
// the inherited-fd case.
//
// The endpoint is named sock, which the caller chose with sharedPortID. It is refused, not
// altered, when the shared_port server could not route to it (see checkSharedPortID). A
// socket file already at that name is removed and replaced, as SharedPortEndpoint does: the
// name carries the pid (or was fixed by -sock), so a file there is taken to be left behind
// by a process that has exited.
//
// It returns the listener, the "sock" id, and the advertised sinful (host:port?sock=id)
// derived from the shared_port server's ad file. It returns (nil, "", "", nil) -- telling
// the caller to fall back to a standalone bind -- when self-registration does not apply:
// shared port disabled for this subsystem, no socket directory or one this process cannot
// write (SharedPortEndpoint::UseSharedPort), or the shared_port server ad (hence a
// routable address) is unavailable. A refused id or a hard bind failure is returned as an
// error.
func selfRegisterSharedPort(cfg *config.Config, subsys, sock string, logger *logging.Logger) (*sharedport.Listener, string, string, error) {
	if cfg == nil || !sharedPortEnabled(cfg, subsys) {
		return nil, "", "", nil
	}
	socketDir := daemonSocketDir(cfg)
	if socketDir == "" {
		logger.Warn(logging.DestinationGeneral,
			"shared-port self-registration skipped: no DAEMON_SOCKET_DIR available; falling back to standalone bind")
		return nil, "", "", nil
	}
	if why := socketDirUnwritable(socketDir); why != "" {
		logger.Warn(logging.DestinationGeneral,
			"shared-port self-registration skipped; falling back to standalone bind",
			"reason", why)
		return nil, "", "", nil
	}
	serverAddr, err := sharedPortServerAddress(cfg)
	if err != nil {
		// Without the server's public address we can't advertise a reachable sinful, and
		// a socket nobody routes to is useless -- fall back to a standalone bind.
		logger.Warn(logging.DestinationGeneral,
			"shared-port self-registration skipped; falling back to standalone bind",
			"reason", err.Error())
		return nil, "", "", nil
	}
	if err := checkSharedPortID(sock); err != nil {
		return nil, "", "", err
	}
	advertised, ok := deriveAdvertisedSinful(serverAddr, sock)
	if !ok {
		logger.Warn(logging.DestinationGeneral,
			"shared-port self-registration skipped: shared_port server address unusable; falling back to standalone bind",
			"server_address", serverAddr)
		return nil, "", "", nil
	}

	socketPath := filepath.Join(socketDir, sock)
	if _, err := os.Lstat(socketPath); err == nil {
		logger.Warn(logging.DestinationGeneral, "removing pre-existing shared-port socket", "path", socketPath)
	}
	logf := func(format string, args ...any) {
		logger.Warn(logging.DestinationGeneral, "shared-port event", "msg", fmt.Sprintf(format, args...))
	}
	ln, err := sharedport.Listen(socketPath, sharedport.Options{
		HandshakeTimeout: 10 * time.Second,
		Logf:             logf,
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("bind shared-port socket %s: %w", socketPath, err)
	}
	return ln, sock, advertised, nil
}

// sharedPortEnabled reports whether shared port is enabled for this subsystem:
// <SUBSYS>_USE_SHARED_PORT if set, else USE_SHARED_PORT (default true).
func sharedPortEnabled(cfg *config.Config, subsys string) bool {
	if subsys != "" {
		if v, ok := cfg.Get(strings.ToUpper(subsys) + "_USE_SHARED_PORT"); ok {
			return configTruthy(v)
		}
	}
	if v, ok := cfg.Get("USE_SHARED_PORT"); ok {
		return configTruthy(v)
	}
	return true
}

// daemonSocketDir resolves DAEMON_SOCKET_DIR, expanding the "auto" default to
// $(LOCK)/daemon_sock -- matching HTCondor's GetAltDaemonSocketDir on-disk directory,
// which the shared_port server always tries (even in the Linux abstract-socket default).
func daemonSocketDir(cfg *config.Config) string {
	if dir, ok := cfg.Get("DAEMON_SOCKET_DIR"); ok {
		if d := strings.TrimSpace(dir); d != "" && d != "auto" {
			return d
		}
	}
	lock, _ := cfg.Get("LOCK")
	if lock = strings.TrimSpace(lock); lock == "" {
		return ""
	}
	return filepath.Join(lock, "daemon_sock")
}

// sharedPortServerAddress reads the shared_port server's public sinful (the MyAddress
// attribute) from its ad file (SHARED_PORT_DAEMON_AD_FILE, default $(LOCK)/shared_port_ad),
// which the server writes on startup. That address fronts the shared port's TCP endpoint,
// so it is the host:port a peer dials to reach us via our sock id.
func sharedPortServerAddress(cfg *config.Config) (string, error) {
	adFile, _ := cfg.Get("SHARED_PORT_DAEMON_AD_FILE")
	adFile = strings.TrimSpace(adFile)
	if adFile == "" {
		return "", fmt.Errorf("SHARED_PORT_DAEMON_AD_FILE not configured")
	}
	data, err := os.ReadFile(adFile) //nolint:gosec // G304: operator-configured ad-file path from HTCondor config
	if err != nil {
		return "", fmt.Errorf("reading shared_port server ad %s: %w", adFile, err)
	}
	ad, err := classad.ParseOld(string(data))
	if err != nil {
		return "", fmt.Errorf("parsing shared_port server ad %s: %w", adFile, err)
	}
	addr, ok := ad.EvaluateAttrString("MyAddress")
	if !ok || strings.TrimSpace(addr) == "" {
		return "", fmt.Errorf("shared_port server ad %s has no MyAddress", adFile)
	}
	return strings.TrimSpace(addr), nil
}

// sharedPortID is the shared-port id DaemonCore gives a daemon's own endpoint
// (SharedPortEndpoint's constructor): sock, exactly as given, when -sock named one;
// otherwise generateEndpointName of the local name, or of the subsystem when there is no
// local name.
func sharedPortID(subsys, localName, sock string) string {
	if sock != "" {
		return sock
	}
	if localName != "" {
		return generateEndpointName(localName)
	}
	return generateEndpointName(subsys)
}

// checkSharedPortID refuses an id the shared_port server could not route a connection to.
// The server accepts only letters, digits, '.', '-' and '_' in an id
// (SharedPortClient::SharedPortIdIsValid), which also keeps out a path separator; "." and
// ".." pass that check but name the socket directory or its parent, not a socket in it.
func checkSharedPortID(id string) error {
	if id == "." || id == ".." || !addresses.IsValidSharedPortID(id) {
		return fmt.Errorf("%q is not a shared-port id: it must be letters, digits, '.', '-' and '_', and not \".\" or \"..\"", id)
	}
	return nil
}

// generateEndpointName builds a shared-port id of the form <name>_<pid>_<rand4hex>, as
// SharedPortEndpoint::GenerateEndpointName does for a process's first endpoint: the name
// lower-cased, then the pid, then a random tag that guards against a reused pid.
func generateEndpointName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = "daemon"
	}
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand should never fail; fall back to a fixed tag rather than panic.
		b[0], b[1] = 0, 0
	}
	return fmt.Sprintf("%s_%d_%04x", name, os.Getpid(), uint16(b[0])<<8|uint16(b[1]))
}
