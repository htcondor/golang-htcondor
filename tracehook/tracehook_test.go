package tracehook

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
)

type ctxKey struct{}

// refusingAddr is a loopback address nothing listens on.
func refusingAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestSetEmptyUninstalls(t *testing.T) {
	restore := Set(&Hooks{})
	defer restore()
	if Get() != nil {
		t.Error("Set(&Hooks{}) left hooks installed")
	}
	inner := Set(&Hooks{TraceContext: func(context.Context) (rpctrace.TraceContext, bool) { return rpctrace.TraceContext{}, false }})
	if Get() == nil {
		t.Error("Set with a field set installed nothing")
	}
	inner()
	if Get() != nil {
		t.Error("restore did not put the previous (no) hooks back")
	}
}

// With no hooks installed, the decision Connect makes before it dials
// costs nothing: one atomic load, no allocation.
func TestNoHooksAllocatesNothing(t *testing.T) {
	restore := Set(nil)
	defer restore()
	if n := testing.AllocsPerRun(1000, func() {
		if h := Get(); h != nil && h.Command != nil {
			t.Fatal("hooks installed")
		}
	}); n != 0 {
		t.Errorf("checking for hooks: %v allocations, want 0", n)
	}
}

// A traced command: the hook sees the command and address, its context is
// the one the handshake runs under and the one Connect hands back, the
// trace-context hook is installed on a COPY of the security config, and the
// completion is reported once with the outcome.
func TestConnectTracesThroughTheHooks(t *testing.T) {
	addr := refusingAddr(t)
	var (
		seen    client.TracedCommand
		results []client.TraceResult
	)
	restore := Set(&Hooks{
		Command: func(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
			seen = cmd
			return context.WithValue(ctx, ctxKey{}, "command"), func(r client.TraceResult) { results = append(results, r) }
		},
		TraceContext: func(context.Context) (rpctrace.TraceContext, bool) { return rpctrace.TraceContext{}, false },
	})
	defer restore()

	sec := &security.SecurityConfig{Command: 1112}
	cfg := &client.ClientConfig{Address: addr, Security: sec, Timeout: 2 * time.Second}
	_, cmdCtx, err := Connect(context.Background(), cfg, Options{})
	if err == nil {
		t.Fatal("connected to a closed port")
	}
	if seen.Command != 1112 || seen.Address != addr {
		t.Errorf("hook saw %+v, want command 1112 at %s", seen, addr)
	}
	if cmdCtx.Value(ctxKey{}) != "command" {
		t.Error("Connect did not return the context the Command hook made")
	}
	if len(results) != 1 || results[0].Class != rpctrace.ErrorDial {
		t.Errorf("completions %+v, want one ErrorDial", results)
	}
	if cfg.TraceCommand != nil || sec.TraceContext != nil {
		t.Error("Connect modified the caller's config")
	}
	// That the trace context reaches the handshake is checked against a
	// real cedar daemon in webapi/tracing.
}

// A config that already traces its own command is left to its owner.
func TestConnectLeavesAnOwnedTraceAlone(t *testing.T) {
	calls := 0
	restore := Set(&Hooks{Command: func(ctx context.Context, _ client.TracedCommand) (context.Context, func(client.TraceResult)) {
		calls++
		return ctx, nil
	}})
	defer restore()
	owned := 0
	cfg := &client.ClientConfig{Address: refusingAddr(t), Timeout: 2 * time.Second,
		TraceCommand: func(ctx context.Context, _ client.TracedCommand) (context.Context, func(client.TraceResult)) {
			owned++
			return ctx, nil
		}}
	_, _, _ = Connect(context.Background(), cfg, Options{})
	if calls != 0 || owned != 1 {
		t.Errorf("installed hook called %d times, the config's own %d; want 0 and 1", calls, owned)
	}
}

// A hook that declines (nil completion) leaves the command untraced, and
// Connect hands back the caller's context.
func TestConnectHookMayDecline(t *testing.T) {
	restore := Set(&Hooks{Command: func(context.Context, client.TracedCommand) (context.Context, func(client.TraceResult)) {
		return nil, nil
	}})
	defer restore()
	ctx := context.WithValue(context.Background(), ctxKey{}, "caller")
	_, got, err := Connect(ctx, &client.ClientConfig{Address: refusingAddr(t), Timeout: 2 * time.Second}, Options{})
	if err == nil {
		t.Fatal("connected to a closed port")
	}
	if got.Value(ctxKey{}) != "caller" {
		t.Error("a declining hook did not leave the caller's context")
	}
}

// report reports once, whichever caller comes first.
func TestHandshakeOnlyReportsOnce(t *testing.T) {
	n := 0
	ct := &commandTrace{
		hook: func(ctx context.Context, _ client.TracedCommand) (context.Context, func(client.TraceResult)) {
			return ctx, func(client.TraceResult) { n++ }
		},
		handshakeOnly: true,
	}
	_, finish := ct.start(context.Background(), client.TracedCommand{})
	ct.report(client.TraceResult{})
	finish(client.TraceResult{})
	finish(client.TraceResult{})
	if n != 1 {
		t.Errorf("completion called %d times, want 1", n)
	}
}
