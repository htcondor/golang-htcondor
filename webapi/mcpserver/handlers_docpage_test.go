package mcpserver

import (
	"context"
	"strings"
	"testing"
)

func docPageServer() *Server {
	return &Server{accessPointInfoFn: func(context.Context) AccessPointInfo {
		return AccessPointInfo{
			URL:        "https://ap2001.chtc.wisc.edu",
			SSHGateway: &SSHGatewayInfo{Host: "ssh.chtc.wisc.edu", Port: 2222},
		}
	}}
}

func docPageCall(t *testing.T, s *Server, args map[string]interface{}) (string, map[string]interface{}) {
	t.Helper()
	res, err := s.toolDocPage(context.Background(), args)
	if err != nil {
		t.Fatalf("doc_page %v: %v", args, err)
	}
	m := res.(map[string]interface{})
	content := m["content"].([]map[string]interface{})
	sc, _ := m["structuredContent"].(map[string]interface{})
	return content[0]["text"].(string), sc
}

// TestDocPageIndexListsEveryGuide: the list is read from nav.json, so
// every page the console serves is reachable.
func TestDocPageIndexListsEveryGuide(t *testing.T) {
	pages, err := docPages()
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) < 20 {
		t.Fatalf("only %d pages in the embedded nav.json", len(pages))
	}
	text, sc := docPageCall(t, docPageServer(), nil)
	for _, id := range []string{"user/tokens", "user/ssh", "user/site-jobs", "user/annex", "operator/auth", "developer/api"} {
		if !strings.Contains(text, id) {
			t.Errorf("the index does not list %s", id)
		}
	}
	list := sc["pages"].([]map[string]interface{})
	if len(list) != len(pages) {
		t.Errorf("structured list has %d pages, want %d", len(list), len(pages))
	}
	if list[0]["url"] != "https://ap2001.chtc.wisc.edu/docs/user" {
		t.Errorf("first page url = %v, want it absolute", list[0]["url"])
	}
}

// TestDocPageFillsTheAddressInCommands: commands get this access point's
// URL, as the web console writes them; the shell variables the pages use
// are named in the header.
func TestDocPageFillsTheAddressInCommands(t *testing.T) {
	text, sc := docPageCall(t, docPageServer(), map[string]interface{}{"page": "user/tokens"})
	if !strings.Contains(text, "export AP=https://ap2001.chtc.wisc.edu") {
		t.Errorf("the token block was not filled in:\n%.600s", text)
	}
	if strings.Contains(sc["content"].(string), "export AP="+docPagePlaceholder) {
		t.Error("the placeholder survived inside a code block")
	}
	if !strings.Contains(text, "GATEWAY=ssh.chtc.wisc.edu GATEWAY_PORT=2222") {
		t.Errorf("the header does not name the gateway:\n%.400s", text)
	}
	if strings.HasPrefix(sc["content"].(string), "---") {
		t.Error("front matter was not stripped")
	}
}

// TestDocPageProseKeepsThePlaceholder: only code blocks are filled in.
func TestDocPageProseKeepsThePlaceholder(t *testing.T) {
	in := "See " + docPagePlaceholder + " here.\n\n```bash\ncurl " + docPagePlaceholder + "/x\n```\n"
	got := fillDocPlaceholders(in, "https://real.example")
	if !strings.Contains(got, "See "+docPagePlaceholder+" here.") {
		t.Errorf("prose was rewritten: %q", got)
	}
	if !strings.Contains(got, "curl https://real.example/x") {
		t.Errorf("code was not rewritten: %q", got)
	}
}

// TestDocPageLongPageAnswersWithItsOutline: the configuration reference
// is far over the cap, so it comes back as headings to choose from.
func TestDocPageLongPageAnswersWithItsOutline(t *testing.T) {
	text, sc := docPageCall(t, docPageServer(), map[string]interface{}{"page": "operator/config"})
	if sc["truncated"] != true || sc["outline"] == nil {
		t.Fatalf("operator/config returned whole: %d bytes", len(text))
	}
	if len(text) > docPageMaxBytes {
		t.Errorf("outline is %d bytes, over the cap", len(text))
	}
	if !strings.Contains(text, "HTTP_API_MCP_TOKEN_EXCHANGE_ISSUERS") {
		t.Error("the outline does not list a knob heading")
	}
}

// TestDocPageSection: by heading text, by anchor, and from a URL fragment.
func TestDocPageSection(t *testing.T) {
	s := docPageServer()
	for _, args := range []map[string]interface{}{
		{"page": "operator/auth", "section": "Token exchange (RFC 8693)"},
		{"page": "operator/auth", "section": "token-exchange-rfc-8693"},
		{"page": "https://ap.example.edu/docs/operator/auth#token-exchange-rfc-8693"},
		{"page": "../operator/auth.md#token-exchange-rfc-8693"},
	} {
		text, _ := docPageCall(t, s, args)
		if !strings.Contains(text, "## Token exchange (RFC 8693)") {
			t.Errorf("%v: section not returned:\n%.300s", args, text)
		}
		if strings.Contains(text, "## An IDTOKEN in a job's sandbox") {
			t.Errorf("%v: section ran into the next one", args)
		}
	}
	if _, err := s.toolDocPage(context.Background(), map[string]interface{}{"page": "operator/auth", "section": "no such heading"}); err == nil ||
		!strings.Contains(err.Error(), "Token exchange") {
		t.Errorf("unknown section: got %v, want an error listing the headings", err)
	}
}

func TestDocPageNames(t *testing.T) {
	for in, want := range map[string]string{
		"user/ssh":         "user/ssh",
		"user/ssh.md":      "user/ssh",
		"/docs/user/ssh":   "user/ssh",
		"user":             "user/index",
		"operator/":        "operator/index",
		"docs/user/tokens": "user/tokens",
	} {
		if got, _ := normalizeDocPageID(in); got != want {
			t.Errorf("normalizeDocPageID(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := docPageServer().toolDocPage(context.Background(), map[string]interface{}{"page": "user/nope"}); err == nil {
		t.Error("an unknown page was answered")
	}
	pages, _ := docPages()
	if p := findDocPage(pages, "site-jobs"); p == nil || p.ID != "user/site-jobs" {
		t.Errorf("a link by file name alone did not find its page: %+v", p)
	}
	// index.md is in every guide, so the name alone is ambiguous.
	if p := findDocPage(pages, "index"); p != nil {
		t.Errorf("an ambiguous name found %s", p.ID)
	}
}

func TestDocPageSearch(t *testing.T) {
	text, sc := docPageCall(t, docPageServer(), map[string]interface{}{"query": "install-ssh.sh", "max_results": float64(3)})
	if sc["total"].(int) == 0 {
		t.Fatalf("no matches:\n%s", text)
	}
	matches := sc["matches"].([]map[string]interface{})
	if len(matches) > 3 {
		t.Errorf("max_results ignored: %d matches", len(matches))
	}
	if !strings.Contains(text, "user/ssh") && !strings.Contains(text, "operator/auth") {
		t.Errorf("matches do not name their pages:\n%s", text)
	}
}
