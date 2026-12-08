package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
)

// Application events for the daemon's audit journal. See the audit
// package for the types.

// SetAuditRecorder installs the recorder for this server's application
// events. nil records nothing.
func (s *Server) SetAuditRecorder(r audit.AppRecorder) {
	if r == nil {
		s.auditRec.Store(nil)
		return
	}
	s.auditRec.Store(&r)
}

// recordApp records an application event, when a recorder is installed.
func (s *Server) recordApp(ctx context.Context, e audit.AppEvent) {
	if s == nil {
		return
	}
	p := s.auditRec.Load()
	if p == nil {
		return
	}
	(*p).RecordApp(ctx, e)
}

// clientAddrKey carries the calling client's address for one request.
type clientAddrKey struct{}

// WithClientAddr records the calling client's address on the context, for
// audit events. Set by the HTTP transport, which resolves it.
func WithClientAddr(ctx context.Context, addr string) context.Context {
	if addr == "" {
		return ctx
	}
	return context.WithValue(ctx, clientAddrKey{}, addr)
}

// ClientAddrFromContext returns the calling client's address, or "".
func ClientAddrFromContext(ctx context.Context) string {
	addr, _ := ctx.Value(clientAddrKey{}).(string)
	return addr
}

// commandDigest is the hex SHA-256 of a command. An exec event carries
// the digest and the length, not the text, which may hold a secret.
func commandDigest(command string) string {
	sum := sha256.Sum256([]byte(command))
	return hex.EncodeToString(sum[:])
}

// AuditCaller is how an MCP caller authenticated, for its audit events:
// Auth is "oauth" or "htcondor_token", ClientID the OAuth2 client.
type AuditCaller struct {
	Auth     string
	ClientID string
}

type auditCallerKey struct{}

// WithAuditCaller records how the caller authenticated. Set by the HTTP
// transport, which authenticates it.
func WithAuditCaller(ctx context.Context, c AuditCaller) context.Context {
	return context.WithValue(ctx, auditCallerKey{}, c)
}

func auditCallerFrom(ctx context.Context) AuditCaller {
	c, _ := ctx.Value(auditCallerKey{}).(AuditCaller)
	return c
}

// Transports on an MCP event.
const (
	transportBuiltin = "builtin"
	transportSDK     = "sdk"
)

type sdkTransportKey struct{}

func withSDKTransport(ctx context.Context) context.Context {
	return context.WithValue(ctx, sdkTransportKey{}, true)
}

func transportOf(ctx context.Context) string {
	if v, _ := ctx.Value(sdkTransportKey{}).(bool); v {
		return transportSDK
	}
	return transportBuiltin
}

// mcpEvent starts an MCP event: the actor, the client's address, and how
// it authenticated.
func (s *Server) mcpEvent(ctx context.Context, typ, outcome string) audit.AppEvent {
	e := audit.NewAppEvent(typ, htcondor.GetAuthenticatedUserFromContext(ctx))
	e.Outcome = outcome
	e.Peer = ClientAddrFromContext(ctx)
	e.Details = map[string]any{"Transport": transportOf(ctx)}
	c := auditCallerFrom(ctx)
	if c.Auth != "" {
		e.Details["Auth"] = c.Auth
	}
	if c.ClientID != "" {
		e.Details["ClientID"] = c.ClientID
	}
	return e
}

// auditInitialize records an MCP session's initialize: the client's
// self-declared name and version, the protocol version it asked for and
// the one it got.
func (s *Server) auditInitialize(ctx context.Context, name, version, requested, negotiated string, err error) {
	if s.auditRec.Load() == nil {
		return
	}
	e := s.mcpEvent(ctx, audit.AppMCPInitialize, audit.OutcomeSuccess)
	if err != nil {
		e.Outcome = audit.OutcomeFailure
		e.Reason = "protocol_error"
	}
	for k, v := range map[string]string{
		"ClientName":            sanitizeLabel(name, 48),
		"ClientVersion":         sanitizeLabel(version, 24),
		"ClientProtocolVersion": sanitizeLabel(requested, 24),
		"ProtocolVersion":       sanitizeLabel(negotiated, 24),
	} {
		if v != "" {
			e.Details[k] = v
		}
	}
	s.recordApp(ctx, e)
}

// auditInitializeParams reads what auditInitialize records from the
// built-in transport's initialize params.
func (s *Server) auditInitializeParams(ctx context.Context, params json.RawMessage) {
	var req struct {
		ProtocolVersion string `json:"protocolVersion"`
		ClientInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"clientInfo"`
	}
	if len(params) > 0 {
		_ = json.Unmarshal(params, &req)
	}
	s.auditInitialize(ctx, req.ClientInfo.Name, req.ClientInfo.Version, req.ProtocolVersion, builtinProtocolVersion, nil)
}

// auditSDKInitialize is the SDK transport's receiving middleware for
// initialize, which the SDK answers itself.
func (s *Server) auditSDKInitialize(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if method != "initialize" {
			return result, err
		}
		var name, version, requested, negotiated string
		if p, ok := req.GetParams().(*mcp.InitializeParams); ok && p != nil {
			requested = p.ProtocolVersion
			if p.ClientInfo != nil {
				name, version = p.ClientInfo.Name, p.ClientInfo.Version
			}
		}
		if r, ok := result.(*mcp.InitializeResult); ok && r != nil {
			negotiated = r.ProtocolVersion
		}
		s.auditInitialize(withSDKTransport(ctx), name, version, requested, negotiated, err)
		return result, err
	}
}

// toolAudit collects, over one tool call, what its event records that
// only the dispatcher learns: the outcome it was counted as.
type toolAudit struct {
	mu      sync.Mutex
	outcome string
}

type toolAuditKey struct{}

// noteToolOutcome records the outcome a tool call was counted as.
func noteToolOutcome(ctx context.Context, outcome string) {
	a, _ := ctx.Value(toolAuditKey{}).(*toolAudit)
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.outcome = outcome
}

func (a *toolAudit) read() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.outcome
}

// auditArgValues are the tool arguments whose VALUES a tool-call event
// records: identifiers of what the call touched. Every other argument --
// a submit file, a constraint, a command, a credential, free text -- is
// recorded by name only.
var auditArgValues = map[string]bool{
	"job_id": true, "job_ids": true,
	"cluster": true, "cluster_id": true, "proc": true, "proc_id": true,
	"schedd": true, "access_point": true, "ap": true,
	"watch_id": true, "session": true, "service": true,
}

// Bounds on what a tool-call event copies from the caller's arguments.
const (
	maxAuditToolName = 64
	maxAuditArgValue = 128
	maxAuditArgItems = 20
	maxAuditArgNames = 64
	// maxAuditArgName bounds one recorded argument name.
	maxAuditArgName = 64
)

// auditToolCall records one tools/call.
func (s *Server) auditToolCall(ctx context.Context, params json.RawMessage, a *toolAudit, started time.Time, result interface{}, err error) {
	var req struct {
		Name      string                 `json:"name"`
		Arguments map[string]interface{} `json:"arguments"`
	}
	parsed := json.Unmarshal(params, &req) == nil
	isError := err != nil || resultIsError(result)

	outcome, reason := audit.OutcomeSuccess, ""
	switch counted := a.read(); {
	case !parsed:
		outcome, reason = audit.OutcomeFailure, "invalid_params"
	case counted == toolstatsOutcomeRefused:
		outcome, reason = audit.OutcomeDenied, "refused"
	case counted == toolstatsOutcomeUnknownTool:
		outcome, reason = audit.OutcomeFailure, "unknown_tool"
	case counted == toolstatsOutcomeAwaitingPerson:
		reason = "awaiting_person"
	case isError:
		outcome, reason = audit.OutcomeFailure, "tool_error"
	}

	e := s.mcpEvent(ctx, audit.AppMCPToolCall, outcome)
	e.Reason = reason
	name := req.Name
	if len(name) > maxAuditToolName {
		name = name[:maxAuditToolName]
	}
	e.Details["Tool"] = name
	e.Details["IsError"] = isError
	e.Details["DurationMs"] = time.Since(started).Milliseconds()
	if id := TraceIDFromContext(ctx); id != "" {
		e.Details["TraceID"] = id
	}
	client := s.clients.Lookup(SessionIDFromContext(ctx))
	if client == "" {
		client = ClientInfoFromContext(ctx)
	}
	if client != "" {
		e.Details["Client"] = client
	}
	if names := argKeys(req.Arguments); len(names) > 0 {
		if len(names) > maxAuditArgNames {
			names = names[:maxAuditArgNames]
		}
		// The client chooses the names, so their length is bounded too.
		for i, n := range names {
			if len(n) > maxAuditArgName {
				names[i] = n[:maxAuditArgName]
			}
		}
		e.Details["Args"] = names
	}
	values := map[string]any{}
	for k, v := range req.Arguments {
		if !auditArgValues[k] {
			continue
		}
		if av, ok := auditArgValue(v); ok {
			values[k] = av
		}
	}
	if len(values) > 0 {
		e.Details["ArgValues"] = values
	}
	e.Subject = toolCallSubject(values)
	s.recordApp(ctx, e)
}

// AuditRefusedToolCall records a tools/call a transport refused before
// dispatch, as the scopes gate of the built-in one does.
func (s *Server) AuditRefusedToolCall(ctx context.Context, params json.RawMessage) {
	if s == nil || s.auditRec.Load() == nil {
		return
	}
	s.auditToolCall(ctx, params, &toolAudit{outcome: toolstatsOutcomeRefused}, time.Now(), nil, nil)
}

// auditArgValue is an allowlisted argument's value as recorded: a bounded
// string, an integer, or a short list of those. Anything else is dropped.
func auditArgValue(v interface{}) (any, bool) {
	switch x := v.(type) {
	case string:
		if len(x) > maxAuditArgValue {
			x = x[:maxAuditArgValue]
		}
		return x, true
	case float64:
		if x == float64(int64(x)) {
			return int64(x), true
		}
	case []interface{}:
		out := make([]any, 0, min(len(x), maxAuditArgItems))
		for _, item := range x {
			if len(out) == maxAuditArgItems {
				break
			}
			switch item.(type) {
			case string, float64:
				if iv, ok := auditArgValue(item); ok {
					out = append(out, iv)
				}
			}
		}
		return out, len(out) > 0
	}
	return nil, false
}

// toolCallSubject is the job a call names: job_id, or cluster[.proc].
func toolCallSubject(values map[string]any) string {
	if id, ok := values["job_id"].(string); ok {
		return strings.TrimSpace(id)
	}
	cluster, ok := values["cluster_id"]
	if !ok {
		cluster, ok = values["cluster"]
	}
	if !ok {
		return ""
	}
	proc, ok := values["proc_id"]
	if !ok {
		proc, ok = values["proc"]
	}
	if ok {
		return fmt.Sprintf("%v.%v", cluster, proc)
	}
	return fmt.Sprintf("%v", cluster)
}

// resultIsError reports a tool result flagged isError.
func resultIsError(result interface{}) bool {
	m, ok := result.(map[string]interface{})
	if !ok {
		return false
	}
	v, _ := m["isError"].(bool)
	return v
}
