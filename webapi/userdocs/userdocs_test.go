package userdocs

import (
	"strings"
	"testing"
)

// TestProseKeepsThePlaceholder: only code blocks are filled in.
func TestProseKeepsThePlaceholder(t *testing.T) {
	in := "See " + Placeholder + " here.\n\n```bash\ncurl " + Placeholder + "/x\n```\n"
	got := FillPlaceholder(in, "https://real.example")
	if !strings.Contains(got, "See "+Placeholder+" here.") {
		t.Errorf("prose was rewritten: %q", got)
	}
	if !strings.Contains(got, "curl https://real.example/x") {
		t.Errorf("code was not rewritten: %q", got)
	}
}

func TestNames(t *testing.T) {
	for in, want := range map[string]string{
		"user/ssh":         "user/ssh",
		"user/ssh.md":      "user/ssh",
		"/docs/user/ssh":   "user/ssh",
		"user":             "user/index",
		"operator/":        "operator/index",
		"docs/user/tokens": "user/tokens",
	} {
		if got, _ := NormalizeName(in); got != want {
			t.Errorf("NormalizeName(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := Ask(Request{Page: "user/nope", Tool: "t"}); err == nil {
		t.Error("an unknown page was answered")
	}
	pages, _ := Pages()
	if p := findPage(pages, "site-jobs"); p == nil || p.ID != "user/site-jobs" {
		t.Errorf("a link by file name alone did not find its page: %+v", p)
	}
	// index.md is in every guide, so the name alone is ambiguous.
	if p := findPage(pages, "index"); p != nil {
		t.Errorf("an ambiguous name found %s", p.ID)
	}
}
