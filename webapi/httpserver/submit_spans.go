package httpserver

import (
	"context"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Spans for a submission, under the HTTP server span:
//
//	submit.job (or submit.dag)        what the submission produced
//	  submit.decode                   reading the request body
//	  submit.inspect                  the advisory checks of the submit file
//	  submit.policy                   the site's submit policy
//	  submit.connector_inputs         rewriting connector references
//	  submit.credentials              the credential bootstrap
//	  submit.idempotency              the Idempotency-Key check
//	  submit.defaults                 the access point's request defaults
//	  submit.remote                   the submission itself, over which
//	    htcondor.submit.parse         golang-htcondor's hooks record the
//	    cedar.command QMGMT_WRITE_CMD parse, the queue transaction and its
//	      qmgmt.NewCluster ...        operations, and any spool
//	  submit.connector_spool          spooling connector-only inputs
//	  submit.respond                  writing the response
//
// They carry counts and sizes, never the submit file, an attribute's
// value or a file name: a submit file can hold anything its author wrote,
// and spans are exported to wherever traces go.

// submitSummary is what a submission produced, recorded on its submit.job
// or submit.dag span.
type submitSummary struct {
	clusters int
	procs    int
	// inputJobs is the jobs that take spooled input; spooledJobs those
	// whose input this request spooled itself.
	inputJobs   int
	spooledJobs int
	warnings    int
	err         error
}

// noteProcs records the jobs a submission created, when span is recording.
func (s *submitSummary) noteProcs(span trace.Span, procAds []*classad.ClassAd) {
	s.clusters = 1
	s.procs = len(procAds)
	if !span.IsRecording() {
		return
	}
	for _, ad := range procAds {
		if len(htcondor.SpoolInputAllowSet(ad)) > 0 {
			s.inputJobs++
		}
	}
}

// end records the summary on span and ends it.
func (s *submitSummary) end(span trace.Span) {
	if span.IsRecording() {
		span.SetAttributes(
			attribute.Int("htcondor.submit.clusters", s.clusters),
			attribute.Int("htcondor.submit.procs", s.procs),
			attribute.Int("htcondor.submit.input_jobs", s.inputJobs),
			attribute.Int("htcondor.submit.spooled_jobs", s.spooledJobs),
			attribute.Bool("htcondor.submit.spooled", s.spooledJobs > 0),
			attribute.Int("htcondor.submit.warnings", s.warnings),
		)
		tracing.SetError(span, s.err)
	}
	span.End()
}

// endStep records a submission step's error, if any, and ends its span.
func endStep(span trace.Span, err error) {
	tracing.SetError(span, err)
	span.End()
}

// endStepCount is endStep with a count of what the step produced, as key.
func endStepCount(span trace.Span, key string, n int, err error) {
	if span.IsRecording() {
		span.SetAttributes(attribute.Int(key, n))
	}
	endStep(span, err)
}

// withSpanOf returns ctx carrying parent's span in place of whatever span
// it carries: for a context built under a step's span whose values are
// wanted after the step has ended.
func withSpanOf(ctx, parent context.Context) context.Context {
	if !tracing.Enabled() {
		return ctx
	}
	return trace.ContextWithSpan(ctx, trace.SpanFromContext(parent))
}
