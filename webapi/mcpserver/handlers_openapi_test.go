package mcpserver

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/internal/testnet"
	"github.com/htcondor/golang-htcondor/webapi/openapispec"
)

// rpc sends one request through the built-in dispatcher.
func rpc(t *testing.T, s *Server, method string, params any) *MCPMessage {
	t.Helper()
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	return s.handleMessage(context.Background(), &MCPMessage{JSONRPC: "2.0", ID: 1, Method: method, Params: raw})
}

// resultJSON re-encodes a built-in result so both transports' answers can
// be read with the same struct.
func resultJSON(t *testing.T, msg *MCPMessage, into any) {
	t.Helper()
	if msg.Error != nil {
		t.Fatalf("%s", msg.Error.Message)
	}
	b, err := json.Marshal(msg.Result)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, into); err != nil {
		t.Fatal(err)
	}
}

type listedResources struct {
	Resources []struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
	} `json:"resources"`
}

type listedTemplates struct {
	ResourceTemplates []struct {
		URITemplate string `json:"uriTemplate"`
		MimeType    string `json:"mimeType"`
	} `json:"resourceTemplates"`
}

type readContents struct {
	Contents []struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
	} `json:"contents"`
}

func checkListed(t *testing.T, r listedResources, tmpl listedTemplates) {
	t.Helper()
	found := false
	for _, res := range r.Resources {
		if res.URI == openAPIIndexURI {
			found = true
		}
	}
	if !found {
		t.Errorf("resources/list has no %s", openAPIIndexURI)
	}
	found = false
	for _, tt := range tmpl.ResourceTemplates {
		if tt.URITemplate == openAPIGroupURITemplate && tt.MimeType == "application/json" {
			found = true
		}
	}
	if !found {
		t.Errorf("resources/templates/list has no %s", openAPIGroupURITemplate)
	}
}

func checkIndex(t *testing.T, c readContents) {
	t.Helper()
	if len(c.Contents) != 1 || !strings.Contains(c.Contents[0].Text, "\n## jobs\n") {
		t.Errorf("index read returned %+v", c)
	}
}

func checkGroup(t *testing.T, c readContents) map[string]any {
	t.Helper()
	if len(c.Contents) != 1 || c.Contents[0].MimeType != "application/json" {
		t.Fatalf("group read returned %d contents, %+v", len(c.Contents), c)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(c.Contents[0].Text), &doc); err != nil {
		t.Fatalf("group is not JSON: %v", err)
	}
	paths, _ := doc["paths"].(map[string]any)
	if _, ok := paths["/jobs"]; !ok {
		t.Error("jobs group has no /jobs")
	}
	return doc
}

func oauth2AuthorizeURL(doc map[string]any) string {
	m := doc
	for _, k := range []string{"components", "securitySchemes", "oauth2", "flows", "authorizationCode"} {
		m, _ = m[k].(map[string]any)
	}
	s, _ := m["authorizationUrl"].(string)
	return s
}

func TestOpenAPIResourcesBuiltinTransport(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    *Server
	}{
		{"single-AP", sdkTestServer(t)},
		{"multi-AP", newMultiAPMCP(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var listed listedResources
			resultJSON(t, rpc(t, tc.s, "resources/list", nil), &listed)
			var tmpl listedTemplates
			resultJSON(t, rpc(t, tc.s, "resources/templates/list", nil), &tmpl)
			checkListed(t, listed, tmpl)

			var idx readContents
			resultJSON(t, rpc(t, tc.s, "resources/read", map[string]string{"uri": openAPIIndexURI}), &idx)
			checkIndex(t, idx)

			var grp readContents
			resultJSON(t, rpc(t, tc.s, "resources/read", map[string]string{"uri": "openapi://group/jobs"}), &grp)
			checkGroup(t, grp)

			bad := rpc(t, tc.s, "resources/read", map[string]string{"uri": "openapi://group/nosuchgroup"})
			if bad.Error == nil || !strings.Contains(bad.Error.Message, "batches") {
				t.Errorf("unknown group: error %+v does not name the valid groups", bad.Error)
			}
		})
	}
}

// The server's configured OAuth2 endpoints replace the document's, as
// they do on /openapi.json.
func TestOpenAPIGroupUsesConfiguredOAuth2URLs(t *testing.T) {
	s, err := NewServer(Config{
		ScheddName: "test", ScheddAddr: testnet.HangUpAddr(t),
		OpenAPIOAuth2: &openapispec.OAuth2URLs{Authorize: "/oauth2/authorize", Token: "/oauth2/token"}, //nolint:gosec // G101: endpoint paths, not credentials
	})
	if err != nil {
		t.Fatal(err)
	}
	var grp readContents
	resultJSON(t, rpc(t, s, "resources/read", map[string]string{"uri": "openapi://group/jobs"}), &grp)
	if got := oauth2AuthorizeURL(checkGroup(t, grp)); got != "/oauth2/authorize" {
		t.Errorf("authorizationUrl = %q", got)
	}
}

func sdkResult(t *testing.T, body string, into any) {
	t.Helper()
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	if env.Error != nil {
		t.Fatalf("error: %s", env.Error.Message)
	}
	if err := json.Unmarshal(env.Result, into); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAPIResourcesSDKTransport(t *testing.T) {
	for _, tc := range []struct {
		name   string
		s      *Server
		scopes []string
	}{
		{"single-AP read-only", sdkTestServer(t), []string{"mcp:read"}},
		{"single-AP read-write", sdkTestServer(t), []string{"mcp:read", "mcp:write"}},
		{"multi-AP", newMultiAPMCP(t), []string{"mcp:read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(tc.s.SDKHTTPHandler(verifierFor(tc.scopes)))
			defer ts.Close()
			call := func(method string, params any) string {
				p := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
				if params != nil {
					p["params"] = params
				}
				return sdkPost(t, ts, p)
			}

			var listed listedResources
			sdkResult(t, call("resources/list", nil), &listed)
			var tmpl listedTemplates
			sdkResult(t, call("resources/templates/list", nil), &tmpl)
			checkListed(t, listed, tmpl)

			var idx readContents
			sdkResult(t, call("resources/read", map[string]string{"uri": openAPIIndexURI}), &idx)
			checkIndex(t, idx)

			var grp readContents
			sdkResult(t, call("resources/read", map[string]string{"uri": "openapi://group/jobs"}), &grp)
			checkGroup(t, grp)

			bad := call("resources/read", map[string]string{"uri": "openapi://group/nosuchgroup"})
			if !strings.Contains(bad, `"error"`) || !strings.Contains(bad, "batches") {
				t.Errorf("unknown group: response does not name the valid groups:\n%s", bad)
			}
		})
	}
}
