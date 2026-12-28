package tracehook

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

type ctxKey struct{}

// refuseDial fails every dial before it connects, so a test of a dial
// failure depends on no port of the machine running it.
func refuseDial(string, string, syscall.RawConn) error {
	return errors.New("dial refused by the test")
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
	addr := testnet.HangUpAddr(t)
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
	cfg := &client.ClientConfig{Address: addr, Security: sec, Timeout: 2 * time.Second, DialControl: refuseDial}
	_, cmdCtx, err := Connect(context.Background(), cfg, Options{})
	if err == nil {
		t.Fatal("connected although the dial was refused")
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
	cfg := &client.ClientConfig{Address: testnet.HangUpAddr(t), Timeout: 2 * time.Second, DialControl: refuseDial,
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
	_, got, err := Connect(ctx, &client.ClientConfig{Address: testnet.HangUpAddr(t), Timeout: 2 * time.Second, DialControl: refuseDial}, Options{})
	if err == nil {
		t.Fatal("connected although the dial was refused")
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

// With nothing installed, every hook site costs a load and a nil check and
// allocates nothing; with hooks installed but no traced parent, the same.
func TestOpHookSitesAllocateNothingUntraced(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, parent context.Context) {
		t.Helper()
		if n := testing.AllocsPerRun(1000, func() {
			StartQueueOp(parent, QueueOp{Op: "NewProc", Code: 10003}).End(QueueOpResult{Attributes: 2, Bytes: 9})
			tt := StartTransfer(parent, TransferSession{Direction: Upload, Jobs: 1, Protocol: "cedar"})
			tt.File(10, time.Millisecond)
			tt.End(nil)
		}); n != 0 {
			t.Errorf("%v allocations, want 0", n)
		}
	}
	restore := Set(nil)
	t.Run("no hooks", func(t *testing.T) { run(t, ctx) })
	if n := testing.AllocsPerRun(1000, func() { StartStep(ctx, "htcondor.submit.parse").End(StepResult{}) }); n != 0 {
		t.Errorf("StartStep with no hooks: %v allocations, want 0", n)
	}
	restore()

	// A connection that is not traced has no parent, and its hooks are
	// not called at all: there is nothing to hang a span on.
	called := 0
	restore = Set(&Hooks{
		QueueOp: func(context.Context, QueueOp) func(QueueOpResult) {
			called++
			return func(QueueOpResult) {}
		},
		Transfer: func(context.Context, TransferSession) TransferHooks {
			called++
			return TransferHooks{End: func(TransferResult) {}}
		},
	})
	defer restore()
	t.Run("hooks, no traced connection", func(t *testing.T) { run(t, nil) })
	if called != 0 {
		t.Errorf("hooks called %d times with no parent, want 0", called)
	}
}

// The hooks are handed what was asked, and a session reports the totals of
// the files it recorded, once.
func TestOpHooksReport(t *testing.T) {
	var (
		ops     []QueueOp
		results []QueueOpResult
		files   []TransferFile
		ended   []TransferResult
		steps   []string
	)
	restore := Set(&Hooks{
		QueueOp: func(_ context.Context, op QueueOp) func(QueueOpResult) {
			ops = append(ops, op)
			return func(r QueueOpResult) { results = append(results, r) }
		},
		Transfer: func(_ context.Context, s TransferSession) TransferHooks {
			if s.Direction != Download || s.Jobs != 2 {
				t.Errorf("session %+v", s)
			}
			return TransferHooks{
				File: func(f TransferFile) { files = append(files, f) },
				End:  func(r TransferResult) { ended = append(ended, r) },
			}
		},
		Step: func(_ context.Context, name string) func(StepResult) {
			steps = append(steps, name)
			return func(StepResult) {}
		},
	})
	defer restore()
	ctx := context.Background()
	StartQueueOp(ctx, QueueOp{Op: "SetAttributes", Code: 10006}).End(QueueOpResult{Attributes: 3, Bytes: 40})
	tt := StartTransfer(ctx, TransferSession{Direction: Download, Jobs: 2})
	tt.File(5, time.Second)
	tt.File(7, time.Second)
	tt.End(nil)
	StartStep(ctx, "htcondor.submit.parse").End(StepResult{})
	if len(ops) != 1 || ops[0].Op != "SetAttributes" || len(results) != 1 || results[0].Attributes != 3 || results[0].Bytes != 40 {
		t.Errorf("queue op %+v -> %+v", ops, results)
	}
	if len(files) != 2 || files[1].Bytes != 7 || len(ended) != 1 || ended[0].Files != 2 || ended[0].Bytes != 12 {
		t.Errorf("files %+v, end %+v", files, ended)
	}
	if len(steps) != 1 || steps[0] != "htcondor.submit.parse" {
		t.Errorf("steps %v", steps)
	}
	if Direction(0).String() != "unknown" || Upload.String() != "upload" {
		t.Error("Direction names")
	}
}

// A Transfer hook that declines (no functions) leaves no trace to feed.
func TestTransferHookMayDecline(t *testing.T) {
	restore := Set(&Hooks{Transfer: func(context.Context, TransferSession) TransferHooks { return TransferHooks{} }})
	defer restore()
	if tt := StartTransfer(context.Background(), TransferSession{}); tt != nil {
		t.Error("a declined session returned a trace")
	}
}
