package agentguide

import (
	"strings"
	"testing"
)

// TestSubmitOutputStatesTheRule: the text is the whole of this package, so
// the only thing to check is that it still says the things the surfaces
// quoting it are relying on it to say. A rewrite that drops the /dev/null
// sentence leaves both assistants free to write it again.
func TestSubmitOutputStatesTheRule(t *testing.T) {
	text := SubmitOutput()
	for _, want := range []string{
		"output", "error", "log", // all three commands named
		"/dev/null", // the spelling an assistant reaches for
		"$(ProcId)", // what makes the names per-process
		"DISCARD",   // the consequence, stated as such
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the submit-output rule no longer mentions %q", want)
		}
	}
}

// TestSubmitOutputIsMarkdownSection: both destinations splice this into a
// larger Markdown document, so it has to start as a section of one and not
// bring its own trailing blank lines into the join.
func TestSubmitOutputIsMarkdownSection(t *testing.T) {
	text := SubmitOutput()
	if !strings.HasPrefix(text, "## ") {
		t.Errorf("the block should open with a Markdown heading, got %q", firstLine(text))
	}
	if strings.HasSuffix(text, "\n\n") {
		t.Error("the block should end with a single newline; the caller adds the separation")
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// TestRESTAPIStatesTheTraps: the parts of the REST guide that the OpenAPI
// document does not say, and that a client gets wrong without them.
func TestRESTAPIStatesTheTraps(t *testing.T) {
	text := RESTAPI()
	for _, want := range []string{
		"/openapi.json",
		"POST /api/v1/jobs",
		"PUT /api/v1/jobs/{id}/input", // the second submit step
		"HoldReasonCode 16",
		"silently dropped", // the input tar filter
		"Idempotency-Key",  // retry safety
		"404, not 403",     // owner scoping
		"site app",         // the browser-page answer
		"CORS",             // why a page elsewhere cannot call in
		"htcondor-api token fetch",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the REST API guide no longer mentions %q", want)
		}
	}
	if !strings.HasPrefix(text, "## ") {
		t.Errorf("the block should open with a Markdown heading, got %q", firstLine(text))
	}
	if strings.HasSuffix(text, "\n\n") {
		t.Error("the block should end with a single newline; the caller adds the separation")
	}
}

// TestAccessFillsInTheSurface: each surface names its own tools, and
// nothing of the template is left for a model to read.
func TestAccessFillsInTheSurface(t *testing.T) {
	text := Access("the_info_tool", "read them with the_docs_tool.")
	for _, want := range []string{
		"the_info_tool lists",
		"read them with the_docs_tool.",
		"Never ask a person to paste a token",
		"https://token.actions.githubusercontent.com",
		"urn:ietf:params:oauth:grant-type:token-exchange",
		"Idempotency-Key",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the access guide does not say %q", want)
		}
	}
	if strings.Contains(text, "@INFO@") || strings.Contains(text, "@DOCS@") {
		t.Error("a placeholder survived")
	}
	if !strings.HasPrefix(text, "## ") {
		t.Errorf("the access guide should start as a section; starts %q", text[:min(40, len(text))])
	}
}
