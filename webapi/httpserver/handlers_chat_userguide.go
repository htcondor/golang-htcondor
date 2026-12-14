package httpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/htcondor/golang-htcondor/webapi/httpserver/chat"
	"github.com/htcondor/golang-htcondor/webapi/userdocs"
)

// chatUserGuideMaxBytes keeps a page under the engine's tool-result
// cap, as maxSkillChars does for site skills.
const chatUserGuideMaxBytes = 24_000

// toolChatReadUserGuide reads the user, operator and developer guides,
// as MCP's doc_page does, through the same package.
func (s *Handler) toolChatReadUserGuide() chat.Tool {
	return &chatTool{
		name: "read_user_guide",
		description: `Read this access point's user, operator and developer guides, the pages the ` +
			`web console shows under /docs: getting a token, the command-line client, SSH, ` +
			`interactive sessions, SFTP, connected accounts, site agents, annexes and the REST ` +
			`API. No arguments lists the pages; page reads one (a long page answers with its ` +
			`outline, then pass section); query searches every page. Link the user to the page's ` +
			`url when they would rather read it themselves.`,
		schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"page": {"type": "string", "description": "The page, as the list names it, e.g. \"user/ssh\"."},
				"section": {"type": "string", "description": "A heading of the page; only that section is returned."},
				"query": {"type": "string", "description": "Case-insensitive text to find in every page."}
			}
		}`),
		exec: func(_ context.Context, _ string, in json.RawMessage) (string, error) {
			var args struct {
				Page    string `json:"page"`
				Section string `json:"section"`
				Query   string `json:"query"`
			}
			if len(in) > 0 {
				if err := json.Unmarshal(in, &args); err != nil {
					return "", fmt.Errorf("invalid args: %w", err)
				}
			}
			base := s.mcpPublicURL()
			vars := ""
			if base != "" {
				vars = "AP=" + base
			}
			a, err := userdocs.Ask(userdocs.Request{
				Page: args.Page, Section: args.Section, Query: args.Query,
				Base: base, Tool: "read_user_guide", Variables: vars,
				MaxBytes: chatUserGuideMaxBytes,
			})
			if err != nil {
				return "", err
			}
			return a.Text, nil
		},
	}
}
