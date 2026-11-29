// Package tracehook lets a program trace the CEDAR commands this module
// makes, without the module depending on a tracing library.
//
// The module is a library, so it carries no OpenTelemetry dependency. What it
// has instead are hooks: plain function values a program installs once, with
// Set, and every CEDAR command the module sends -- schedd queries, the job
// queue (QMGMT), file spooling, collector, credd, startd -- reports through
// them. The program owns the tracing library and turns hook calls into spans;
// the HTTP API server's adapter is webapi/tracing.
//
// With nothing installed a hook site costs one atomic load and a nil check,
// and allocates nothing.
//
// What reaches a hook is chosen so that a span built from it cannot leak:
// command numbers, daemon addresses, counts, sizes, durations and outcomes.
// No hook is handed a submit description, an attribute value, a constraint, a
// file name or path, or a credential.
package tracehook

import (
	"context"
	"sync/atomic"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
)

// Hooks is what a program installs to trace this module's CEDAR traffic. Any
// field may be nil, and that kind of event is then not reported.
//
// Every function must be safe for concurrent use and must not block: they run
// inline on the connection's goroutine.
type Hooks struct {
	// Command is installed as client.ClientConfig.TraceCommand on every
	// command this module sends. It is called before the connection is
	// made, and the function it returns is called once with what the command
	// did: when the connection or the handshake fails, or else when the
	// client is closed, so it covers the whole exchange.
	//
	// The context it returns is the one the dial and the handshake run
	// under, and the parent the module passes to the other hooks for work
	// done on that connection: return ctx with the command's span on it.
	// Returning ctx itself and a nil function declines to trace the command.
	Command func(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult))

	// TraceContext is installed as security.SecurityConfig.TraceContext on
	// the commands Command traces, so the trace context rides in the
	// security handshake and a Go daemon (htcondordb, a Go collector or CCB
	// broker) records its side of the command as a child of the command's
	// span. It is called with the context Command returned. A C++ daemon
	// ignores what it sends.
	TraceContext func(context.Context) (rpctrace.TraceContext, bool)

	// QueueOp is called for each job-queue (QMGMT) operation on a schedd
	// connection -- creating a cluster or a proc, a batch of attributes,
	// the commit -- with the context the connection's command is traced
	// under, and the function it returns with the outcome. Use it with
	// StartQueueOp.
	QueueOp func(ctx context.Context, op QueueOp) func(QueueOpResult)

	// Transfer is called when a file-transfer session starts -- spooling
	// a job's input, fetching its sandbox -- with the context its command
	// is traced under. Use it with StartTransfer.
	Transfer func(ctx context.Context, s TransferSession) TransferHooks

	// Step is called for a step of a caller's request that is not a CEDAR
	// command: parsing a submit description ("htcondor.submit.parse"),
	// generating its job ads ("htcondor.submit.generate"). Use it with
	// StartStep.
	Step func(ctx context.Context, name string) func(StepResult)
}

// empty reports whether h sets no hook.
func (h *Hooks) empty() bool {
	return h.Command == nil && h.TraceContext == nil && h.QueueOp == nil && h.Transfer == nil && h.Step == nil
}

var installed atomic.Pointer[Hooks]

// Set installs h as the process's hooks, replacing any installed before, and
// returns a function that puts the previous ones back. A nil h, or one with
// no field set, uninstalls them.
func Set(h *Hooks) (restore func()) {
	if h != nil && h.empty() {
		h = nil
	}
	prev := installed.Swap(h)
	return func() { installed.Store(prev) }
}

// Get returns the installed hooks, or nil when none are.
func Get() *Hooks { return installed.Load() }

// ConnectAndAuthenticate is client.ConnectAndAuthenticate with the installed
// hooks applied: it connects to address and runs the security handshake sec
// describes, and traces the command when a Command hook is installed.
func ConnectAndAuthenticate(ctx context.Context, address string, sec *security.SecurityConfig) (*client.HTCondorClient, error) {
	if h := installed.Load(); h == nil || h.Command == nil {
		return client.ConnectAndAuthenticate(ctx, address, sec)
	}
	cl, _, err := Connect(ctx, &client.ClientConfig{Address: address, Security: sec}, Options{})
	return cl, err
}

// Options changes how Connect traces a command.
type Options struct {
	// HandshakeOnly ends the command's trace when the handshake completes
	// rather than when the client is closed. A connection kept in a pool,
	// and reused for request after request, sets it: its span would
	// otherwise last as long as the connection and belong to whichever
	// request happened to open it.
	HandshakeOnly bool
}

// Connect is client.ConnectAndAuthenticateWithConfig with the installed hooks
// applied.
//
// It also returns the context the command is traced under: the one the
// Command hook returned, carrying the command's span, or ctx itself when the
// command is not traced. Work done on the connection passes it to the other
// hooks as their parent, so a queue operation's span sits under its
// command's. It is for that only; do I/O under ctx.
//
// A cfg that already sets TraceCommand is left as it is: its owner traces it.
// cfg itself is not modified.
func Connect(ctx context.Context, cfg *client.ClientConfig, opts Options) (*client.HTCondorClient, context.Context, error) {
	h := installed.Load()
	if h == nil || h.Command == nil || cfg.TraceCommand != nil {
		cl, err := client.ConnectAndAuthenticateWithConfig(ctx, cfg)
		return cl, ctx, err
	}
	ct := &commandTrace{hook: h.Command, parent: ctx, handshakeOnly: opts.HandshakeOnly}
	traced := *cfg
	traced.TraceCommand = ct.start
	if h.TraceContext != nil && cfg.Security != nil && cfg.Security.TraceContext == nil {
		// A copy: the caller's config may be shared, and this one is
		// for this connection alone. TraceContext plays no part in the
		// session cache's keys, so the copy resumes the same sessions.
		sec := *cfg.Security
		sec.TraceContext = h.TraceContext
		traced.Security = &sec
	}
	cl, err := client.ConnectAndAuthenticateWithConfig(ctx, &traced)
	if err == nil && opts.HandshakeOnly {
		ct.report(ResultOf(cl))
	}
	return cl, ct.parent, err
}

// commandTrace is one traced command: the Command hook it calls, and the
// context and completion that hook returned.
type commandTrace struct {
	hook          func(context.Context, client.TracedCommand) (context.Context, func(client.TraceResult))
	parent        context.Context
	handshakeOnly bool
	finish        func(client.TraceResult)
	reported      atomic.Bool
}

// start is installed as the connection's ClientConfig.TraceCommand.
func (c *commandTrace) start(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
	tctx, finish := c.hook(ctx, cmd)
	if tctx == nil {
		tctx = ctx
	}
	c.parent = tctx
	if finish == nil {
		return tctx, nil
	}
	if !c.handshakeOnly {
		return tctx, finish
	}
	c.finish = finish
	return tctx, c.report
}

// report calls the completion once, whichever of Connect (HandshakeOnly) and
// the client's Close comes first.
func (c *commandTrace) report(res client.TraceResult) {
	if c.finish == nil || !c.reported.CompareAndSwap(false, true) {
		return
	}
	c.finish(res)
}

// ResultOf is the client.TraceResult of a connected client as it stands: a
// command that has succeeded so far, how it was dialed, its security session
// and the bytes exchanged.
func ResultOf(cl *client.HTCondorClient) client.TraceResult {
	return client.TraceResult{
		Class:         rpctrace.ErrorNone,
		Dial:          cl.DialInfo(),
		Negotiation:   cl.GetSecurityNegotiation(),
		BytesSent:     cl.BytesSent(),
		BytesReceived: cl.BytesReceived(),
	}
}
