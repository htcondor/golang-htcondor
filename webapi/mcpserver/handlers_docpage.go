package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/htcondor/golang-htcondor/docs"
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

// docPageMaxBytes is the most of a page one call returns. The largest
// pages (the configuration reference, authentication) are several times
// this; for those the outline is returned, and a section is read by name.
const docPageMaxBytes = 40000

// docPagePlaceholder is how the pages name an access point in a command.
// The web console replaces it inside code blocks with the address that
// served the page; doc_page does the same with this access point's URL.
const docPagePlaceholder = "https://ap.example.edu"

type docPage struct {
	ID       string // path without .md: "user/ssh"
	Path     string // path in docs.FS: "user/ssh.md"
	URL      string // path the console serves it at: "/docs/user/ssh"
	Title    string
	Audience string
	Guide    string
}

type docNav struct {
	Guides []struct {
		Audience string `json:"audience"`
		Title    string `json:"title"`
		Pages    []struct {
			Path  string `json:"path"`
			URL   string `json:"url"`
			Title string `json:"title"`
		} `json:"pages"`
	} `json:"guides"`
}

// docPages is the index, read once from the embedded nav.json.
var docPages = sync.OnceValues(func() ([]docPage, error) {
	b, err := docs.FS.ReadFile("nav.json")
	if err != nil {
		return nil, err
	}
	var nav docNav
	if err := json.Unmarshal(b, &nav); err != nil {
		return nil, fmt.Errorf("parse docs nav.json: %w", err)
	}
	var out []docPage
	for _, g := range nav.Guides {
		for _, p := range g.Pages {
			out = append(out, docPage{
				ID:       strings.TrimSuffix(p.Path, ".md"),
				Path:     p.Path,
				URL:      p.URL,
				Title:    p.Title,
				Audience: g.Audience,
				Guide:    g.Title,
			})
		}
	}
	return out, nil
})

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
	pages, err := docPages()
	if err != nil {
		return nil, fmt.Errorf("the guides are not available in this build: %w", err)
	}
	info := s.accessPointInfo(ctx)
	base := strings.TrimRight(info.URL, "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(s.httpBaseURL), "/")
	}

	page, _ := args["page"].(string)
	section, _ := args["section"].(string)
	query, _ := args["query"].(string)
	page, section, query = strings.TrimSpace(page), strings.TrimSpace(section), strings.TrimSpace(query)

	switch {
	case query != "":
		limit := 20
		if v, ok := args["max_results"].(float64); ok && v > 0 {
			limit = min(int(v), 100)
		}
		return docPageSearch(pages, query, limit, base), nil
	case page == "":
		return docPageIndex(pages, base), nil
	}

	id, fragment := normalizeDocPageID(page)
	if section == "" {
		section = fragment
	}
	p := findDocPage(pages, id)
	if p == nil {
		return nil, fmt.Errorf("no page %q; call doc_page with no arguments for the list", page)
	}
	raw, err := docs.FS.ReadFile(p.Path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p.Path, err)
	}
	body := fillDocPlaceholders(stripFrontMatter(string(raw)), base)

	var hdr strings.Builder
	fmt.Fprintf(&hdr, "Page %s (%s), from the %s", p.ID, docURL(base, p.URL), p.Guide)
	hdr.WriteString(". A link to another page, such as tokens.md or ../operator/auth.md, names a page doc_page reads.\n")
	if vars := docPageVariables(base, info.SSHGateway); vars != "" {
		fmt.Fprintf(&hdr, "On this access point: %s\n", vars)
	}
	hdr.WriteString("\n")

	structured := map[string]interface{}{"page": p.ID, "title": p.Title, "url": docURL(base, p.URL)}
	if section != "" {
		text, ok := docSection(body, section)
		if !ok {
			return nil, fmt.Errorf("page %s has no section %q; its headings are:\n%s", p.ID, section, docOutline(body))
		}
		text, truncated := truncateDoc(text)
		structured["section"] = section
		structured["content"] = text
		structured["truncated"] = truncated
		return structuredTextResult(hdr.String()+text, structured), nil
	}
	if len(body) > docPageMaxBytes {
		outline := docOutline(body)
		text := hdr.String() + fmt.Sprintf("This page is %d KB, too long to return whole. Pass section with one of its headings:\n\n", len(body)/1024) + outline
		structured["outline"] = outline
		structured["truncated"] = true
		return structuredTextResult(text, structured), nil
	}
	structured["content"] = body
	structured["truncated"] = false
	return structuredTextResult(hdr.String()+body, structured), nil
}

// findDocPage finds a page by id, or by its file name alone -- the
// form a link between two pages of one guide takes -- when only one
// page has it.
func findDocPage(pages []docPage, id string) *docPage {
	var byName *docPage
	n := 0
	for i := range pages {
		if pages[i].ID == id {
			return &pages[i]
		}
		if !strings.Contains(id, "/") && strings.HasSuffix(pages[i].ID, "/"+id) {
			byName = &pages[i]
			n++
		}
	}
	if n == 1 {
		return byName
	}
	return nil
}

// normalizeDocPageID accepts the forms a page is likely to be named in --
// "user/ssh", "user/ssh.md", "/docs/user/ssh", a full URL, a guide's name
// for its index -- and returns the page id and any #fragment.
func normalizeDocPageID(page string) (id, fragment string) {
	if u, err := url.Parse(page); err == nil && u.Scheme != "" && u.Host != "" {
		page = u.Path
		if u.Fragment != "" {
			page += "#" + u.Fragment
		}
	}
	page, fragment, _ = strings.Cut(page, "#")
	for strings.HasPrefix(page, "../") || strings.HasPrefix(page, "./") {
		page = page[strings.Index(page, "/")+1:]
	}
	page = strings.TrimPrefix(page, "/")
	page = strings.TrimPrefix(page, "docs/")
	page = strings.TrimSuffix(page, "/")
	page = strings.TrimSuffix(page, ".md")
	if !strings.Contains(page, "/") {
		switch page {
		case "user", "operator", "developer":
			page += "/index"
		}
	}
	return page, fragment
}

func docURL(base, path string) string {
	return base + path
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

func stripFrontMatter(s string) string {
	if !strings.HasPrefix(s, "---\n") {
		return s
	}
	if end := strings.Index(s[4:], "\n---\n"); end >= 0 {
		return strings.TrimLeft(s[4+end+5:], "\n")
	}
	return s
}

// docLines walks a page's lines, reporting for each whether it is inside
// a fenced code block. A fence line itself counts as inside.
func docLines(body string, fn func(i int, line string, fenced bool)) {
	inFence := false
	marker := ""
	for i, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		if !inFence && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")) {
			inFence, marker = true, trimmed[:3]
			fn(i, line, true)
			continue
		}
		if inFence && strings.HasPrefix(trimmed, marker) {
			fn(i, line, true)
			inFence = false
			continue
		}
		fn(i, line, inFence)
	}
}

// fillDocPlaceholders writes base in place of the placeholder URL inside
// code blocks, as the web console does. Prose is left alone.
func fillDocPlaceholders(body, base string) string {
	if base == "" || !strings.Contains(body, docPagePlaceholder) {
		return body
	}
	lines := strings.Split(body, "\n")
	docLines(body, func(i int, line string, fenced bool) {
		if fenced {
			lines[i] = strings.ReplaceAll(line, docPagePlaceholder, base)
		}
	})
	return strings.Join(lines, "\n")
}

// docHeading returns a Markdown heading's level and text, or 0.
func docHeading(line string) (int, string) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level >= len(line) || line[level] != ' ' {
		return 0, ""
	}
	return level, strings.TrimSpace(line[level:])
}

// docSlug is the anchor a heading gets: lower case, punctuation dropped,
// spaces as hyphens.
func docSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// docSection returns the section under the heading named by want --
// its text, its anchor, or failing both the first heading containing
// it -- up to the next heading at the same level or above.
func docSection(body, want string) (string, bool) {
	lines := strings.Split(body, "\n")
	type heading struct{ line, level int }
	var heads []heading
	var texts []string
	docLines(body, func(i int, line string, fenced bool) {
		if fenced {
			return
		}
		if lvl, text := docHeading(line); lvl > 0 {
			heads = append(heads, heading{i, lvl})
			texts = append(texts, text)
		}
	})
	wantLower := strings.ToLower(strings.TrimLeft(want, "# "))
	wantSlug := docSlug(want)
	found := -1
	for i, t := range texts {
		if strings.ToLower(t) == wantLower || docSlug(t) == wantSlug {
			found = i
			break
		}
	}
	if found < 0 {
		for i, t := range texts {
			if strings.Contains(strings.ToLower(t), wantLower) {
				found = i
				break
			}
		}
	}
	if found < 0 {
		return "", false
	}
	end := len(lines)
	for _, h := range heads[found+1:] {
		if h.level <= heads[found].level {
			end = h.line
			break
		}
	}
	return strings.TrimRight(strings.Join(lines[heads[found].line:end], "\n"), "\n") + "\n", true
}

// docOutline lists a page's headings, indented by level.
func docOutline(body string) string {
	var b strings.Builder
	docLines(body, func(_ int, line string, fenced bool) {
		if fenced {
			return
		}
		if lvl, text := docHeading(line); lvl > 0 {
			fmt.Fprintf(&b, "%s- %s\n", strings.Repeat("  ", lvl-1), text)
		}
	})
	return b.String()
}

func truncateDoc(text string) (string, bool) {
	if len(text) <= docPageMaxBytes {
		return text, false
	}
	cut := strings.LastIndex(text[:docPageMaxBytes], "\n")
	if cut <= 0 {
		cut = docPageMaxBytes
	}
	return text[:cut] + "\n\n[truncated: pass a narrower section]\n", true
}

func docPageIndex(pages []docPage, base string) interface{} {
	var b strings.Builder
	b.WriteString("The guides (call doc_page with page to read one):\n")
	list := make([]map[string]interface{}, 0, len(pages))
	guide := ""
	for _, p := range pages {
		if p.Guide != guide {
			guide = p.Guide
			fmt.Fprintf(&b, "\n%s\n", guide)
		}
		fmt.Fprintf(&b, "- %s -- %s\n", p.ID, p.Title)
		list = append(list, map[string]interface{}{
			"page": p.ID, "title": p.Title, "audience": p.Audience, "url": docURL(base, p.URL),
		})
	}
	return structuredTextResult(b.String(), map[string]interface{}{"pages": list})
}

func docPageSearch(pages []docPage, query string, limit int, base string) interface{} {
	q := strings.ToLower(query)
	matches := []map[string]interface{}{}
	total := 0
	var b strings.Builder
	for _, p := range pages {
		raw, err := docs.FS.ReadFile(p.Path)
		if err != nil {
			continue
		}
		body := fillDocPlaceholders(stripFrontMatter(string(raw)), base)
		heading := p.Title
		docLines(body, func(_ int, line string, fenced bool) {
			if !fenced {
				if lvl, text := docHeading(line); lvl > 0 {
					heading = text
				}
			}
			if !strings.Contains(strings.ToLower(line), q) {
				return
			}
			total++
			if len(matches) >= limit {
				return
			}
			text := strings.TrimSpace(line)
			if len(text) > 240 {
				text = text[:240] + "..."
			}
			matches = append(matches, map[string]interface{}{
				"page": p.ID, "title": p.Title, "section": heading, "line": text,
			})
			fmt.Fprintf(&b, "- %s § %s: %s\n", p.ID, heading, text)
		})
	}
	head := fmt.Sprintf("%d matches for %q", total, query)
	if total > len(matches) {
		head += fmt.Sprintf(" (first %d shown; narrow the query or raise max_results)", len(matches))
	}
	if total == 0 {
		head += "; call doc_page with no arguments for the list of pages"
	}
	return structuredTextResult(head+"\n"+b.String(), map[string]interface{}{
		"query": query, "total": total, "matches": matches,
	})
}
