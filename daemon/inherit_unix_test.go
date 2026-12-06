//go:build unix

package daemon

import (
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
)

// TestResolveInheritedListener passes a real TCP listener's fd through a CONDOR_INHERIT
// inherit-list and asserts resolveInheritedListener adopts it as a working listener that
// accepts connections dialed to the original address.
func TestResolveInheritedListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test listener; context plumbing adds nothing here
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	// resolveInheritedListener takes ownership of the fd it is given and closes it, so it
	// gets a descriptor of its own, standing in for the inherited one. Handing it f's
	// would close that number twice: once there, and again whenever f is closed or
	// collected -- by which time the number may belong to the dialed socket or the
	// adopted listener, and the dial below waits forever.
	inherited, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_INHERIT", fmt.Sprintf("123 <sinful> 0 1 %d*5*0*0 0", inherited))

	logger, err := logging.New(&logging.Config{OutputPath: "stderr", SkipGlobalInstall: true})
	if err != nil {
		t.Fatal(err)
	}
	adopted := resolveInheritedListener(logger)
	if adopted == nil {
		t.Fatal("expected to adopt the inherited command socket")
	}
	defer func() { _ = adopted.Close() }()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := adopted.Accept()
		accepted <- c
	}()
	dc, err := net.Dial("tcp", ln.Addr().String()) //nolint:noctx // test dial to a local listener
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dc.Close() }()
	select {
	case c := <-accepted:
		if c == nil {
			t.Fatal("adopted listener Accept returned nil")
		}
		_ = c.Close()
	case <-time.After(3 * time.Second):
		t.Fatal("adopted listener did not accept a connection to the inherited socket")
	}
}
