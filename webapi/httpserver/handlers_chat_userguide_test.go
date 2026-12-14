package httpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestChatReadUserGuide: the chat reads the guides as doc_page does,
// with commands filled in and pages kept under the engine's cap.
func TestChatReadUserGuide(t *testing.T) {
	h := &Handler{httpBaseURL: "https://ap.example.edu"}
	tool := h.toolChatReadUserGuide().(*chatTool)
	if len(tool.pages) != 0 {
		t.Errorf("tagged to pages %v; it answers questions asked anywhere", tool.pages)
	}
	call := func(args string) string {
		t.Helper()
		out, err := tool.exec(context.Background(), "alice", json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		return out
	}

	if list := call(`{}`); !strings.Contains(list, "user/ssh") || !strings.Contains(list, "read_user_guide") {
		t.Errorf("the list does not name the pages or the tool:\n%.400s", list)
	}
	if page := call(`{"page":"user/tokens"}`); !strings.Contains(page, "export AP=https://ap.example.edu") {
		t.Errorf("commands not filled in:\n%.600s", page)
	}
	// The configuration reference is far over the chat's limit.
	if out := call(`{"page":"operator/config"}`); len(out) > chatUserGuideMaxBytes || !strings.Contains(out, "Pass section") {
		t.Errorf("operator/config: %d bytes, want its outline", len(out))
	}
	if out := call(`{"query":"install-ssh.sh"}`); !strings.Contains(out, "matches for") {
		t.Errorf("search: %.300s", out)
	}
	if _, err := tool.exec(context.Background(), "alice", json.RawMessage(`{"page":"user/nope"}`)); err == nil ||
		!strings.Contains(err.Error(), "read_user_guide") {
		t.Errorf("unknown page: got %v, want an error naming the tool", err)
	}
}
