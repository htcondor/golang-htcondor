package mcpserver

import (
	"context"
	"strconv"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/userdocs"
)

// doc_page: this server's own user, operator and developer guides -- the
// pages the web console renders under /docs -- read one page or one
// section at a time, or searched.
//
// Distinct from doc_guide, which is written for an agent driving these
// tools, and from doc_search, which is the HTCondor manual. These pages
// are written for people, and they are where the procedures live:
// getting a token, setting up SSH, enrolling a site agent, launching an
// annex.

func docPageTool() Tool {
	return Tool{
		Name: "doc_page",
		Description: "Read this access point's user, operator and developer guides: the pages its web console " +
			"shows under /docs. They hold the procedures: getting a token, the command-line client, SSH, " +
			"interactive sessions, SFTP, connected accounts, running jobs on your own cluster with a site agent, " +
			"annexes, and the REST API. Call with no arguments for the list of pages; with page to read one " +
			"(a large page answers with its outline, then pass section); with query to search every page. " +
			"Commands in the pages are filled in with this access point's address.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"page": map[string]interface{}{
					"type": "string",
					"description": "The page to read, as the list names it, e.g. \"user/ssh\" or \"operator/auth\". " +
						"A /docs/ URL or a file name ending in .md works too.",
				},
				"section": map[string]interface{}{
					"type":        "string",
					"description": "A heading of the page; only that section is returned.",
				},
				"query": map[string]interface{}{
					"type":        "string",
					"description": "Case-insensitive text to find in every page. Returns the matching lines with their page and section.",
				},
				"max_results": map[string]interface{}{
					"type":        "integer",
					"description": "Most search matches to return. Default 20, maximum 100.",
				},
			},
		},
	}
}

func (s *Server) toolDocPage(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	info := s.accessPointInfo(ctx)
	base := strings.TrimRight(info.URL, "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(s.httpBaseURL), "/")
	}
	req := userdocs.Request{Base: base, Tool: "doc_page", Variables: docPageVariables(base, info.SSHGateway)}
	req.Page, _ = args["page"].(string)
	req.Section, _ = args["section"].(string)
	req.Query, _ = args["query"].(string)
	if v, ok := args["max_results"].(float64); ok && v > 0 {
		req.MaxResults = int(v)
	}
	a, err := userdocs.Ask(req)
	if err != nil {
		return nil, err
	}

	var structured map[string]interface{}
	switch {
	case a.Pages != nil:
		pages := make([]map[string]interface{}, 0, len(a.Pages))
		for _, p := range a.Pages {
			pages = append(pages, map[string]interface{}{"page": p.Page, "title": p.Title, "audience": p.Audience, "url": p.URL})
		}
		structured = map[string]interface{}{"pages": pages}
	case a.Query != "":
		matches := make([]map[string]interface{}, 0, len(a.Matches))
		for _, m := range a.Matches {
			matches = append(matches, map[string]interface{}{"page": m.Page, "title": m.Title, "section": m.Section, "line": m.Line})
		}
		structured = map[string]interface{}{"query": a.Query, "total": a.Total, "matches": matches}
	default:
		structured = map[string]interface{}{"page": a.Page, "title": a.Title, "url": a.URL, "truncated": a.Truncated}
		for k, v := range map[string]string{"section": a.Section, "content": a.Content, "outline": a.Outline} {
			if v != "" {
				structured[k] = v
			}
		}
	}
	return structuredTextResult(a.Text, structured), nil
}

// docPageVariables names the shell variables the pages' commands use, as
// this access point fills them in.
func docPageVariables(base string, gw *SSHGatewayInfo) string {
	var vars []string
	if base != "" {
		vars = append(vars, "AP="+base)
	}
	if gw != nil && gw.Host != "" {
		port := gw.Port
		if port == 0 {
			port = 22
		}
		vars = append(vars, "GATEWAY="+gw.Host, "GATEWAY_PORT="+strconv.Itoa(port))
	}
	return strings.Join(vars, " ")
}
