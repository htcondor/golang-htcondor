package httpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/agentguide"
)

// TestChatAccessPointInfoCarriesTheSharedGuide: the chat gets the report
// MCP gets and the guide MCP serves as doc_guide("access"), in its own
// terms, with this access point's URL filled in.
func TestChatAccessPointInfoCarriesTheSharedGuide(t *testing.T) {
	f := newReauthFixture(t, Config{})
	defer func() { _ = f.server.oauth2Provider.Close() }()
	h := f.server
	h.httpBaseURL = "https://ap.example.edu"

	tool := h.toolChatAccessPointInfo().(*chatTool)
	if len(tool.pages) != 0 {
		t.Errorf("tagged to pages %v; it answers questions asked anywhere", tool.pages)
	}
	for _, want := range []string{"paste a token", "CI"} {
		if !strings.Contains(tool.description, want) {
			t.Errorf("the description, which every page's prompt lists, does not say %q", want)
		}
	}

	raw, err := tool.exec(context.Background(), "alice@example.edu", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		AccessPoint struct {
			URL     string `json:"url"`
			RESTAPI string `json:"rest_api"`
		} `json:"access_point"`
		Guide string `json:"guide"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	if out.AccessPoint.RESTAPI != "https://ap.example.edu/api/v1" {
		t.Errorf("rest_api = %q", out.AccessPoint.RESTAPI)
	}
	shared := strings.ReplaceAll(agentguide.Access("get_access_point_info", chatAccessDocs),
		"https://<host>", "https://ap.example.edu")
	if out.Guide != shared {
		t.Error("the guide is not the shared block in the chat's terms")
	}
	if strings.Contains(out.Guide, "<host>") || !strings.Contains(out.Guide, "https://ap.example.edu --idtoken") {
		t.Error("the host was not filled in")
	}
}
