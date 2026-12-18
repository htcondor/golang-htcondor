//go:build unix

package daemon

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"github.com/htcondor/golang-htcondor/logging"
)

// sockTestPool is a host running condor_shared_port, as far as a self-registering daemon
// can tell: a LOCK directory (so DAEMON_SOCKET_DIR is $(LOCK)/daemon_sock) holding the
// server's ad file.
type sockTestPool struct {
	lock      string
	socketDir string
	config    string
}

func newSockTestPool(t *testing.T) sockTestPool {
	t.Helper()
	lock := shortTempDir(t)
	adFile := filepath.Join(lock, "shared_port_ad")
	if err := os.WriteFile(adFile, []byte("MyAddress = \"<127.0.0.1:9618?addrs=127.0.0.1-9618&noUDP>\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sockTestPool{
		lock:      lock,
		socketDir: filepath.Join(lock, "daemon_sock"),
		config:    "LOCK = " + lock + "\nUSE_SHARED_PORT = true\n",
	}
}

// sockTestDaemon is a Daemon built from opts and config text, logging to a file the test
// can read back.
type sockTestDaemon struct {
	*Daemon
	logPath string
}

func newSockTestDaemon(t *testing.T, cfgText string, opts Options) sockTestDaemon {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "/dev/null")
	t.Setenv("CONDOR_INHERIT", "")
	logPath := filepath.Join(t.TempDir(), "log")
	logger, err := logging.New(&logging.Config{OutputPath: logPath, SkipGlobalInstall: true})
	if err != nil {
		t.Fatal(err)
	}
	if opts.Subsys == "" {
		opts.Subsys = "TESTD"
	}
	opts.Config = spConfig(t, cfgText)
	opts.Logger = logger
	d, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return sockTestDaemon{Daemon: d, logPath: logPath}
}

func (d sockTestDaemon) log(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(d.logPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// listen calls Listener with a loopback fallback, reporting whether the fallback ran.
func (d sockTestDaemon) listen(t *testing.T) bool {
	t.Helper()
	called := false
	ln, err := d.Listener(func() (net.Listener, error) {
		called = true
		return (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	})
	if err != nil {
		t.Fatalf("Listener: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return called
}

// sinfulSock is the sock parameter of a sinful string.
func sinfulSock(sinful string) string {
	_, query, _ := strings.Cut(strings.Trim(sinful, "<>"), "?")
	params, _ := url.ParseQuery(query)
	return params.Get("sock")
}

func generatedIDPattern(name string) *regexp.Regexp {
	return regexp.MustCompile(fmt.Sprintf(`^%s_%d_[0-9a-f]{4}$`, regexp.QuoteMeta(name), os.Getpid()))
}

// -sock names the endpoint exactly: not lower-cased, no pid or random tag, and the
// local name does not enter into it.
func TestSelfRegisterUsesSock(t *testing.T) {
	pool := newSockTestPool(t)
	d := newSockTestDaemon(t, pool.config, Options{Sock: "My-CCB.1", LocalName: "OTHER"})

	if d.listen(t) {
		t.Fatal("fell back to a standalone bind")
	}
	if got := d.SharedPortName(); got != "My-CCB.1" {
		t.Errorf("SharedPortName = %q, want %q", got, "My-CCB.1")
	}
	if _, err := os.Stat(filepath.Join(pool.socketDir, "My-CCB.1")); err != nil {
		t.Errorf("no socket named by -sock: %v", err)
	}
	if sinful, ok := d.AdvertisedSinful(); !ok || sinfulSock(sinful) != "My-CCB.1" {
		t.Errorf("AdvertisedSinful = %q, %v; want sock=My-CCB.1", sinful, ok)
	}
}

// Without -sock the endpoint is <lowercased local name>_<pid>_<rand>, or after the
// subsystem when there is no local name.
func TestSelfRegisterGeneratedID(t *testing.T) {
	for _, tc := range []struct {
		name, localName, want string
	}{
		{"local name", "My_Broker", "my_broker"},
		{"subsystem", "", "testd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newSockTestPool(t)
			d := newSockTestDaemon(t, pool.config, Options{LocalName: tc.localName})
			if d.listen(t) {
				t.Fatal("fell back to a standalone bind")
			}
			got := d.SharedPortName()
			if !generatedIDPattern(tc.want).MatchString(got) {
				t.Errorf("SharedPortName = %q, want %s", got, generatedIDPattern(tc.want))
			}
			if _, err := os.Stat(filepath.Join(pool.socketDir, got)); err != nil {
				t.Errorf("no socket named %q: %v", got, err)
			}
			if sinful, _ := d.AdvertisedSinful(); sinfulSock(sinful) != got {
				t.Errorf("AdvertisedSinful = %q, want sock=%s", sinful, got)
			}
		})
	}
}

// A socket already at the endpoint's name is replaced, whether or not something still
// listens on it: SharedPortEndpoint makes no check for a live holder.
func TestSelfRegisterReplacesExistingSocket(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			pool := newSockTestPool(t)
			if err := os.MkdirAll(pool.socketDir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(pool.socketDir, "ccb")
			old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			if live {
				defer func() { _ = old.Close() }()
			} else {
				old.SetUnlinkOnClose(false)
				_ = old.Close()
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}

			// Binding a socket where a file exists fails, so a bind without
			// a fallback means the old socket was removed. Its inode number
			// may be reused for the new one, so it is not compared.
			d := newSockTestDaemon(t, pool.config, Options{Sock: "ccb"})
			if d.listen(t) {
				t.Fatalf("fell back to a standalone bind; log:\n%s", d.log(t))
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(d.log(t), "removing pre-existing shared-port socket") {
				t.Errorf("no warning about the replaced socket; log:\n%s", d.log(t))
			}
		})
	}
}

// An id the shared_port server could not route to is refused, never altered.
func TestBadSharedPortIDRefused(t *testing.T) {
	bad := []string{".", "..", "a/b", "../ccb", "/abs", "sp ace", "caf\u00e9", "semi;colon"}
	for _, id := range bad {
		if err := checkSharedPortID(id); err == nil {
			t.Errorf("checkSharedPortID(%q) = nil, want an error", id)
		}
	}
	for _, id := range []string{"ccb", "My-CCB.1", "http_api_29_7856", "a..b"} {
		if err := checkSharedPortID(id); err != nil {
			t.Errorf("checkSharedPortID(%q) = %v, want nil", id, err)
		}
	}

	for _, tc := range []struct {
		name string
		opts Options
		// stray is where an unchecked id would have put a socket.
		stray func(pool sockTestPool) string
	}{
		{"-sock", Options{Sock: "../ccb"}, func(p sockTestPool) string { return filepath.Join(p.lock, "ccb") }},
		{"local name", Options{LocalName: "sub/dir"}, func(p sockTestPool) string { return filepath.Join(p.socketDir, "sub") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newSockTestPool(t)
			d := newSockTestDaemon(t, pool.config, tc.opts)
			if !d.listen(t) {
				t.Errorf("registered %q from an unroutable id", d.SharedPortName())
			}
			if _, err := os.Stat(tc.stray(pool)); !os.IsNotExist(err) {
				t.Errorf("something was made at %s: %v", tc.stray(pool), err)
			}
			if !strings.Contains(d.log(t), "is not a shared-port id") {
				t.Errorf("no error naming the refused id; log:\n%s", d.log(t))
			}
		})
	}
}

// A -sock nothing would use is not checked, as DaemonCore does not check it: a daemon
// with shared port off, or with an inherited endpoint, starts whatever -sock says.
func TestBadSockUnusedIsAccepted(t *testing.T) {
	const bad = "a;b"
	t.Run("shared port off", func(t *testing.T) {
		d := newSockTestDaemon(t, "USE_SHARED_PORT = false\n", Options{Sock: bad})
		if !d.listen(t) {
			t.Error("expected the standalone bind")
		}
	})
	t.Run("inherited endpoint", func(t *testing.T) {
		pool := newSockTestPool(t)
		d := newSockTestDaemon(t, pool.config, Options{Sock: bad})
		inheritEndpoint(t, "http_api_29_7856")
		if d.listen(t) {
			t.Fatal("fell back to a standalone bind")
		}
		if got := d.SharedPortName(); got != "http_api_29_7856" {
			t.Errorf("SharedPortName = %q, want the inherited http_api_29_7856", got)
		}
	})
}

// A socket directory this process cannot write means no shared port, as
// SharedPortEndpoint::UseSharedPort decides, and -sock then names nothing.
func TestSelfRegisterUnwritableSocketDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root is assumed able to write the socket directory")
	}
	for _, tc := range []struct {
		name   string
		create bool // make daemon_sock itself read-only, rather than LOCK with no daemon_sock
	}{
		{"read-only socket directory", true},
		{"missing socket directory, read-only parent", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newSockTestPool(t)
			ro := pool.lock
			if tc.create {
				ro = pool.socketDir
				if err := os.Mkdir(ro, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(ro, 0o500); err != nil { //nolint:gosec // G302: a directory, read-only for the test
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(ro, 0o700) }) //nolint:gosec // G302: a directory, writable again for cleanup

			d := newSockTestDaemon(t, pool.config, Options{Sock: "ccb"})
			if !d.listen(t) {
				t.Fatalf("registered %q in an unwritable directory", d.SharedPortName())
			}
			if d.SharedPortName() != "" {
				t.Errorf("SharedPortName = %q, want empty", d.SharedPortName())
			}
			log := d.log(t)
			if !strings.Contains(log, "cannot write to the DAEMON_SOCKET_DIR") {
				t.Errorf("no reason given for not using shared port; log:\n%s", log)
			}
			if !strings.Contains(log, "-sock is not used") {
				t.Errorf("no warning that -sock is not used; log:\n%s", log)
			}
		})
	}

	// A missing socket directory whose parent is writable is fine: it is created.
	pool := newSockTestPool(t)
	d := newSockTestDaemon(t, pool.config, Options{Sock: "ccb"})
	if fellBack := d.listen(t); fellBack || d.SharedPortName() != "ccb" {
		t.Errorf("fellBack=%v SharedPortName=%q; want the endpoint ccb", fellBack, d.SharedPortName())
	}
}

// -sock with shared port off is accepted and warned about, as nothing uses it.
func TestSockUnusedWithoutSharedPort(t *testing.T) {
	d := newSockTestDaemon(t, "USE_SHARED_PORT = false\n", Options{Sock: "ccb"})
	if !d.listen(t) {
		t.Fatal("expected the standalone bind")
	}
	if !strings.Contains(d.log(t), "-sock is not used") {
		t.Errorf("no warning that -sock is not used; log:\n%s", d.log(t))
	}

	// Without -sock there is nothing to warn about.
	d = newSockTestDaemon(t, "USE_SHARED_PORT = false\n", Options{})
	d.listen(t)
	if strings.Contains(d.log(t), "-sock is not used") {
		t.Errorf("warned about -sock that was not given; log:\n%s", d.log(t))
	}
}

// An endpoint inherited from condor_master keeps the name the master gave it; -sock and
// the local name do not rename it, and nothing is registered beside it.
func TestInheritedEndpointKeepsMasterName(t *testing.T) {
	pool := newSockTestPool(t)
	d := newSockTestDaemon(t, pool.config, Options{Sock: "ccb", LocalName: "BROKER"})

	inheritEndpoint(t, "http_api_29_7856")

	if d.listen(t) {
		t.Fatal("fell back to a standalone bind")
	}
	if !d.AdoptedInheritedListener() {
		t.Error("the inherited endpoint was not adopted")
	}
	if got := d.SharedPortName(); got != "http_api_29_7856" {
		t.Errorf("SharedPortName = %q, want the inherited http_api_29_7856", got)
	}
	if entries, _ := os.ReadDir(pool.socketDir); len(entries) != 0 {
		t.Errorf("registered an endpoint beside the inherited one: %v", entries)
	}
}

// inheritEndpoint sets CONDOR_INHERIT as condor_master does to hand a daemon a shared-port
// endpoint named name. Call it after New: New, seeing CONDOR_INHERIT, would point the
// test's stderr at the daemon log.
func inheritEndpoint(t *testing.T, name string) {
	t.Helper()
	uln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(shortTempDir(t), name), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = uln.Close() })
	f, err := uln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_INHERIT", fmt.Sprintf("29 <127.0.0.1:9618?sock=master_29_7856> 0 SharedPort:cookie/%s*%d*6*0 0", name, fd))
}
