// Package openapispec holds the REST API's OpenAPI document and the
// smaller views of it served to agents.
//
// The document is over half a megabyte, which is more than an agent can
// usefully read to find one endpoint. Index is a short listing of every
// operation, and Group is one path group's operations as a standalone
// OpenAPI document carrying only the schemas those operations use.
//
// Groups are the first segment of the path, not the operation tags:
// most operations carry no tag, and every path has a first segment.
//
// It is its own package because both the HTTP server, which serves the
// document at /openapi.json, and the MCP server, which serves the slices
// as resources, need it, and the HTTP server imports the MCP server.
package openapispec

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// document is the served OpenAPI document. It lives in a file rather
// than a Go string literal so that a change to it shows up as a diff of
// the document, can be validated and linted as a document, and can be
// read by anything that reads OpenAPI.
//
//go:embed openapi.json
var document []byte

// Document returns the embedded document. The caller must not modify
// the returned slice.
func Document() []byte {
	return document
}

// OAuth2URLs are the endpoints the document's OAuth2 security scheme
// names. The embedded document names the /mcp/oauth2/ spelling, which a
// server without MCP OAuth2 does not route, so a server points them at
// what it does route.
type OAuth2URLs struct {
	Authorize string
	Token     string
}

// SetOAuth2URLs points doc's OAuth2 authorization-code flow at u. A
// document without that flow is left unchanged.
func SetOAuth2URLs(doc map[string]any, u OAuth2URLs) {
	flow, ok := nestedMap(doc, "components", "securitySchemes", "oauth2", "flows", "authorizationCode")
	if !ok {
		return
	}
	flow["authorizationUrl"] = u.Authorize
	flow["tokenUrl"] = u.Token
}

// nestedMap walks m through the named keys, each of which must hold an
// object.
func nestedMap(m map[string]any, keys ...string) (map[string]any, bool) {
	for _, k := range keys {
		next, ok := m[k].(map[string]any)
		if !ok {
			return nil, false
		}
		m = next
	}
	return m, true
}

// httpMethods are the operation keys of a path item, in the order the
// index lists them.
var httpMethods = []string{"get", "put", "post", "patch", "delete", "options", "head", "trace"}

// GroupOf is the group a path belongs to: its first segment.
func GroupOf(path string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	return seg
}

// UnknownGroupError is returned for a group the document does not have.
type UnknownGroupError struct {
	Name  string
	Valid []string
}

func (e *UnknownGroupError) Error() string {
	return fmt.Sprintf("no OpenAPI path group %q; valid groups: %s", e.Name, strings.Join(e.Valid, ", "))
}

// sliced is everything derived from the document, computed once.
type sliced struct {
	doc    map[string]any
	groups []string            // sorted
	paths  map[string][]string // group -> sorted paths
	// slices holds each group's standalone document. Shared and never
	// modified; GroupWith copies what it changes.
	slices  map[string]map[string]any
	encoded map[string][]byte
	index   string
	err     error
}

var load = sync.OnceValue(func() *sliced {
	s := &sliced{
		paths:   map[string][]string{},
		slices:  map[string]map[string]any{},
		encoded: map[string][]byte{},
	}
	if err := json.Unmarshal(document, &s.doc); err != nil {
		s.err = fmt.Errorf("parse OpenAPI document: %w", err)
		return s
	}
	paths, _ := s.doc["paths"].(map[string]any)
	for p := range paths {
		g := GroupOf(p)
		s.paths[g] = append(s.paths[g], p)
	}
	for g, ps := range s.paths {
		sort.Strings(ps)
		s.groups = append(s.groups, g)
	}
	sort.Strings(s.groups)

	for _, g := range s.groups {
		slice := s.slice(g)
		b, err := encode(slice)
		if err != nil {
			s.err = fmt.Errorf("encode group %s: %w", g, err)
			return s
		}
		s.slices[g] = slice
		s.encoded[g] = b
	}
	s.index = s.buildIndex()
	return s
})

// Groups lists the path groups, sorted.
func Groups() []string {
	return append([]string(nil), load().groups...)
}

// GroupPaths lists one group's paths, sorted.
func GroupPaths(group string) []string {
	return append([]string(nil), load().paths[group]...)
}

// Index is a Markdown listing of every operation by group.
func Index() (string, error) {
	s := load()
	if s.err != nil {
		return "", s.err
	}
	return s.index, nil
}

// Group returns one group's standalone OpenAPI document, as embedded.
// The caller must not modify the returned slice.
func Group(name string) ([]byte, error) {
	s := load()
	if s.err != nil {
		return nil, s.err
	}
	b, ok := s.encoded[name]
	if !ok {
		return nil, &UnknownGroupError{Name: name, Valid: Groups()}
	}
	return b, nil
}

// GroupWith is Group with the OAuth2 security scheme pointed at u.
func GroupWith(name string, u OAuth2URLs) ([]byte, error) {
	s := load()
	if s.err != nil {
		return nil, s.err
	}
	shared, ok := s.slices[name]
	if !ok {
		return nil, &UnknownGroupError{Name: name, Valid: Groups()}
	}
	// The slice is shared, so copy the spine down to the security
	// schemes and replace those with a deep copy before editing.
	doc := make(map[string]any, len(shared))
	for k, v := range shared {
		doc[k] = v
	}
	comps, _ := shared["components"].(map[string]any)
	newComps := make(map[string]any, len(comps))
	for k, v := range comps {
		newComps[k] = v
	}
	if schemes, ok := comps["securitySchemes"]; ok {
		raw, err := json.Marshal(schemes)
		if err != nil {
			return nil, err
		}
		var copied map[string]any
		if err := json.Unmarshal(raw, &copied); err != nil {
			return nil, err
		}
		newComps["securitySchemes"] = copied
	}
	doc["components"] = newComps
	SetOAuth2URLs(doc, u)
	return encode(doc)
}

// encode writes compact JSON without escaping <, > and &, which appear in
// descriptions.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// slice builds group g's standalone document: the document's top-level
// fields other than paths, components and tags; g's paths; the
// components those paths reference, transitively; every security scheme;
// and the tags g's operations use.
func (s *sliced) slice(g string) map[string]any {
	out := map[string]any{}
	for k, v := range s.doc {
		switch k {
		case "paths", "components", "tags":
		default:
			out[k] = v
		}
	}

	allPaths, _ := s.doc["paths"].(map[string]any)
	paths := map[string]any{}
	for _, p := range s.paths[g] {
		paths[p] = allPaths[p]
	}
	out["paths"] = paths

	comps, _ := s.doc["components"].(map[string]any)
	newComps := map[string]any{}
	if schemes, ok := comps["securitySchemes"]; ok {
		newComps["securitySchemes"] = schemes
	}

	// Follow every local component reference, starting from the paths
	// and continuing through whatever the referenced components refer to.
	seen := map[string]bool{}
	var queue []string
	collectRefs(paths, func(ref string) {
		if !seen[ref] {
			seen[ref] = true
			queue = append(queue, ref)
		}
	})
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		kind, name, ok := componentRef(ref)
		if !ok {
			continue
		}
		section, _ := comps[kind].(map[string]any)
		target, ok := section[name]
		if !ok {
			continue
		}
		dst, _ := newComps[kind].(map[string]any)
		if dst == nil {
			dst = map[string]any{}
			newComps[kind] = dst
		}
		dst[name] = target
		collectRefs(target, func(r string) {
			if !seen[r] {
				seen[r] = true
				queue = append(queue, r)
			}
		})
	}
	out["components"] = newComps

	if tags, ok := s.doc["tags"].([]any); ok {
		used := map[string]bool{}
		for _, p := range s.paths[g] {
			item, _ := allPaths[p].(map[string]any)
			for _, m := range httpMethods {
				op, _ := item[m].(map[string]any)
				ts, _ := op["tags"].([]any)
				for _, t := range ts {
					if name, ok := t.(string); ok {
						used[name] = true
					}
				}
			}
		}
		var keep []any
		for _, t := range tags {
			tm, _ := t.(map[string]any)
			if name, _ := tm["name"].(string); used[name] {
				keep = append(keep, t)
			}
		}
		if len(keep) > 0 {
			out["tags"] = keep
		}
	}
	return out
}

// componentRef splits "#/components/<kind>/<name>".
func componentRef(ref string) (kind, name string, ok bool) {
	rest, ok := strings.CutPrefix(ref, "#/components/")
	if !ok {
		return "", "", false
	}
	kind, name, ok = strings.Cut(rest, "/")
	if !ok || strings.Contains(name, "/") {
		return "", "", false
	}
	return kind, unescapePointer(name), true
}

// unescapePointer undoes JSON Pointer escaping (RFC 6901).
func unescapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
}

// collectRefs calls f with every "$ref" string anywhere under v.
func collectRefs(v any, f func(string)) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if k == "$ref" {
				if ref, ok := child.(string); ok {
					f(ref)
				}
				continue
			}
			collectRefs(child, f)
		}
	case []any:
		for _, child := range t {
			collectRefs(child, f)
		}
	}
}

// buildIndex lists each group's operations, one line each.
func (s *sliced) buildIndex() string {
	var b strings.Builder
	paths, _ := s.doc["paths"].(map[string]any)
	b.WriteString("# REST API path groups\n\n")
	b.WriteString("Paths are relative to /api/v1. Read one group as a standalone OpenAPI " +
		"document, with the schemas its paths use, at openapi://group/{group}. " +
		"The whole document is GET /openapi.json.\n")
	for _, g := range s.groups {
		fmt.Fprintf(&b, "\n## %s\n", g)
		for _, p := range s.paths[g] {
			item, _ := paths[p].(map[string]any)
			for _, m := range httpMethods {
				op, ok := item[m].(map[string]any)
				if !ok {
					continue
				}
				summary, _ := op["summary"].(string)
				fmt.Fprintf(&b, "- %s %s", strings.ToUpper(m), p)
				if summary = strings.Join(strings.Fields(summary), " "); summary != "" {
					fmt.Fprintf(&b, " -- %s", summary)
				}
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}
