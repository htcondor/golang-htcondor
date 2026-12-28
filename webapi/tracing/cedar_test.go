package tracing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/cedar/security"
	"github.com/htcondor/golang-htcondor/tracehook"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// recordSpans turns tracing on, installing golang-htcondor's hooks as
// Setup does, with a recording global provider that samples everything
// and redacts as Setup's does.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(NewRedactingProcessor(rec)))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	restore := SetEnabledForTest(true)
	t.Cleanup(func() {
		restore()
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return rec
}

// tokenSchedd is a fake schedd built on cedar's server package and the
// IDTOKEN it accepts.
func tokenSchedd(t *testing.T) (*fakeschedd.Schedd, string) {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "POOL")
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	f := fakeschedd.Start(t, keyFile, "test.domain")
	now := time.Now().Unix()
	tok, err := security.GenerateJWT(filepath.Dir(keyFile), filepath.Base(keyFile), "alice@test.domain", "test.domain", now, now+600, nil)
	if err != nil {
		t.Fatal(err)
	}
	return f, tok
}

func tokenConfig(tok string, command int) *security.SecurityConfig {
	return &security.SecurityConfig{
		AuthMethods:    []security.AuthMethod{security.AuthToken},
		Authentication: security.SecurityRequired,
		CryptoMethods:  []security.CryptoMethod{security.CryptoAES},
		Encryption:     security.SecurityRequired,
		Integrity:      security.SecurityRequired,
		Token:          tok,
		Command:        command,
		SessionCache:   security.NewSessionCache(),
	}
}

func attrValue(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func childrenNamed(spans []sdktrace.ReadOnlySpan, parent trace.SpanContext) map[string][]sdktrace.ReadOnlySpan {
	out := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range spans {
		if s.Parent().SpanID() == parent.SpanID() && s.SpanContext().TraceID() == parent.TraceID() {
			out[s.Name()] = append(out[s.Name()], s)
		}
	}
	return out
}

// A CEDAR command made through golang-htcondor under a recording span is a
// client span named for the command, with the daemon's address, how the
// session was set up, the bytes and the outcome, and the connection and
// handshake as children. Its trace context rides in the handshake and
// reaches the Go daemon's own trace hook, trusted, so the daemon's span
// for the command would be this span's child.
func TestCEDARCommandIsTracedAndItsContextReachesTheDaemon(t *testing.T) {
	f, tok := tokenSchedd(t)
	rec := recordSpans(t)

	ctx, root := otel.Tracer("test").Start(context.Background(), "POST /api/v1/jobs")
	cl, err := tracehook.ConnectAndAuthenticate(ctx, f.Addr(), tokenConfig(tok, commands.DC_NOP))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := cl.Close(); err != nil {
		t.Fatal(err)
	}
	root.End()

	spans := rec.Ended()
	cmds := childrenNamed(spans, root.SpanContext())["cedar.command DC_NOP"]
	if len(cmds) != 1 {
		t.Fatalf("%d cedar.command DC_NOP spans under the request, want 1 (spans: %v)", len(cmds), spanNames(spans))
	}
	cmd := cmds[0]
	if cmd.SpanKind() != trace.SpanKindClient {
		t.Errorf("span kind %v, want client", cmd.SpanKind())
	}
	_, portText, _ := strings.Cut(strings.Trim(f.Addr(), "<>"), ":")
	wantPort, _ := strconv.Atoi(portText)
	for key, want := range map[string]any{
		"rpc.system":            "cedar",
		"rpc.method":            "DC_NOP",
		"cedar.command":         int64(commands.DC_NOP),
		"server.address":        "127.0.0.1",
		"server.port":           int64(wantPort),
		"cedar.shared_port":     false,
		"cedar.route":           "direct",
		"cedar.outcome":         "ok",
		"cedar.auth.method":     string(security.AuthToken),
		"cedar.session.resumed": false,
		"cedar.encrypted":       true,
		"cedar.dial.attempts":   int64(1),

		"cedar.trace_context.sent": true,
	} {
		v, ok := attrValue(cmd, key)
		if !ok || v.AsInterface() != want {
			t.Errorf("%s = %v (present %v), want %v", key, v.AsInterface(), ok, want)
		}
	}
	for _, key := range []string{"cedar.bytes.sent", "cedar.bytes.received"} {
		if v, _ := attrValue(cmd, key); v.AsInt64() <= 0 {
			t.Errorf("%s = %d, want > 0", key, v.AsInt64())
		}
	}
	phases := childrenNamed(spans, cmd.SpanContext())
	if len(phases["cedar.dial"]) != 1 || len(phases["cedar.handshake"]) != 1 {
		t.Fatalf("children of the command: %v, want cedar.dial and cedar.handshake", phases)
	}
	dial, hs := phases["cedar.dial"][0], phases["cedar.handshake"][0]
	if dial.StartTime().Before(cmd.StartTime()) || hs.EndTime().After(cmd.EndTime()) || dial.EndTime().After(hs.StartTime()) {
		t.Errorf("phases out of place: command %v-%v, dial %v-%v, handshake %v-%v",
			cmd.StartTime(), cmd.EndTime(), dial.StartTime(), dial.EndTime(), hs.StartTime(), hs.EndTime())
	}

	// The daemon saw the command span's context, and trusted it: the
	// session authenticated and is encrypted.
	got := f.WaitServerTraces(1)
	if len(got) != 1 {
		t.Fatalf("the daemon traced %d commands, want 1", len(got))
	}
	sc := cmd.SpanContext()
	want := rpctrace.TraceContext{TraceID: sc.TraceID(), SpanID: sc.SpanID(), Flags: byte(sc.TraceFlags())}
	if got[0].Command != commands.DC_NOP || got[0].Trace != want || !got[0].Trusted {
		t.Errorf("the daemon saw %+v, want command %d with trace %s, trusted", got[0], commands.DC_NOP, want.TraceParent())
	}

	assertNoSecret(t, spans, tok)
}

// A command that cannot connect is a failed span with the coarse class of
// the failure and no error text.
func TestCEDARCommandFailureIsClassified(t *testing.T) {
	rec := recordSpans(t)
	ctx, root := otel.Tracer("test").Start(context.Background(), "request")
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// A host under the reserved .invalid TLD (RFC 6761): the lookup fails, so
	// the dial does.
	if _, err := tracehook.ConnectAndAuthenticate(dctx, "<nohost.invalid:9618>", tokenConfig("tok", commands.QMGMT_WRITE_CMD)); err == nil {
		t.Fatal("connected to a host that does not exist")
	}
	root.End()
	cmds := childrenNamed(rec.Ended(), root.SpanContext())["cedar.command QMGMT_WRITE_CMD"]
	if len(cmds) != 1 {
		t.Fatalf("%d command spans, want 1", len(cmds))
	}
	s := cmds[0]
	if s.Status().Code != codes.Error || s.Status().Description != "" {
		t.Errorf("status %+v, want an error with no description", s.Status())
	}
	if v, _ := attrValue(s, "cedar.outcome"); v.AsString() != "dial" {
		t.Errorf("cedar.outcome = %q, want dial", v.AsString())
	}
	if v, _ := attrValue(s, "error.type"); v.AsString() != "dial" {
		t.Errorf("error.type = %q, want dial", v.AsString())
	}
}

// A command made outside any recording span is not traced: a background
// poll does not become a trace of its own.
func TestCEDARCommandWithoutParentIsNotTraced(t *testing.T) {
	f, tok := tokenSchedd(t)
	rec := recordSpans(t)
	cl, err := tracehook.ConnectAndAuthenticate(context.Background(), f.Addr(), tokenConfig(tok, commands.DC_NOP))
	if err != nil {
		t.Fatal(err)
	}
	_ = cl.Close()
	if n := len(rec.Started()); n != 0 {
		t.Errorf("%d spans started with no parent, want 0", n)
	}
	if got := f.WaitServerTraces(1); len(got) != 1 || got[0].Trace.IsValid() {
		t.Errorf("the daemon saw %+v, want one command with no trace context", got)
	}
}

// HandshakeOnly ends the command's span when the handshake completes, for a
// pooled connection, and Close does not report it a second time.
func TestCEDARCommandHandshakeOnly(t *testing.T) {
	f, tok := tokenSchedd(t)
	rec := recordSpans(t)
	ctx, root := otel.Tracer("test").Start(context.Background(), "request")
	cl, cmdCtx, err := tracehook.Connect(ctx, &client.ClientConfig{Address: f.Addr(), Security: tokenConfig(tok, commands.DC_NOP)},
		tracehook.Options{HandshakeOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(rec.Ended()); n != 3 {
		t.Errorf("%d spans ended at the handshake, want 3 (command, dial, handshake): %v", n, spanNames(rec.Ended()))
	}
	if trace.SpanContextFromContext(cmdCtx).SpanID() == root.SpanContext().SpanID() {
		t.Error("Connect returned the caller's context, not the command's")
	}
	_ = cl.Close()
	_ = cl.Close()
	root.End()
	if n := len(childrenNamed(rec.Ended(), root.SpanContext())["cedar.command DC_NOP"]); n != 1 {
		t.Errorf("%d command spans, want 1", n)
	}
}

// The connection is placed where it ended, just before the handshake, so
// that a dial retried after a failed session resumption -- which cedar
// times for its last attempt only -- is not drawn at the command's start;
// and a command whose trace context was not sent says so.
func TestCEDARDialPlacedBeforeHandshake(t *testing.T) {
	rec := recordSpans(t)
	restore := tracehook.Set(&tracehook.Hooks{Command: traceCEDARCommand})
	defer restore()
	ctx, root := otel.Tracer("test").Start(context.Background(), "request")
	_, finish := traceCEDARCommand(ctx, client.TracedCommand{Command: commands.QMGMT_WRITE_CMD, Address: "<10.0.0.1:9618>"})
	hsStart := time.Now().Add(300 * time.Millisecond)
	finish(client.TraceResult{
		Dial: client.DialInfo{Route: client.RouteDirect, Duration: 20 * time.Millisecond, Attempts: 2},
		Negotiation: &security.SecurityNegotiation{
			NegotiatedAuth: security.AuthToken, HandshakeStart: hsStart, HandshakeDuration: 5 * time.Millisecond,
		},
	})
	root.End()
	cmd := childrenNamed(rec.Ended(), root.SpanContext())["cedar.command QMGMT_WRITE_CMD"][0]
	dial := childrenNamed(rec.Ended(), cmd.SpanContext())["cedar.dial"][0]
	if !dial.EndTime().Equal(hsStart) || dial.EndTime().Sub(dial.StartTime()) != 20*time.Millisecond {
		t.Errorf("cedar.dial %v-%v, want the 20ms ending at the handshake's start %v", dial.StartTime(), dial.EndTime(), hsStart)
	}
	if v, ok := attrValue(cmd, "cedar.trace_context.sent"); !ok || v.AsBool() {
		t.Errorf("cedar.trace_context.sent = %v (present %v), want false", v.AsBool(), ok)
	}
}

// Setup's shutdown and SetEnabledForTest(false) leave no hooks installed.
func TestHooksFollowEnabled(t *testing.T) {
	restore := SetEnabledForTest(true)
	if tracehook.Get() == nil {
		t.Error("tracing on, no hooks installed")
	}
	off := SetEnabledForTest(false)
	if tracehook.Get() != nil {
		t.Error("tracing off, hooks still installed")
	}
	off()
	restore()
}

func TestSinfulEndpoint(t *testing.T) {
	for _, tc := range []struct {
		addr   string
		host   string
		port   int
		shared bool
	}{
		{"<10.0.0.1:9618>", "10.0.0.1", 9618, false},
		{"<10.0.0.1:9618?addrs=10.0.0.1-9618&alias=ap40.example&sock=htcondordb_1_2>", "10.0.0.1", 9618, true},
		{"<[2001:db8::1]:9618?alias=x>", "2001:db8::1", 9618, false},
		{"ap40.example", "ap40.example", 0, false},
	} {
		host, port, shared := SinfulEndpoint(tc.addr)
		if host != tc.host || port != tc.port || shared != tc.shared {
			t.Errorf("SinfulEndpoint(%q) = %q, %d, %v; want %q, %d, %v", tc.addr, host, port, shared, tc.host, tc.port, tc.shared)
		}
	}
}

func TestCEDARCommandName(t *testing.T) {
	if got := CEDARCommandName(commands.QMGMT_WRITE_CMD); got != "QMGMT_WRITE_CMD" {
		t.Errorf("QMGMT_WRITE_CMD named %q", got)
	}
	if got := CEDARCommandName(424242); got != "424242" {
		t.Errorf("an unknown command named %q, want its number", got)
	}
}

func spanNames(spans []sdktrace.ReadOnlySpan) []string {
	out := make([]string, len(spans))
	for i, s := range spans {
		out[i] = s.Name()
	}
	return out
}

// assertNoSecret fails if any span's name, attributes, events or status
// carry any of secrets.
func assertNoSecret(t *testing.T, spans []sdktrace.ReadOnlySpan, secrets ...string) {
	t.Helper()
	check := func(where, text string) {
		for _, secret := range secrets {
			if secret != "" && strings.Contains(text, secret) {
				t.Errorf("%s carries %q", where, secret)
			}
		}
	}
	for _, s := range spans {
		check(s.Name()+" name", s.Name())
		check(s.Name()+" status", s.Status().Description)
		for _, kv := range s.Attributes() {
			check(s.Name()+" attribute "+string(kv.Key), kv.Value.String())
		}
		for _, e := range s.Events() {
			check(s.Name()+" event "+e.Name, e.Name)
			for _, kv := range e.Attributes {
				check(s.Name()+" event attribute "+string(kv.Key), kv.Value.String())
			}
		}
	}
}

// A file-transfer session records an event per file up to maxFileEvents,
// and counts the rest.
func TestTransferSessionBoundsItsEvents(t *testing.T) {
	rec := recordSpans(t)
	ctx, root := otel.Tracer("test").Start(context.Background(), "request")
	tt := tracehook.StartTransfer(ctx, tracehook.TransferSession{Direction: tracehook.Download, Jobs: 3, Protocol: "cedar"})
	if tt == nil {
		t.Fatal("no session started under a recording span")
	}
	const files = maxFileEvents + 8
	for range files {
		tt.File(10, time.Millisecond)
	}
	tt.End(nil)
	root.End()
	s := childrenNamed(rec.Ended(), root.SpanContext())["filetransfer.session"][0]
	if n := len(s.Events()); n != maxFileEvents {
		t.Errorf("%d events, want %d", n, maxFileEvents)
	}
	for key, want := range map[string]any{
		"filetransfer.files": int64(files), "filetransfer.bytes": int64(files * 10),
		"filetransfer.files.unrecorded": int64(files - maxFileEvents), "filetransfer.jobs": int64(3),
		"filetransfer.direction": "download",
	} {
		if v, _ := attrValue(s, key); v.AsInterface() != want {
			t.Errorf("%s = %v, want %v", key, v.AsInterface(), want)
		}
	}
}

// Queue operations and steps are spans under their parent, a batch with
// its counts and a failure with its class and no text; with no recording
// parent there is nothing.
func TestQueueOpAndStepSpans(t *testing.T) {
	rec := recordSpans(t)
	ctx, root := otel.Tracer("test").Start(context.Background(), "request")
	tracehook.StartQueueOp(ctx, tracehook.QueueOp{Op: "SetAttributes", Code: 10006}).
		End(tracehook.QueueOpResult{Attributes: 7, Bytes: 99})
	tracehook.StartQueueOp(ctx, tracehook.QueueOp{Op: "CommitTransaction", Code: 10007}).
		End(tracehook.QueueOpResult{Err: errSecret})
	tracehook.StartStep(ctx, "htcondor.submit.generate").End(tracehook.StepResult{Count: 4})
	tracehook.StartQueueOp(context.Background(), tracehook.QueueOp{Op: "NewProc"}).End(tracehook.QueueOpResult{})
	root.End()

	kids := childrenNamed(rec.Ended(), root.SpanContext())
	batch, commit, step := kids["qmgmt.SetAttributes"][0], kids["qmgmt.CommitTransaction"][0], kids["htcondor.submit.generate"][0]
	if v, _ := attrValue(batch, "qmgmt.attributes.count"); v.AsInt64() != 7 {
		t.Errorf("batch count %v", v.AsInterface())
	}
	if v, _ := attrValue(batch, "qmgmt.attributes.bytes"); v.AsInt64() != 99 {
		t.Errorf("batch bytes %v", v.AsInterface())
	}
	if _, ok := attrValue(commit, "qmgmt.attributes.count"); ok {
		t.Error("a commit carries an attribute count")
	}
	if commit.Status().Code != codes.Error || commit.Status().Description != "" {
		t.Errorf("failed commit status %+v", commit.Status())
	}
	if v, _ := attrValue(step, "htcondor.step.count"); v.AsInt64() != 4 {
		t.Errorf("step count %v", v.AsInterface())
	}
	if n := len(rec.Ended()); n != 4 {
		t.Errorf("%d spans, want 4: an operation with no recording parent was traced", n)
	}
	assertNoSecret(t, rec.Ended(), errSecret.Error())
}

var errSecret = errors.New("ErrorReason: s3cr3t attribute value")
