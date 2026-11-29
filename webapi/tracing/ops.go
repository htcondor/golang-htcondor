package tracing

import (
	"context"

	"github.com/htcondor/golang-htcondor/tracehook"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// maxFileEvents bounds the per-file events on one filetransfer.session
// span. A sandbox can hold thousands of files; past this many the span
// counts them (filetransfer.files.unrecorded) instead.
const maxFileEvents = 32

// traceQueueOp is the tracehook.Hooks.QueueOp adapter: a "qmgmt.<Op>" span
// under the job-queue command's span. A batch of attributes says how many
// it sent and their size, never which or what.
func traceQueueOp(ctx context.Context, op tracehook.QueueOp) func(tracehook.QueueOpResult) {
	_, span := startChild(ctx, "qmgmt."+op.Op, trace.SpanKindInternal)
	if span == nil {
		return nil
	}
	span.SetAttributes(
		attribute.String("qmgmt.op", op.Op),
		attribute.Int("qmgmt.op.code", op.Code),
	)
	return func(res tracehook.QueueOpResult) {
		if res.Attributes > 0 || op.Op == "SetAttributes" {
			span.SetAttributes(
				attribute.Int("qmgmt.attributes.count", res.Attributes),
				attribute.Int64("qmgmt.attributes.bytes", res.Bytes),
			)
		}
		SetError(span, res.Err)
		span.End()
	}
}

// traceTransfer is the tracehook.Hooks.Transfer adapter: a
// "filetransfer.session" span under the command's span, with an event per
// file -- its size and time, never its name -- for the first
// maxFileEvents files.
func traceTransfer(ctx context.Context, s tracehook.TransferSession) tracehook.TransferHooks {
	_, span := startChild(ctx, "filetransfer.session", trace.SpanKindInternal)
	if span == nil {
		return tracehook.TransferHooks{}
	}
	span.SetAttributes(
		attribute.String("filetransfer.direction", s.Direction.String()),
		attribute.Int("filetransfer.jobs", s.Jobs),
		attribute.String("filetransfer.protocol", s.Protocol),
	)
	// A session's files arrive one at a time on its connection's
	// goroutine, so the count needs no lock.
	recorded := 0
	return tracehook.TransferHooks{
		File: func(f tracehook.TransferFile) {
			if recorded >= maxFileEvents {
				return
			}
			recorded++
			span.AddEvent("filetransfer.file", trace.WithAttributes(
				attribute.Int64("filetransfer.file.bytes", f.Bytes),
				attribute.Float64("filetransfer.file.duration_ms", float64(f.Duration.Microseconds())/1000),
			))
		},
		End: func(res tracehook.TransferResult) {
			span.SetAttributes(
				attribute.Int("filetransfer.files", res.Files),
				attribute.Int64("filetransfer.bytes", res.Bytes),
			)
			if res.Files > recorded {
				span.SetAttributes(attribute.Int("filetransfer.files.unrecorded", res.Files-recorded))
			}
			SetError(span, res.Err)
			span.End()
		},
	}
}

// traceStep is the tracehook.Hooks.Step adapter: a span named for the
// step, with the count of what it produced.
func traceStep(ctx context.Context, name string) func(tracehook.StepResult) {
	_, span := startChild(ctx, name, trace.SpanKindInternal)
	if span == nil {
		return nil
	}
	return func(res tracehook.StepResult) {
		if res.Count > 0 {
			span.SetAttributes(attribute.Int("htcondor.step.count", res.Count))
		}
		SetError(span, res.Err)
		span.End()
	}
}
