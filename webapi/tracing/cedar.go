package tracing

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/cedar/client"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/rpctrace"
	"github.com/htcondor/golang-htcondor/tracehook"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

// htcondorScope names the spans made from golang-htcondor's hooks: the
// library is what they instrument.
const htcondorScope = "github.com/htcondor/golang-htcondor/tracehook"

// HTCondorHooks is the adapter from golang-htcondor's tracehook to spans,
// which Setup installs while tracing is on.
//
// A CEDAR command becomes a client span named "cedar.command <NAME>", with a
// cedar.dial and a cedar.handshake child for the connection and the
// security handshake, and the trace context rides in the handshake so a Go
// daemon records its side as the command's child. Under a job-queue
// command each queue operation is a "qmgmt.<Op>" span, and under a spool
// or sandbox command the file transfer is a "filetransfer.session" span.
// The library's other steps -- parsing a submit description, generating
// its job ads -- are spans named for the step.
//
// A hook records only under a span that is recording: a command made
// outside any traced request -- a background poll -- is not made into a
// trace of its own, and a command under an unsampled request costs one
// check.
func HTCondorHooks() *tracehook.Hooks {
	return &tracehook.Hooks{
		Command:      traceAndObserveCommand,
		TraceContext: CEDARTraceContext,
		QueueOp:      traceQueueOp,
		Transfer:     traceTransfer,
		Step:         traceStep,
	}
}

// CEDARTraceContext is the tracehook.Hooks.TraceContext adapter: the span
// context ctx carries, as cedar sends it. cedar sends it only when it is
// valid and sampled. The two types share a layout; this copies arrays and
// allocates nothing.
func CEDARTraceContext(ctx context.Context) (rpctrace.TraceContext, bool) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return rpctrace.TraceContext{}, false
	}
	return rpctrace.TraceContext{
		TraceID: sc.TraceID(),
		SpanID:  sc.SpanID(),
		Flags:   byte(sc.TraceFlags()),
	}, true
}

// startChild starts a span named name under ctx's span when that span is
// recording, and otherwise returns ctx and nil: hook spans are never roots.
func startChild(ctx context.Context, name string, kind trace.SpanKind) (context.Context, trace.Span) {
	if !Enabled() || !trace.SpanFromContext(ctx).IsRecording() {
		return ctx, nil
	}
	return otel.GetTracerProvider().Tracer(htcondorScope).Start(ctx, name, trace.WithSpanKind(kind))
}

// traceCEDARCommand is the tracehook.Hooks.Command adapter.
//
// The span carries the daemon's address and port and the command number,
// never anything the command sends: an ad can name private attributes and
// their values.
func traceCEDARCommand(ctx context.Context, cmd client.TracedCommand) (context.Context, func(client.TraceResult)) {
	name := CEDARCommandName(cmd.Command)
	ctx, span := startChild(ctx, "cedar.command "+name, trace.SpanKindClient)
	if span == nil {
		return ctx, nil
	}
	start := time.Now()
	host, port, sharedPort := SinfulEndpoint(cmd.Address)
	attrs := []attribute.KeyValue{
		attribute.String("rpc.system", "cedar"),
		attribute.String("rpc.method", name),
		attribute.Int("cedar.command", cmd.Command),
		attribute.String("server.address", host),
		attribute.Bool("cedar.shared_port", sharedPort),
	}
	if port > 0 {
		attrs = append(attrs, attribute.Int("server.port", port))
	}
	span.SetAttributes(attrs...)
	return ctx, func(res client.TraceResult) { endCEDARCommand(ctx, span, start, res) }
}

// endCEDARCommand records what a traced command did and ends its span.
// The dial and the handshake are recorded after the fact as child spans,
// placed with the times cedar measured.
func endCEDARCommand(ctx context.Context, span trace.Span, start time.Time, res client.TraceResult) {
	neg := res.Negotiation
	attrs := []attribute.KeyValue{
		attribute.String("cedar.route", res.Dial.Route.String()),
		attribute.String("cedar.outcome", res.Class.String()),
		attribute.Int64("cedar.bytes.sent", clampInt64(res.BytesSent)),
		attribute.Int64("cedar.bytes.received", clampInt64(res.BytesReceived)),
	}
	if res.Dial.Attempts > 0 {
		attrs = append(attrs, attribute.Int("cedar.dial.attempts", res.Dial.Attempts))
	}
	if neg != nil {
		attrs = append(attrs,
			attribute.Bool("cedar.session.resumed", neg.SessionResumed),
			attribute.String("cedar.auth.method", string(neg.NegotiatedAuth)),
			attribute.Bool("cedar.encrypted", neg.Encryption),
			attribute.Bool("cedar.trace_context.sent", neg.Trace.IsValid()),
		)
	}
	span.SetAttributes(attrs...)

	// The connection: it ends where the handshake begins, which also
	// places it right when a failed session resumption made Connect run
	// twice; with no handshake, it began when the command did.
	if d := res.Dial.Duration; d > 0 {
		end := start.Add(d)
		if neg != nil && !neg.HandshakeStart.IsZero() {
			end = neg.HandshakeStart
		}
		dialAttrs := []attribute.KeyValue{attribute.String("cedar.route", res.Dial.Route.String())}
		if res.Dial.Route == client.RouteCCB {
			dialAttrs = append(dialAttrs,
				attribute.String("cedar.ccb.mode", res.Dial.CCB.Mode.String()),
				attribute.Int("cedar.ccb.brokers_tried", res.Dial.CCB.BrokersTried),
			)
		}
		recordSpan(ctx, "cedar.dial", end.Add(-d), end, dialAttrs...)
	}
	if neg != nil && !neg.HandshakeStart.IsZero() {
		recordSpan(ctx, "cedar.handshake", neg.HandshakeStart, neg.HandshakeStart.Add(neg.HandshakeDuration),
			attribute.Bool("cedar.session.resumed", neg.SessionResumed),
			attribute.String("cedar.auth.method", string(neg.NegotiatedAuth)),
		)
	}

	if res.Class != rpctrace.ErrorNone {
		span.SetAttributes(semconv.ErrorTypeKey.String(res.Class.String()))
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

// recordSpan records a finished internal span under ctx's span, from start
// to end.
func recordSpan(ctx context.Context, name string, start, end time.Time, attrs ...attribute.KeyValue) {
	_, s := otel.GetTracerProvider().Tracer(htcondorScope).Start(ctx, name,
		trace.WithTimestamp(start), trace.WithSpanKind(trace.SpanKindInternal), trace.WithAttributes(attrs...))
	s.End(trace.WithTimestamp(end))
}

func clampInt64(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}

// SinfulEndpoint is the host and port a sinful string connects to, and
// whether it names a shared-port endpoint behind them. port is 0 when the
// address has none that parses. The rest of the sinful -- aliases, private
// network names, CCB contacts -- is dropped.
func SinfulEndpoint(addr string) (host string, port int, sharedPort bool) {
	s := strings.TrimPrefix(strings.TrimSpace(addr), "<")
	s = strings.TrimSuffix(s, ">")
	if i := strings.IndexByte(s, '?'); i >= 0 {
		sharedPort = strings.Contains(s[i+1:], "sock=")
		s = s[:i]
	}
	h, p, err := net.SplitHostPort(s)
	if err != nil {
		return s, 0, sharedPort
	}
	port, _ = strconv.Atoi(p)
	return h, port, sharedPort
}

// cedarCommandNames are the commands this server sends, by the names
// condor_commands.h gives them, for span names. A span name must come from
// a small set, so a command not listed here is named by its number.
var cedarCommandNames = map[int]string{
	commands.QMGMT_READ_CMD:             "QMGMT_READ_CMD",
	commands.QMGMT_WRITE_CMD:            "QMGMT_WRITE_CMD",
	commands.QUERY_JOB_ADS:              "QUERY_JOB_ADS",
	commands.QUERY_JOB_ADS_WITH_AUTH:    "QUERY_JOB_ADS_WITH_AUTH",
	commands.QUERY_SCHEDD_HISTORY:       "QUERY_SCHEDD_HISTORY",
	commands.ACT_ON_JOBS:                "ACT_ON_JOBS",
	commands.SPOOL_JOB_FILES:            "SPOOL_JOB_FILES",
	commands.SPOOL_JOB_FILES_WITH_PERMS: "SPOOL_JOB_FILES_WITH_PERMS",
	commands.TRANSFER_DATA:              "TRANSFER_DATA",
	commands.TRANSFER_DATA_WITH_PERMS:   "TRANSFER_DATA_WITH_PERMS",
	commands.RESCHEDULE:                 "RESCHEDULE",
	commands.GET_JOB_CONNECT_INFO:       "GET_JOB_CONNECT_INFO",
	commands.QUERY_USERREC_ADS:          "QUERY_USERREC_ADS",
	commands.EDIT_USERREC:               "EDIT_USERREC",
	commands.QUERY_STARTD_ADS:           "QUERY_STARTD_ADS",
	commands.QUERY_STARTD_PVT_ADS:       "QUERY_STARTD_PVT_ADS",
	commands.QUERY_SCHEDD_ADS:           "QUERY_SCHEDD_ADS",
	commands.QUERY_MASTER_ADS:           "QUERY_MASTER_ADS",
	commands.QUERY_COLLECTOR_ADS:        "QUERY_COLLECTOR_ADS",
	commands.QUERY_NEGOTIATOR_ADS:       "QUERY_NEGOTIATOR_ADS",
	commands.QUERY_SUBMITTOR_ADS:        "QUERY_SUBMITTOR_ADS",
	commands.QUERY_ACCOUNTING_ADS:       "QUERY_ACCOUNTING_ADS",
	commands.QUERY_GENERIC_ADS:          "QUERY_GENERIC_ADS",
	commands.QUERY_ANY_ADS:              "QUERY_ANY_ADS",
	commands.QUERY_MULTIPLE_ADS:         "QUERY_MULTIPLE_ADS",
	commands.UPDATE_AD_GENERIC:          "UPDATE_AD_GENERIC",
	commands.CONFIG_VAL:                 "CONFIG_VAL",
	commands.DC_CONFIG_VAL:              "DC_CONFIG_VAL",
	commands.DC_NOP:                     "DC_NOP",
	commands.DC_NOP_READ:                "DC_NOP_READ",
	commands.DC_NOP_WRITE:               "DC_NOP_WRITE",
	commands.DC_SEC_QUERY:               "DC_SEC_QUERY",
	commands.DC_QUERY_INSTANCE:          "DC_QUERY_INSTANCE",
	commands.ALIVE:                      "ALIVE",
	commands.CREDD_STORE_CRED:           "CREDD_STORE_CRED",
	commands.CREDD_GET_CRED:             "CREDD_GET_CRED",
	commands.CREDD_QUERY_CRED:           "CREDD_QUERY_CRED",
	commands.CREDD_REMOVE_CRED:          "CREDD_REMOVE_CRED",
	commands.CREDD_CHECK_CREDS:          "CREDD_CHECK_CREDS",
	commands.CREDD_GET_TOKEN:            "CREDD_GET_TOKEN",
	commands.STORE_CRED:                 "STORE_CRED",
	74000:                               "HTCONDORDB_SESSION",
	74005:                               "HTCONDORDB_SYNC_STATUS",
}

// CEDARCommandName is the name a span gives command: its condor_commands.h
// name when it is one this server sends, otherwise its number.
func CEDARCommandName(command int) string {
	if name, ok := cedarCommandNames[command]; ok {
		return name
	}
	return strconv.Itoa(command)
}
