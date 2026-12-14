// Package userdocs serves this server's user, operator and developer
// guides -- the pages the web console shows under /docs -- to the
// agents: the MCP doc_page tool and the browser chat's read_user_guide.
// Both answer the same way; only the tool name in the text differs.
package userdocs

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/htcondor/golang-htcondor/docs"
)

// MaxBytes is the most of a page one answer returns. The largest pages
// (the configuration reference, authentication) are several times this;
// for those the outline is returned, and a section is read by name.
const MaxBytes = 40000

// Placeholder is how the pages name an access point in a command. The
// web console replaces it inside code blocks with the address that
// served the page; Answer does the same with Request.Base.
const Placeholder = "https://ap.example.edu"

// Page is one page of the guides.
type Page struct {
	ID       string // path without .md: "user/ssh"
	Path     string // path in docs.FS: "user/ssh.md"
	URL      string // path the console serves it at: "/docs/user/ssh"
	Title    string
	Audience string
	Guide    string
}

type nav struct {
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

// Pages is the index, read once from the embedded nav.json.
var Pages = sync.OnceValues(func() ([]Page, error) {
	b, err := docs.FS.ReadFile("nav.json")
	if err != nil {
		return nil, err
	}
	var n nav
	if err := json.Unmarshal(b, &n); err != nil {
		return nil, fmt.Errorf("parse docs nav.json: %w", err)
	}
	var out []Page
	for _, g := range n.Guides {
		for _, p := range g.Pages {
			out = append(out, Page{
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

func findPage(pages []Page, id string) *Page {
	var byName *Page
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

// NormalizeName accepts the forms a page is likely to be named in --
// "user/ssh", "user/ssh.md", "/docs/user/ssh", a full URL, a guide's name
// for its index -- and returns the page id and any #fragment.
func NormalizeName(page string) (id, fragment string) {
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

func stripFrontMatter(s string) string {
	if !strings.HasPrefix(s, "---\n") {
		return s
	}
	if end := strings.Index(s[4:], "\n---\n"); end >= 0 {
		return strings.TrimLeft(s[4+end+5:], "\n")
	}
	return s
}

// walkLines walks a page's lines, reporting for each whether it is inside
// a fenced code block. A fence line itself counts as inside.
func walkLines(body string, fn func(i int, line string, fenced bool)) {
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

// FillPlaceholder writes base in place of the placeholder URL inside
// code blocks, as the web console does. Prose is left alone.
func FillPlaceholder(body, base string) string {
	if base == "" || !strings.Contains(body, Placeholder) {
		return body
	}
	lines := strings.Split(body, "\n")
	walkLines(body, func(i int, line string, fenced bool) {
		if fenced {
			lines[i] = strings.ReplaceAll(line, Placeholder, base)
		}
	})
	return strings.Join(lines, "\n")
}

// headingOf returns a Markdown heading's level and text, or 0.
func headingOf(line string) (int, string) {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || level >= len(line) || line[level] != ' ' {
		return 0, ""
	}
	return level, strings.TrimSpace(line[level:])
}

// Slug is the anchor a heading gets: lower case, punctuation dropped,
// spaces as hyphens.
func Slug(s string) string {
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

// Section returns the section under the heading named by want --
// its text, its anchor, or failing both the first heading containing
// it -- up to the next heading at the same level or above.
func Section(body, want string) (string, bool) {
	lines := strings.Split(body, "\n")
	type heading struct{ line, level int }
	var heads []heading
	var texts []string
	walkLines(body, func(i int, line string, fenced bool) {
		if fenced {
			return
		}
		if lvl, text := headingOf(line); lvl > 0 {
			heads = append(heads, heading{i, lvl})
			texts = append(texts, text)
		}
	})
	wantLower := strings.ToLower(strings.TrimLeft(want, "# "))
	wantSlug := Slug(want)
	found := -1
	for i, t := range texts {
		if strings.ToLower(t) == wantLower || Slug(t) == wantSlug {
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

// Outline lists a page's headings, indented by level.
func Outline(body string) string {
	var b strings.Builder
	walkLines(body, func(_ int, line string, fenced bool) {
		if fenced {
			return
		}
		if lvl, text := headingOf(line); lvl > 0 {
			fmt.Fprintf(&b, "%s- %s\n", strings.Repeat("  ", lvl-1), text)
		}
	})
	return b.String()
}

func truncate(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	cut := strings.LastIndex(text[:limit], "\n")
	if cut <= 0 {
		cut = limit
	}
	return text[:cut] + "\n\n[truncated: pass a narrower section]\n", true
}

// Request is one question: the index (no Page, no Query), a page or a
// section of one, or a search.
type Request struct {
	Page, Section, Query string
	// MaxResults caps search matches: default 20, at most 100.
	MaxResults int
	// MaxBytes is the most of a page to return; zero means MaxBytes.
	MaxBytes int
	// Base is this access point's URL, filled into commands and page
	// URLs. Empty leaves the placeholder and relative URLs.
	Base string
	// Tool is the asking surface's tool name, for the hints in the text.
	Tool string
	// Variables, when set, is a line naming the shell variables the
	// pages' commands use, as this access point fills them in.
	Variables string
}

// Match is one search hit.
type Match struct {
	Page    string `json:"page"`
	Title   string `json:"title"`
	Section string `json:"section"`
	Line    string `json:"line"`
}

// PageRef is one entry of the index.
type PageRef struct {
	Page     string `json:"page"`
	Title    string `json:"title"`
	Audience string `json:"audience"`
	URL      string `json:"url"`
}

// Answer is the reply: Text for a model to read, and the same facts as
// fields.
type Answer struct {
	Text string `json:"-"`

	Page      string `json:"page,omitempty"`
	Title     string `json:"title,omitempty"`
	URL       string `json:"url,omitempty"`
	Section   string `json:"section,omitempty"`
	Content   string `json:"content,omitempty"`
	Outline   string `json:"outline,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`

	Pages []PageRef `json:"pages,omitempty"`

	Query   string  `json:"query,omitempty"`
	Total   int     `json:"total"`
	Matches []Match `json:"matches,omitempty"`
}

// Ask answers r. An unknown page or section is an error naming what
// there is.
func Ask(r Request) (Answer, error) {
	pages, err := Pages()
	if err != nil {
		return Answer{}, fmt.Errorf("the guides are not available in this build: %w", err)
	}
	base := strings.TrimRight(strings.TrimSpace(r.Base), "/")
	page, section, query := strings.TrimSpace(r.Page), strings.TrimSpace(r.Section), strings.TrimSpace(r.Query)
	switch {
	case query != "":
		limit := r.MaxResults
		if limit <= 0 {
			limit = 20
		}
		return search(pages, query, min(limit, 100), base), nil
	case page == "":
		return index(pages, base, r.Tool), nil
	}

	id, fragment := NormalizeName(page)
	if section == "" {
		section = fragment
	}
	p := findPage(pages, id)
	if p == nil {
		return Answer{}, fmt.Errorf("no page %q; call %s with no arguments for the list", page, r.Tool)
	}
	raw, err := docs.FS.ReadFile(p.Path)
	if err != nil {
		return Answer{}, fmt.Errorf("read %s: %w", p.Path, err)
	}
	body := FillPlaceholder(stripFrontMatter(string(raw)), base)

	var hdr strings.Builder
	fmt.Fprintf(&hdr, "Page %s (%s), from the %s. A link to another page, such as tokens.md or "+
		"../operator/auth.md, names a page %s reads.\n", p.ID, base+p.URL, p.Guide, r.Tool)
	if r.Variables != "" {
		fmt.Fprintf(&hdr, "On this access point: %s\n", r.Variables)
	}
	hdr.WriteString("\n")

	limit := r.MaxBytes
	if limit <= 0 {
		limit = MaxBytes
	}
	a := Answer{Page: p.ID, Title: p.Title, URL: base + p.URL}
	switch {
	case section != "":
		text, ok := Section(body, section)
		if !ok {
			return Answer{}, fmt.Errorf("page %s has no section %q; its headings are:\n%s", p.ID, section, Outline(body))
		}
		a.Section = section
		a.Content, a.Truncated = truncate(text, limit)
		a.Text = hdr.String() + a.Content
	case len(body) > limit:
		a.Outline = Outline(body)
		a.Truncated = true
		a.Text = hdr.String() + fmt.Sprintf("This page is %d KB, too long to return whole. "+
			"Pass section with one of its headings:\n\n", len(body)/1024) + a.Outline
	default:
		a.Content = body
		a.Text = hdr.String() + body
	}
	return a, nil
}

func index(pages []Page, base, tool string) Answer {
	var b strings.Builder
	fmt.Fprintf(&b, "The guides (call %s with page to read one):\n", tool)
	a := Answer{Pages: make([]PageRef, 0, len(pages))}
	guide := ""
	for _, p := range pages {
		if p.Guide != guide {
			guide = p.Guide
			fmt.Fprintf(&b, "\n%s\n", guide)
		}
		fmt.Fprintf(&b, "- %s -- %s\n", p.ID, p.Title)
		a.Pages = append(a.Pages, PageRef{Page: p.ID, Title: p.Title, Audience: p.Audience, URL: base + p.URL})
	}
	a.Text = b.String()
	return a
}

func search(pages []Page, query string, limit int, base string) Answer {
	q := strings.ToLower(query)
	a := Answer{Query: query, Matches: []Match{}}
	var b strings.Builder
	for _, p := range pages {
		raw, err := docs.FS.ReadFile(p.Path)
		if err != nil {
			continue
		}
		body := FillPlaceholder(stripFrontMatter(string(raw)), base)
		section := p.Title
		walkLines(body, func(_ int, line string, fenced bool) {
			if !fenced {
				if lvl, text := headingOf(line); lvl > 0 {
					section = text
				}
			}
			if !strings.Contains(strings.ToLower(line), q) {
				return
			}
			a.Total++
			if len(a.Matches) >= limit {
				return
			}
			text := strings.TrimSpace(line)
			if len(text) > 240 {
				text = text[:240] + "..."
			}
			a.Matches = append(a.Matches, Match{Page: p.ID, Title: p.Title, Section: section, Line: text})
			fmt.Fprintf(&b, "- %s § %s: %s\n", p.ID, section, text)
		})
	}
	head := fmt.Sprintf("%d matches for %q", a.Total, query)
	if a.Total > len(a.Matches) {
		head += fmt.Sprintf(" (first %d shown; narrow the query or raise max_results)", len(a.Matches))
	}
	if a.Total == 0 {
		head += "; ask for the list of pages instead"
	}
	a.Text = head + "\n" + b.String()
	return a
}
