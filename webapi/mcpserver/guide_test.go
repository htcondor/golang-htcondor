package mcpserver

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/agentguide"
)

// TestGuideTopicsMatchFiles: every indexed topic has a file, and every file
// is indexed -- a file that is not is text no agent can reach.
func TestGuideTopicsMatchFiles(t *testing.T) {
	files, err := fs.Glob(guideFS, "guide/*.md")
	if err != nil {
		t.Fatal(err)
	}
	indexed := map[string]bool{}
	for _, topic := range guideTopicNames() {
		indexed[topic] = true
		if text, ok := guideText(topic); !ok || strings.TrimSpace(text) == "" {
			t.Errorf("guide topic %q has no text", topic)
		}
	}
	for _, f := range files {
		name := strings.TrimSuffix(strings.TrimPrefix(f, "guide/"), ".md")
		if !indexed[name] {
			t.Errorf("%s is not in guideTopics, so doc_guide cannot serve it", f)
		}
	}
}

func TestDocGuideServesTopicAndIndex(t *testing.T) {
	s := &Server{}

	got, err := s.toolDocGuide(context.Background(), map[string]interface{}{"topic": "dag"})
	if err != nil {
		t.Fatalf("topic dag: %v", err)
	}
	// Contains, not equals: the guide is filtered against the catalogue,
	// and this server offers no watches (it has no schedd), so the topic
	// is served with a note naming them. That the note is right is
	// guide_offered_test.go's business; this test is about the topic
	// coming back at all.
	want, _ := guideText("dag")
	if sc := got.(map[string]interface{})["structuredContent"].(map[string]interface{}); !strings.Contains(sc["content"].(string), want) {
		t.Errorf("topic dag returned %q, want it to contain the dag topic", sc["content"])
	}

	got, err = s.toolDocGuide(context.Background(), map[string]interface{}{})
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	index := got.(map[string]interface{})["structuredContent"].(map[string]interface{})["content"].(string)
	for _, topic := range guideTopicNames() {
		if !strings.Contains(index, topic) {
			t.Errorf("the index does not list %q", topic)
		}
	}

	if _, err := s.toolDocGuide(context.Background(), map[string]interface{}{"topic": "nope"}); err == nil ||
		!strings.Contains(err.Error(), "workflow") {
		t.Errorf("unknown topic: got %v, want an error naming the topics", err)
	}
}

// TestRESTAPITopicCarriesTheSharedGuide: the topic is a short MCP-side
// introduction followed by agentguide.RESTAPI, which /llms.txt serves too.
// Losing the appendix would leave the topic saying the API exists and
// nothing a client has to get right.
func TestRESTAPITopicCarriesTheSharedGuide(t *testing.T) {
	text, ok := guideText("rest_api")
	if !ok {
		t.Fatal("no rest_api topic")
	}
	if !strings.Contains(text, agentguide.RESTAPI()) {
		t.Error("the rest_api topic does not include agentguide.RESTAPI")
	}
}

// TestInstructionsPointAtTheRESTAPI: an agent asked to build a portal does
// not open doc_guide on a hunch, so both instruction variants say the API
// exists.
func TestInstructionsPointAtTheRESTAPI(t *testing.T) {
	for name, text := range map[string]string{
		"single-AP": buildInstructions("ap.example", "", "", ""),
		"multi-AP":  buildMultiAPInstructions("true", "", ""),
	} {
		if !strings.Contains(text, `doc_guide("rest_api")`) {
			t.Errorf("%s instructions do not point at the rest_api topic:\n%s", name, text)
		}
	}
}

// TestAccessTopicCarriesTheSharedGuide: the access topic ends with the
// block the browser chat serves too.
func TestAccessTopicCarriesTheSharedGuide(t *testing.T) {
	text, ok := guideText("access")
	if !ok {
		t.Fatal("no access topic")
	}
	if !strings.Contains(text, accessAppendix()) {
		t.Error("the access topic does not include agentguide.Access")
	}
	if !strings.Contains(text, "get_access_point_info lists") {
		t.Error("the shared block does not name this surface's tool")
	}
}
