package mcpserver

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
)

type fakeAuditRecorder struct {
	mu     sync.Mutex
	events []audit.AppEvent
}

func (f *fakeAuditRecorder) RecordApp(_ context.Context, e audit.AppEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *fakeAuditRecorder) all() []audit.AppEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audit.AppEvent(nil), f.events...)
}

func TestAuditNilRecorderIsSafe(_ *testing.T) {
	var s *Server
	s.recordApp(context.Background(), audit.NewAppEvent(audit.AppJobExec, "x"))
	s = &Server{}
	s.recordApp(context.Background(), audit.NewAppEvent(audit.AppJobExec, "x"))
	s.SetAuditRecorder(nil)
	s.recordApp(context.Background(), audit.NewAppEvent(audit.AppJobExec, "x"))
}

// An exec that never reaches the job is recorded too: who tried, which
// job, from where. The command is recorded by digest, never as text.
func TestAuditExecInJobRefused(t *testing.T) {
	s := newExecTestServer(t)
	rec := &fakeAuditRecorder{}
	s.SetAuditRecorder(rec)
	const command = "echo hunter2-secret"
	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice@example.org")
	ctx = WithClientAddr(ctx, "192.0.2.7")
	ctx = WithClientInfo(ctx, "claude-code")

	if _, err := s.toolExecInJob(ctx, map[string]interface{}{"job_id": "12.0", "command": command}); err == nil {
		t.Fatal("exec against a dead schedd succeeded")
	}
	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("%d events, want 1: %+v", len(events), events)
	}
	e := events[0]
	if e.Type != audit.AppJobExec || e.Outcome != audit.OutcomeDenied || e.Reason != "job_not_reachable" {
		t.Errorf("event = %+v", e)
	}
	if e.Actor != "alice@example.org" || e.Target != "alice" || e.Subject != "12.0" || e.Peer != "192.0.2.7" {
		t.Errorf("Actor/Target/Subject/Peer = %q/%q/%q/%q", e.Actor, e.Target, e.Subject, e.Peer)
	}
	if e.Details["CommandSHA256"] != commandDigest(command) || e.Details["CommandBytes"] != len(command) {
		t.Errorf("Details = %v", e.Details)
	}
	if line := audit.AppEventAd(e).String(); strings.Contains(line, "hunter2") {
		t.Errorf("the command's text is in the event: %s", line)
	}
}

// Argument errors are not execs, and record nothing.
func TestAuditExecInJobValidationRecordsNothing(t *testing.T) {
	s := newExecTestServer(t)
	rec := &fakeAuditRecorder{}
	s.SetAuditRecorder(rec)
	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice@example.org")
	_, _ = s.toolExecInJob(ctx, map[string]interface{}{"job_id": "12.0", "command": "  "})
	if n := len(rec.all()); n != 0 {
		t.Errorf("%d events for a call with no command", n)
	}
}

func TestAuditExecInJobSucceeded(t *testing.T) {
	s := newExecTestServer(t)
	rec := &fakeAuditRecorder{}
	s.SetAuditRecorder(rec)
	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice@example.org")
	s.auditExec(ctx, "12.0", "ls", audit.OutcomeSuccess, "", nil,
		&interactive.ExecResult{ExitCode: 3, Duration: 1500 * time.Millisecond, Stdout: "secret output"})
	events := rec.all()
	if len(events) != 1 {
		t.Fatalf("%d events", len(events))
	}
	e := events[0]
	if e.Outcome != audit.OutcomeSuccess || e.Details["ExitCode"] != 3 || e.Details["DurationMs"] != int64(1500) {
		t.Errorf("event = %+v", e)
	}
	if strings.Contains(audit.AppEventAd(e).String(), "secret output") {
		t.Error("the command's output is in the event")
	}
}
