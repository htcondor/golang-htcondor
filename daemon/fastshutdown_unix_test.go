//go:build unix

package daemon

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"
)

// These send SIGQUIT to the test process. Were Serve not handling it, Go's
// runtime would print every goroutine and exit the test binary with status 2.

func TestSIGQUITStopsFast(t *testing.T) {
	d := newGraceDaemon(t)
	cause := make(chan error, 1)
	entered := make(chan struct{})
	handler := stuckHandler(t, cause)
	served := serveInBackground(t, d, func(ctx context.Context, ln net.Listener) error {
		close(entered) // Serve registers for its signals before starting handlers
		return handler(ctx, ln)
	})

	<-entered
	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	expectCause(t, cause, ErrFastShutdown)
	expectServeReturns(t, served)
}

func TestSIGQUITShortensAGracefulStop(t *testing.T) {
	d := newGraceDaemon(t)
	cause := make(chan error, 1)
	served := serveInBackground(t, d, stuckHandler(t, cause))

	d.Shutdown()
	expectCause(t, cause, context.Canceled)
	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	expectServeReturns(t, served)
}
