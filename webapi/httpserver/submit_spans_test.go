package httpserver

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/golang-htcondor/qmgmt"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// tracedSubmitFile is a submit file whose values must not reach a span:
// the executable's path, an argument, and a custom attribute's value.
const tracedSubmitFile = "executable = /opt/s3cr3t-tool/run\n" +
	"arguments = s3cr3t-arg-value\n" +
	"transfer_executable = false\n" +
	"+ProjectCodename = \"s3cr3t-attr-value\"\n" +
	"queue 2\n"

// postSubmitTraced posts submitFile to /api/v1/jobs as alice behind the
// tracing middleware, as the server wires it when tracing is on.
func postSubmitTraced(t *testing.T, f *twoOwnerFixture, submitFile string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	body, err := json.Marshal(JobSubmitRequest{SubmitFile: submitFile})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/jobs", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	f.bearer(t, "alice")(req)
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	w := httptest.NewRecorder()
	f.s.withTracing(f.s.Handler).ServeHTTP(w, req)
	return w, token
}

// A traced submit is broken down step by step: the handler's steps under
// submit.job, and under submit.remote the parse, the job-queue command
// with each queue operation as its child, and the empty spool that
// releases jobs with no input, with its file-transfer session. Nothing a
// span carries is from the submit file, an attribute's value or the
// caller's credential.
//
//nolint:gocyclo // one trace, many facts about it
func TestSubmitIsTracedStepByStep(t *testing.T) {
	f := twoOwnerScheddServer(t)
	rec := installSpanRecorder(t, true)

	w, token := postSubmitTraced(t, f, tracedSubmitFile)
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: status %d: %s", w.Code, w.Body.String())
	}
	var resp JobSubmitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.JobIDs) != 2 {
		t.Fatalf("response %s (%v), want two jobs", w.Body.String(), err)
	}

	st := spanTree{spans: rec.Ended()}
	var root sdktrace.ReadOnlySpan
	for _, s := range st.spans {
		if s.Name() == "POST /api/v1/jobs" {
			root = s
		}
	}
	if root == nil {
		t.Fatalf("no server span; spans: %v", spanNamesOf(st.spans))
	}
	job := st.one(t, root, "submit.job")
	for key, want := range map[string]int64{
		"htcondor.submit.clusters":     1,
		"htcondor.submit.procs":        2,
		"htcondor.submit.input_jobs":   0,
		"htcondor.submit.spooled_jobs": 0,
	} {
		if got := attrOf(job, key); got.AsInt64() != want {
			t.Errorf("submit.job %s = %v, want %d", key, got.AsInterface(), want)
		}
	}
	if v := attrOf(job, "htcondor.submit.warnings"); v.AsInt64() < 1 {
		// /opt/... with transfer_executable = false draws the advisory
		// about an executable that must already be on the execute node.
		t.Errorf("submit.job htcondor.submit.warnings = %v, want the advisory counted", v.AsInterface())
	}
	for _, step := range []string{"submit.decode", "submit.inspect", "submit.output_binding", "submit.policy",
		"submit.connector_inputs", "submit.credentials", "submit.idempotency", "submit.defaults",
		"submit.connector_spool", "submit.respond"} {
		st.one(t, job, step)
	}
	if got := attrOf(st.one(t, job, "submit.decode"), "htcondor.submit.bytes").AsInt64(); got != int64(len(tracedSubmitFile)) {
		t.Errorf("submit.decode htcondor.submit.bytes = %d, want %d", got, len(tracedSubmitFile))
	}

	schedd := st.one(t, job, "submit.remote")
	if got := attrOf(schedd, "htcondor.submit.procs").AsInt64(); got != 2 {
		t.Errorf("submit.remote htcondor.submit.procs = %d, want 2", got)
	}
	// Parsing counts nothing, so it says nothing rather than 0.
	if v := attrOf(st.one(t, schedd, "htcondor.submit.parse"), "htcondor.step.count"); v.Type() != attribute.INVALID {
		t.Errorf("htcondor.submit.parse carries a count: %v", v.AsInterface())
	}
	if got := attrOf(st.one(t, schedd, "htcondor.submit.generate"), "htcondor.step.count").AsInt64(); got != 2 {
		t.Errorf("htcondor.submit.generate count = %d, want 2", got)
	}

	queue := st.one(t, schedd, "cedar.command QMGMT_WRITE_CMD")
	if queue.SpanKind() != trace.SpanKindClient || attrOf(queue, "cedar.command").AsInt64() != commands.QMGMT_WRITE_CMD ||
		attrOf(queue, "cedar.outcome").AsString() != "ok" || attrOf(queue, "cedar.auth.method").AsString() != "TOKEN" {
		t.Errorf("job-queue command: kind %v, attributes %v", queue.SpanKind(), queue.Attributes())
	}
	ops := st.children(queue)
	for op, n := range map[string]int{
		"cedar.dial": 1, "cedar.handshake": 1,
		"qmgmt.GetCapabilities": 1, "qmgmt.SetEffectiveOwner": 1, "qmgmt.NewCluster": 1,
		"qmgmt.NewProc": 2, "qmgmt.SetAttributes": 3, "qmgmt.CommitTransaction": 1,
	} {
		if len(ops[op]) != n {
			t.Errorf("%d %s spans under the job-queue command, want %d (children: %v)", len(ops[op]), op, n, childNames(ops))
		}
	}
	if len(ops["qmgmt.AbortTransaction"]) != 0 {
		t.Error("a committed submission was aborted")
	}
	// The batches: the cluster ad, then each proc's own attributes.
	submitted := f.schedd.SubmittedJobs()
	sentAttrs := 0
	for _, j := range submitted {
		sentAttrs += len(j.Attrs)
	}
	tracedAttrs := int64(0)
	for _, b := range ops["qmgmt.SetAttributes"] {
		if attrOf(b, "qmgmt.op.code").AsInt64() != qmgmt.OpSetAttribute {
			t.Errorf("SetAttributes qmgmt.op.code = %v", attrOf(b, "qmgmt.op.code").AsInterface())
		}
		if attrOf(b, "qmgmt.attributes.bytes").AsInt64() <= 0 {
			t.Errorf("SetAttributes qmgmt.attributes.bytes = %v", attrOf(b, "qmgmt.attributes.bytes").AsInterface())
		}
		tracedAttrs += attrOf(b, "qmgmt.attributes.count").AsInt64()
	}
	if tracedAttrs != int64(sentAttrs) || sentAttrs == 0 {
		t.Errorf("the batches counted %d attributes; the schedd received %d", tracedAttrs, sentAttrs)
	}
	// Every queue operation ran inside its command's span.
	for _, list := range ops {
		for _, op := range list {
			if op.StartTime().Before(queue.StartTime()) || op.EndTime().After(queue.EndTime()) {
				t.Errorf("%s runs outside the command span", op.Name())
			}
		}
	}

	// No input, so the jobs were released by an empty spool: one
	// session for both jobs, moving nothing.
	spool := st.one(t, schedd, "cedar.command SPOOL_JOB_FILES_WITH_PERMS")
	session := st.one(t, spool, "filetransfer.session")
	for key, want := range map[string]any{
		"filetransfer.direction": "upload", "filetransfer.jobs": int64(2), "filetransfer.protocol": "cedar",
		"filetransfer.files": int64(0), "filetransfer.bytes": int64(0),
	} {
		if got := attrOf(session, key).AsInterface(); got != want {
			t.Errorf("filetransfer.session %s = %v, want %v", key, got, want)
		}
	}
	if spools := f.schedd.Spools(); len(spools) != 1 || spools[0].Jobs != 2 {
		t.Errorf("the schedd saw spools %+v, want one of two jobs", spools)
	}

	// The schedd really did receive the values the spans must not carry.
	sawValue := false
	for _, j := range submitted {
		if strings.Contains(j.Attrs["ProjectCodename"], "s3cr3t-attr-value") {
			sawValue = true
		}
	}
	if !sawValue {
		t.Fatalf("the schedd never received the custom attribute; submitted %+v", submitted)
	}
	forbidden := []string{tracedSubmitFile, "s3cr3t", "/opt/", "ProjectCodename", token, "alice"}
	for _, j := range submitted {
		for _, v := range j.Attrs {
			if len(v) > 3 && v != "true" && v != "false" && v != "undefined" {
				forbidden = append(forbidden, v)
			}
		}
	}
	assertSpansCarryNone(t, st.spans, forbidden...)

	// Every hook span is in the request's trace.
	for _, s := range st.spans {
		if s.SpanContext().TraceID() != root.SpanContext().TraceID() {
			t.Errorf("%s is in another trace", s.Name())
		}
	}
}

// A submission whose jobs wait for input counts them: input the caller
// still has to upload is not spooled by the submit itself.
func TestSubmitCountsJobsAwaitingInput(t *testing.T) {
	f := twoOwnerScheddServer(t)
	rec := installSpanRecorder(t, true)
	w, _ := postSubmitTraced(t, f, "executable = run.sh\ntransfer_input_files = in.txt\nqueue 2\n")
	if w.Code != http.StatusCreated {
		t.Fatalf("submit: status %d: %s", w.Code, w.Body.String())
	}
	var job sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "submit.job" {
			job = s
		}
	}
	if job == nil {
		t.Fatal("no submit.job span")
	}
	if got := attrOf(job, "htcondor.submit.input_jobs").AsInt64(); got != 2 {
		t.Errorf("htcondor.submit.input_jobs = %d, want 2", got)
	}
	if attrOf(job, "htcondor.submit.spooled").AsBool() {
		t.Error("htcondor.submit.spooled is true; nothing was spooled")
	}
	// Nothing to release, so no spool command ran.
	for _, s := range rec.Ended() {
		if s.Name() == "cedar.command SPOOL_JOB_FILES_WITH_PERMS" {
			t.Error("a submission awaiting input spooled")
		}
	}
}

// A file-transfer session that moves files records one event per file,
// with its size and time and no name, up to the bound.
func TestSandboxDownloadIsTracedAsASession(t *testing.T) {
	f := twoOwnerScheddServer(t)
	rec := installSpanRecorder(t, true)
	sizes := []int64{5, 11, 0}
	var files []fakeschedd.SandboxFile
	for i, n := range sizes {
		files = append(files, fakeschedd.SandboxFile{
			Name: []string{"s3cr3t-a.txt", "s3cr3t-b.txt", "s3cr3t-c.txt"}[i],
			Size: n,
			Open: func() io.ReadCloser { return io.NopCloser(bytes.NewReader(make([]byte, n))) },
		})
	}
	f.schedd.AddSandbox(1, 0, files...)

	w := getTraced(t, f, "/api/v1/jobs/1.0/output", f.bearer(t, "alice"))
	if w.Code != http.StatusOK {
		t.Fatalf("GET output: status %d: %s", w.Code, w.Body.String())
	}
	var root sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.SpanKind() == trace.SpanKindServer {
			root = s
		}
	}
	if root == nil {
		t.Fatalf("no server span: %v", spanNamesOf(rec.Ended()))
	}

	st := spanTree{spans: rec.Ended()}
	cmd := st.one(t, root, "cedar.command TRANSFER_DATA_WITH_PERMS")
	session := st.one(t, cmd, "filetransfer.session")
	var total int64
	for _, n := range sizes {
		total += n
	}
	for key, want := range map[string]any{
		"filetransfer.direction": "download", "filetransfer.jobs": int64(1),
		"filetransfer.files": int64(len(sizes)), "filetransfer.bytes": total,
	} {
		if got := attrOf(session, key).AsInterface(); got != want {
			t.Errorf("filetransfer.session %s = %v, want %v", key, got, want)
		}
	}
	events := session.Events()
	if len(events) != len(sizes) {
		t.Fatalf("%d file events, want %d", len(events), len(sizes))
	}
	for i, e := range events {
		if e.Name != "filetransfer.file" {
			t.Errorf("event %d named %q", i, e.Name)
		}
		var bytesSeen bool
		for _, kv := range e.Attributes {
			if kv.Key == "filetransfer.file.bytes" {
				bytesSeen = kv.Value.AsInt64() == sizes[i]
			}
		}
		if !bytesSeen {
			t.Errorf("event %d: attributes %v, want filetransfer.file.bytes = %d", i, e.Attributes, sizes[i])
		}
	}
	assertSpansCarryNone(t, st.spans, "s3cr3t", ".txt")
}

// Spooling input is one upload session under its command, with an event
// per file carrying its size and no name.
func TestSpoolUploadIsTracedAsASession(t *testing.T) {
	f := twoOwnerScheddServer(t)
	rec := installSpanRecorder(t, true)

	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, "/api/v1/jobs/1.0/input", nil)
	f.bearer(t, "alice")(req)
	ctx, err := f.s.createAuthenticatedContext(req)
	if err != nil {
		t.Fatal(err)
	}
	ad := classad.New()
	ad.InsertAttr("ClusterId", 1)
	ad.InsertAttr("ProcId", 0)
	ad.InsertAttrString("Cmd", "s3cr3t-run.sh")
	ad.InsertAttrString("TransferInput", "s3cr3t-in.txt")

	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	contents := map[string]string{"s3cr3t-run.sh": "#!/bin/sh\necho\n", "s3cr3t-in.txt": "input bytes"}
	for name, body := range contents {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()

	ctx, request := otel.Tracer("test").Start(ctx, "request")
	if err := f.s.scheddFor(ctx).SpoolJobFilesFromTar(ctx, []*classad.ClassAd{ad}, &tarBuf); err != nil {
		t.Fatalf("SpoolJobFilesFromTar: %v", err)
	}
	request.End()

	st := spanTree{spans: rec.Ended()}
	var root sdktrace.ReadOnlySpan
	for _, s := range st.spans {
		if s.SpanContext().SpanID() == request.SpanContext().SpanID() {
			root = s
		}
	}
	session := st.one(t, st.one(t, root, "cedar.command SPOOL_JOB_FILES_WITH_PERMS"), "filetransfer.session")
	var total int64
	for _, body := range contents {
		total += int64(len(body))
	}
	for key, want := range map[string]any{
		"filetransfer.direction": "upload", "filetransfer.jobs": int64(1),
		"filetransfer.files": int64(len(contents)), "filetransfer.bytes": total,
	} {
		if got := attrOf(session, key).AsInterface(); got != want {
			t.Errorf("filetransfer.session %s = %v, want %v", key, got, want)
		}
	}
	if n := len(session.Events()); n != len(contents) {
		t.Errorf("%d file events, want %d", n, len(contents))
	}
	if spools := f.schedd.Spools(); len(spools) != 1 || len(spools[0].Files) != len(contents) {
		t.Errorf("the schedd saw spools %+v, want one of %d files", spools, len(contents))
	}
	assertSpansCarryNone(t, st.spans, "s3cr3t", "input bytes")
}

// With tracing off the submission's span helpers allocate nothing.
func TestSubmitSpansOffAllocateNothing(t *testing.T) {
	restore := tracing.SetEnabledForTest(false)
	defer restore()
	ctx := context.Background()
	if n := testing.AllocsPerRun(100, func() {
		sctx, span := startSpan(ctx, "submit.job")
		var sum submitSummary
		sum.noteProcs(span, nil)
		_, step := startSpan(sctx, "submit.policy")
		endStepCount(step, "htcondor.submit.procs", 2, nil)
		_ = withSpanOf(sctx, ctx)
		sum.end(span)
	}); n != 0 {
		t.Errorf("submit spans with tracing off: %v allocations, want 0", n)
	}
}

func spanNamesOf(spans []sdktrace.ReadOnlySpan) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name())
	}
	return out
}

func childNames(m map[string][]sdktrace.ReadOnlySpan) map[string]int {
	out := map[string]int{}
	for k, v := range m {
		out[k] = len(v)
	}
	return out
}

// assertSpansCarryNone fails if any span's name, status, attributes or
// events carry any of forbidden.
func assertSpansCarryNone(t *testing.T, spans []sdktrace.ReadOnlySpan, forbidden ...string) {
	t.Helper()
	check := func(where, text string) {
		for _, f := range forbidden {
			if f != "" && strings.Contains(text, f) {
				t.Errorf("%s carries %q", where, f)
			}
		}
	}
	for _, s := range spans {
		check("span name", s.Name())
		check(s.Name()+" status", s.Status().Description)
		for _, kv := range s.Attributes() {
			check(s.Name()+" "+string(kv.Key), kv.Value.String())
		}
		for _, e := range s.Events() {
			check(s.Name()+" event", e.Name)
			for _, kv := range e.Attributes {
				check(s.Name()+" event "+string(kv.Key), kv.Value.String())
			}
		}
		for _, l := range s.Links() {
			for _, kv := range l.Attributes {
				check(s.Name()+" link "+string(kv.Key), kv.Value.String())
			}
		}
	}
}
