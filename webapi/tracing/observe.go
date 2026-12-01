package tracing

import (
	"context"
	"sync/atomic"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// CommandObserver is told about every CEDAR command golang-htcondor sends,
// whether or not tracing is on. ctx is the command's: while tracing is on
// it carries the command's "cedar.command" span. It must not block and
// must be safe for concurrent use; it runs inline on the connection's
// goroutine, before the connection is made.
type CommandObserver func(ctx context.Context, cmd client.TracedCommand)

var observer atomic.Pointer[CommandObserver]

// SetCommandObserver installs fn as the process's command observer,
// replacing any installed before, and returns a function that puts the
// previous one back. nil removes it.
//
// golang-htcondor has one set of hooks, which Setup owns while tracing is
// on. The observer rides in them: with tracing on it is called after the
// command's span has started, and with tracing off a Command hook that
// does nothing else is installed for it.
func SetCommandObserver(fn CommandObserver) (restore func()) {
	var p *CommandObserver
	if fn != nil {
		p = &fn
	}
	prev := observer.Swap(p)
	installHooks()
	return func() {
		observer.Store(prev)
		installHooks()
	}
}

// installHooks puts the hooks the current state calls for on
// golang-htcondor: the tracing adapters while tracing is on, the observer
// alone while it is off and one is set, and none otherwise.
func installHooks() {
	switch {
	case Enabled():
		tracehook.Set(HTCondorHooks())
	case observer.Load() != nil:
		tracehook.Set(&tracehook.Hooks{Command: observeCommand})
	default:
		tracehook.Set(nil)
	}
}

// observeCommand is the Command hook while tracing is off: it tells the
// observer and declines to trace.
func observeCommand(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
	notifyObserver(ctx, cmd)
	return ctx, nil
}

// traceAndObserveCommand is the Command hook while tracing is on.
func traceAndObserveCommand(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
	ctx, finish := traceCEDARCommand(ctx, cmd)
	notifyObserver(ctx, cmd)
	return ctx, finish
}

func notifyObserver(ctx context.Context, cmd client.TracedCommand) {
	if p := observer.Load(); p != nil {
		(*p)(ctx, cmd)
	}
}
