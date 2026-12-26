package daemon

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/golang-htcondor/authz"
	"github.com/htcondor/golang-htcondor/config"
)

// stuckHandler is a serve func that reports its context's cause once it is
// cancelled and then ignores the cancellation until the test ends, so only
// the grace bound can end Serve.
func stuckHandler(t *testing.T, cause chan<- error) func(context.Context, net.Listener) error {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return func(ctx context.Context, _ net.Listener) error {
		<-ctx.Done()
		cause <- context.Cause(ctx)
		<-release
		return nil
	}
}

// newGraceDaemon builds a Daemon whose graceful wait is far longer than the
// test allows, so a test that ends in time shows the fast bound applied.
func newGraceDaemon(t *testing.T) *Daemon {
	t.Helper()
	t.Setenv("CONDOR_CONFIG", "/dev/null")
	d, err := New(Options{
		Subsys:            "TESTDAEMON",
		Config:            config.NewEmpty(),
		ShutdownGrace:     time.Minute,
		FastShutdownGrace: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// serveInBackground runs d.Serve with handler and returns its result channel.
func serveInBackground(t *testing.T, d *Daemon, handler func(context.Context, net.Listener) error) <-chan error {
	t.Helper()
	ln := newLocalListener(t)
	t.Cleanup(func() { _ = ln.Close() })
	served := make(chan error, 1)
	go func() { served <- d.Serve(context.Background(), ln, handler) }()
	return served
}

func expectServeReturns(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("Serve returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return within 5s, so the one-minute ShutdownGrace applied")
	}
}

func expectCause(t *testing.T, cause <-chan error, want error) {
	t.Helper()
	select {
	case got := <-cause:
		if !errors.Is(got, want) {
			t.Errorf("handler's context cause = %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler's context was not cancelled")
	}
}

func TestShutdownFast(t *testing.T) {
	d := newGraceDaemon(t)
	cause := make(chan error, 1)
	served := serveInBackground(t, d, stuckHandler(t, cause))

	d.ShutdownFast()
	expectCause(t, cause, ErrFastShutdown)
	expectServeReturns(t, served)
	d.ShutdownFast() // idempotent
}

func TestShutdownFastShortensAGracefulStop(t *testing.T) {
	d := newGraceDaemon(t)
	cause := make(chan error, 1)
	served := serveInBackground(t, d, stuckHandler(t, cause))

	d.Shutdown()
	expectCause(t, cause, context.Canceled)
	d.ShutdownFast()
	expectServeReturns(t, served)
}

func TestFastShutdownGraceDefaults(t *testing.T) {
	t.Setenv("CONDOR_CONFIG", "/dev/null")
	for _, tc := range []struct {
		name        string
		grace, fast time.Duration
		want        time.Duration
	}{
		{"default", 0, 0, 5 * time.Second},
		{"set", 0, 2 * time.Second, 2 * time.Second},
		{"never more than ShutdownGrace", time.Second, 10 * time.Second, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := New(Options{Subsys: "TESTDAEMON", Config: config.NewEmpty(),
				ShutdownGrace: tc.grace, FastShutdownGrace: tc.fast})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if d.fastGrace != tc.want {
				t.Errorf("fast grace = %s, want %s", d.fastGrace, tc.want)
			}
		})
	}
}

// TestDCOffFastStopsFast: DC_OFF_FAST asks for the fast stop, not the
// graceful one.
func TestDCOffFastStopsFast(t *testing.T) {
	as := startAuthzServer(t, nil, nil)
	as.run(as.as(authz.FamilyFQU), commands.DC_OFF_FAST)
	select {
	case <-as.d.fastCh:
	case <-time.After(5 * time.Second):
		t.Fatal("DC_OFF_FAST did not request a fast shutdown")
	}
	select {
	case <-as.d.shutdownCh:
		t.Error("DC_OFF_FAST requested a graceful shutdown")
	default:
	}
}
