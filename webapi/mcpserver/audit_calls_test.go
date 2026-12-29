package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func (f *fakeAuditRecorder) ofType(typ string) []audit.AppEvent {
	var out []audit.AppEvent
	for _, e := range f.all() {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func (f *fakeAuditRecorder) one(t *testing.T, typ string) audit.AppEvent {
	t.Helper()
	got := f.ofType(typ)
	if len(got) != 1 {
		t.Fatalf("%d %s events, want 1: %+v", len(got), typ, f.all())
	}
	return got[0]
}

func auditMCPServer(t *testing.T) (*Server, *fakeAuditRecorder) {
	t.Helper()
	s, err := NewServer(Config{ScheddName: "test", ScheddAddr: testnet.HangUpAddr(t), Logger: testLogger(t)})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	rec := &fakeAuditRecorder{}
	s.SetAuditRecorder(rec)
	return s, rec
}

// callerContext is what the HTTP transport puts on a request.
func callerContext(ctx context.Context) context.Context {
	ctx = htcondor.WithAuthenticatedUser(ctx, "alice@example.org")
	ctx = WithClientAddr(ctx, "192.0.2.7")
	return WithAuditCaller(ctx, AuditCaller{Auth: "oauth", ClientID: "claude-ai"})
}

func checkCaller(t *testing.T, e audit.AppEvent, transport string) {
	t.Helper()
	if e.Actor != "alice@example.org" || e.Peer != "192.0.2.7" {
		t.Errorf("%s: Actor/Peer = %q/%q", e.Type, e.Actor, e.Peer)
	}
	if e.Details["Auth"] != "oauth" || e.Details["ClientID"] != "claude-ai" || e.Details["Transport"] != transport {
		t.Errorf("%s: Details = %v", e.Type, e.Details)
	}
}

func auditRPC(method string, id int, params any) *MCPMessage {
	raw, _ := json.Marshal(params)
	return &MCPMessage{JSONRPC: "2.0", ID: id, Method: method, Params: raw}
}

func TestAuditMCPInitializeBuiltin(t *testing.T) {
	s, rec := auditMCPServer(t)
	s.HandleMessage(callerContext(context.Background()), auditRPC("initialize", 1, map[string]any{
		"protocolVersion": "2025-06-18",
		"clientInfo":      map[string]any{"name": "Claude Code", "version": "2.1.0"},
	}))
	e := rec.one(t, audit.AppMCPInitialize)
	checkCaller(t, e, transportBuiltin)
	want := map[string]any{
		"ClientName": "claude-code", "ClientVersion": "2.1.0",
		"ClientProtocolVersion": "2025-06-18", "ProtocolVersion": builtinProtocolVersion,
	}
	for k, v := range want {
		if e.Details[k] != v {
			t.Errorf("Details[%s] = %v, want %v", k, e.Details[k], v)
		}
	}
	if e.Outcome != audit.OutcomeSuccess {
		t.Errorf("Outcome = %q", e.Outcome)
	}
}

// A tool call records the tool, its outcome, the argument names, and the
// values of identifier arguments only.
func TestAuditMCPToolCallBuiltin(t *testing.T) {
	s, rec := auditMCPServer(t)
	const secret = "hunter2-submit-secret"
	s.HandleMessage(callerContext(context.Background()), auditRPC("tools/call", 1, map[string]any{
		"name": "get_version",
		"arguments": map[string]any{
			"job_id":      "12.0",
			"submit_file": "environment = TOKEN=" + secret,
			"constraint":  `Owner == "` + secret + `"`,
			"job_ids":     []any{"1.0", 2.0},
		},
	}))
	e := rec.one(t, audit.AppMCPToolCall)
	checkCaller(t, e, transportBuiltin)
	if e.Outcome != audit.OutcomeSuccess || e.Details["Tool"] != "get_version" || e.Details["IsError"] != false {
		t.Errorf("event = %+v", e)
	}
	if e.Subject != "12.0" {
		t.Errorf("Subject = %q", e.Subject)
	}
	if got, _ := e.Details["Args"].([]string); strings.Join(got, ",") != "constraint,job_id,job_ids,submit_file" {
		t.Errorf("Args = %v", e.Details["Args"])
	}
	values, _ := e.Details["ArgValues"].(map[string]any)
	if values["job_id"] != "12.0" || len(values) != 2 {
		t.Errorf("ArgValues = %v", values)
	}
	if ids, _ := values["job_ids"].([]any); len(ids) != 2 || ids[1] != int64(2) {
		t.Errorf("job_ids = %v", values["job_ids"])
	}
	if line := audit.AppEventAd(e).String(); strings.Contains(line, secret) {
		t.Errorf("an argument value outside the allowlist is in the event: %s", line)
	}
	if _, ok := e.Details["DurationMs"]; !ok {
		t.Error("no DurationMs")
	}
}

// A tool that fails comes back as an isError result, recorded as a
// failure; a tool that does not exist is its own reason.
func TestAuditMCPToolCallFailures(t *testing.T) {
	s, rec := auditMCPServer(t)
	ctx := callerContext(context.Background())
	resp := s.HandleMessage(ctx, auditRPC("tools/call", 1, map[string]any{
		"name": "query_jobs", "arguments": map[string]any{"constraint": "true"},
	}))
	if m, ok := resp.Result.(map[string]interface{}); !ok || m["isError"] != true {
		t.Fatalf("query_jobs against no schedd did not fail: %+v", resp)
	}
	s.HandleMessage(ctx, auditRPC("tools/call", 2, map[string]any{"name": "no_such_tool"}))

	events := rec.ofType(audit.AppMCPToolCall)
	if len(events) != 2 {
		t.Fatalf("%d events: %+v", len(events), events)
	}
	if e := events[0]; e.Outcome != audit.OutcomeFailure || e.Reason != "tool_error" || e.Details["IsError"] != true || e.Details["TraceID"] == nil {
		t.Errorf("failed tool event = %+v", e)
	}
	if e := events[1]; e.Outcome != audit.OutcomeFailure || e.Reason != "unknown_tool" || e.Details["Tool"] != "no_such_tool" {
		t.Errorf("unknown tool event = %+v", e)
	}
}

// The SDK transport answers initialize itself; both its initialize and
// its tool calls are recorded, with what the HTTP layer put on the
// request's context.
func TestAuditMCPSDKTransport(t *testing.T) {
	s, rec := auditMCPServer(t)
	inner := s.SDKHTTPHandler(verifierFor([]string{"mcp:read"}))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(callerContext(r.Context())))
	}))
	defer ts.Close()

	sdkPost(t, ts, map[string]interface{}{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]interface{}{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]interface{}{},
			"clientInfo":      map[string]interface{}{"name": "codex", "version": "0.9"},
		},
	})
	sdkPost(t, ts, map[string]interface{}{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]interface{}{"name": "get_version", "arguments": map[string]interface{}{"schedd": "ap1"}},
	})

	e := rec.one(t, audit.AppMCPInitialize)
	checkCaller(t, e, transportSDK)
	if e.Details["ClientName"] != "codex" || e.Details["ProtocolVersion"] == nil {
		t.Errorf("initialize Details = %v", e.Details)
	}
	e = rec.one(t, audit.AppMCPToolCall)
	checkCaller(t, e, transportSDK)
	if e.Details["Tool"] != "get_version" || e.Outcome != audit.OutcomeSuccess {
		t.Errorf("tool event = %+v", e)
	}
	if values, _ := e.Details["ArgValues"].(map[string]any); values["schedd"] != "ap1" {
		t.Errorf("ArgValues = %v", e.Details["ArgValues"])
	}
	for _, e := range rec.all() {
		if strings.Contains(audit.AppEventAd(e).String(), "test-token") {
			t.Errorf("%s carries the bearer token", e.Type)
		}
	}
}

// No recorder: the call is dispatched without the audit wrapper.
func TestAuditMCPToolCallWithoutRecorder(t *testing.T) {
	s, _ := auditMCPServer(t)
	s.SetAuditRecorder(nil)
	resp := s.HandleMessage(context.Background(), auditRPC("tools/call", 1, map[string]any{"name": "get_version"}))
	if resp.Error != nil {
		t.Fatalf("get_version: %+v", resp.Error)
	}
}

// A call a transport refused before dispatch is recorded as denied.
func TestAuditMCPRefusedToolCall(t *testing.T) {
	s, rec := auditMCPServer(t)
	params, _ := json.Marshal(map[string]any{"name": "submit_job", "arguments": map[string]any{"submit_file": "x"}})
	s.AuditRefusedToolCall(callerContext(context.Background()), params)
	e := rec.one(t, audit.AppMCPToolCall)
	checkCaller(t, e, transportBuiltin)
	if e.Outcome != audit.OutcomeDenied || e.Reason != "refused" || e.Details["Tool"] != "submit_job" {
		t.Errorf("event = %+v", e)
	}
	var nilServer *Server
	nilServer.AuditRefusedToolCall(context.Background(), params)
}

// The caller chooses argument names, so the event bounds their number and
// length.
func TestAuditMCPToolCallArgNamesBounded(t *testing.T) {
	s, rec := auditMCPServer(t)
	// All a: it sorts first, so it is among the names kept.
	args := map[string]any{strings.Repeat("a", 10000): 1}
	for i := range 2 * maxAuditArgNames {
		args[fmt.Sprintf("arg%03d", i)] = i
	}
	s.HandleMessage(callerContext(context.Background()), auditRPC("tools/call", 1, map[string]any{
		"name": "get_version", "arguments": args,
	}))
	names, _ := rec.one(t, audit.AppMCPToolCall).Details["Args"].([]string)
	if len(names) != maxAuditArgNames {
		t.Errorf("%d names recorded, want %d", len(names), maxAuditArgNames)
	}
	for _, n := range names {
		if len(n) > maxAuditArgName {
			t.Errorf("a %d-byte name was recorded", len(n))
		}
	}
}
