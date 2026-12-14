package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/agentguide"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/chat"
)

// chatAccessDocs is how the chat reads a page the access guide names.
const chatAccessDocs = "read one with read_user_guide, e.g. page \"user/tokens\", adding section for a named section, " +
	"or link the person to it in the web console at /docs/<page>."

// toolChatAccessPointInfo answers "how do I reach this access point
// from my laptop, from SSH, from CI": the same report as the MCP
// get_access_point_info tool, with the guide both surfaces share.
//
// Fetched on demand rather than carried in every page's prompt; the
// two prohibitions a model must not wait to learn are in the
// description, which every page's prompt lists.
func (s *Handler) toolChatAccessPointInfo() chat.Tool {
	return &chatTool{
		name: "get_access_point_info",
		description: `This access point's addresses and how to reach it from outside the web ` +
			`console: the command-line client and its install scripts, tokens and IDTOKENs for ` +
			`condor_q and the other HTCondor tools, SSH and the gateway's address, CI jobs ` +
			`(GitHub Actions and the like), scripts, web applications, site agents and annexes, ` +
			`and the accounts the user may connect. Returns the facts and a guide to which ` +
			`option fits. Call it before answering any such question. Never ask the user to ` +
			`paste a token into the chat, and never suggest putting a person's token in a CI ` +
			`secret or a repository.`,
		schema: json.RawMessage(`{"type": "object", "properties": {}}`),
		exec: func(ctx context.Context, actor string, _ json.RawMessage) (string, error) {
			if htcondor.GetAuthenticatedUserFromContext(ctx) == "" && actor != "" {
				ctx = htcondor.WithAuthenticatedUser(ctx, actor)
			}
			info := s.mcpAccessPointInfo(ctx)
			guide := agentguide.Access("get_access_point_info", chatAccessDocs)
			if info.URL != "" {
				guide = strings.ReplaceAll(guide, "https://<host>", info.URL)
			}
			out, err := json.Marshal(map[string]any{"access_point": info, "guide": guide})
			if err != nil {
				return "", fmt.Errorf("encode access point info: %w", err)
			}
			return string(out), nil
		},
	}
}
