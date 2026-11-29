package htcondor

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"

	"github.com/htcondor/golang-htcondor/tracehook"
)

// traceRecordingCollector is a CEDAR server that takes UPDATE_AD_GENERIC
// and records the trace context each command's handshake carried, as its
// TraceCommand hook saw it.
func traceRecordingCollector(t *testing.T) (string, func() []rpctrace.TraceContext) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // test-only loopback listener
	if err != nil {
		t.Fatal(err)
	}
	srv := cedarserver.New(&security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthFS},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityOptional,
		Integrity:      security.SecurityOptional,
		SessionCache:   security.NewSessionCache(),
	})
	var (
		mu  sync.Mutex
		got []rpctrace.TraceContext
	)
	srv.TraceCommand = func(ctx context.Context, cmd cedarserver.TracedCommand) (context.Context, func(cedarserver.TraceResult)) {
		mu.Lock()
		got = append(got, cmd.Trace)
		mu.Unlock()
		return ctx, nil
	}
	srv.Handle(int(commands.UPDATE_AD_GENERIC), func(ctx context.Context, c *cedarserver.Conn) error {
		_, err := message.NewMessageFromStream(c.Stream).GetClassAd(ctx)
		return err
	}, "ALLOW")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); _ = ln.Close() })
	return fmt.Sprintf("<%s>", ln.Addr().String()), func() []rpctrace.TraceContext {
		mu.Lock()
		defer mu.Unlock()
		return append([]rpctrace.TraceContext(nil), got...)
	}
}

func sampledTrace(b byte) rpctrace.TraceContext {
	t := rpctrace.TraceContext{Flags: 1}
	for i := range t.TraceID {
		t.TraceID[i] = b
	}
	for i := range t.SpanID {
		t.SpanID[i] = b
	}
	return t
}

// Collector.Advertise goes through the installed Command hook, so a
// forward's span gets the dial facts (route, resumed, bytes). A caller
// that sets SecurityConfig.TraceContext itself -- golang-collector does,
// on a copy of the config it hands to Advertise, to name the forward's
// parent -- keeps its own: the hook's TraceContext fills in only when the
// caller set none.
func TestAdvertiseGoesThroughTheCommandHook(t *testing.T) {
	addr, traces := traceRecordingCollector(t)
	hookTrace, callerTrace := sampledTrace(0x11), sampledTrace(0x22)
	var (
		mu      sync.Mutex
		cmds    []client.TracedCommand
		results []client.TraceResult
	)
	restore := tracehook.Set(&tracehook.Hooks{
		Command: func(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
			mu.Lock()
			cmds = append(cmds, cmd)
			mu.Unlock()
			return ctx, func(r client.TraceResult) {
				mu.Lock()
				results = append(results, r)
				mu.Unlock()
			}
		},
		TraceContext: func(context.Context) (rpctrace.TraceContext, bool) { return hookTrace, true },
	})
	defer restore()

	coll := NewCollector(addr).WithConfig(mustConfig(t, fsOnlyConfig))
	ad := classad.New()
	ad.InsertAttrString("MyType", "Generic")
	ad.InsertAttrString("Name", "trace-test")
	ad.InsertAttrString("MyAddress", addr)
	opts := &AdvertiseOptions{Command: commands.UPDATE_AD_GENERIC}

	// No trace context of the caller's: the hook's is sent.
	if err := coll.Advertise(daemonContext(t), ad, opts); err != nil {
		t.Fatalf("Advertise: %v", err)
	}

	// The caller's own, on the config it hands over: the caller's wins.
	sec, err := GetSecurityConfigOrDefault(daemonContext(t), coll.cfg, int(commands.UPDATE_AD_GENERIC), "CLIENT", addr)
	if err != nil {
		t.Fatal(err)
	}
	callerSec := *sec
	callerSec.TraceContext = func(context.Context) (rpctrace.TraceContext, bool) { return callerTrace, true }
	if err := coll.Advertise(WithSecurityConfig(daemonContext(t), &callerSec), ad, opts); err != nil {
		t.Fatalf("Advertise with the caller's trace context: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(cmds) != 2 || cmds[0].Command != int(commands.UPDATE_AD_GENERIC) || cmds[0].Address != addr {
		t.Fatalf("Command hook saw %+v, want two UPDATE_AD_GENERIC to %s", cmds, addr)
	}
	if len(results) != 2 {
		t.Fatalf("%d completions, want 2", len(results))
	}
	for i, r := range results {
		if r.Class != rpctrace.ErrorNone || r.Dial.Route != client.RouteDirect || r.Negotiation == nil || r.BytesSent == 0 {
			t.Errorf("advertise %d: result %+v, want a completed direct dial with a negotiation and bytes", i, r)
		}
	}
	// The collector records a command's trace context on its side of the
	// handshake, and an advertise is not acked, so the second one can still
	// be in flight on the server when Advertise has returned.
	var got []rpctrace.TraceContext
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got = traces(); len(got) >= 2 || time.Now().After(deadline) {
			break
		}
	}
	if len(got) != 2 || got[0] != hookTrace || got[1] != callerTrace {
		t.Errorf("the collector saw trace contexts %v, want the hook's %s then the caller's %s",
			got, hookTrace.TraceParent(), callerTrace.TraceParent())
	}
}
