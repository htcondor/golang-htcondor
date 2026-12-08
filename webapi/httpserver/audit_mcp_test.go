package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/mcpserver"
)

// The HTTP layer tells the MCP server how its caller authenticated and
// from where, so a tool call's event carries both; the forwarded token
// itself is not recorded. A request with no credential -- how an MCP
// client discovers the authorization server -- records nothing.
func TestAuditMCPCallerAttribution(t *testing.T) {
	s := newForwardOnlyMCPServer(t, nil)
	rec := &fakeAuditRecorder{}
	s.SetAuditRecorder(rec)

	bare := httptest.NewRequestWithContext(t.Context(), http.MethodPost, mcpPath, strings.NewReader("{}"))
	if _, _, ok := s.mcpAuthContext(httptest.NewRecorder(), bare); ok {
		t.Fatal("a request with no credential was authenticated")
	}
	if got := rec.all(); len(got) != 0 {
		t.Errorf("a credential-less request was recorded: %+v", got)
	}

	token := poolIDToken(forwardOnlyTrustDomain, "gatewayuser")
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, mcpPath, strings.NewReader("{}"))
	req.RemoteAddr = "192.0.2.10:5555"
	req.Header.Set("Authorization", "Bearer "+token)
	ctx, _, ok := s.mcpAuthContext(httptest.NewRecorder(), req)
	if !ok {
		t.Fatal("forwarded token refused")
	}
	params, _ := json.Marshal(map[string]any{"name": "get_version", "arguments": map[string]any{}})
	s.Handler.mcpServer.HandleMessage(ctx, &mcpserver.MCPMessage{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: params})

	e := rec.one(t, audit.AppMCPToolCall)
	if e.Peer != "192.0.2.10" || e.Details["Auth"] != authViaHTCondorToken || e.Details["Tool"] != "get_version" {
		t.Errorf("event = %+v", e)
	}
	rec.assertNoSecrets(t, token)
}
