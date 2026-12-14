package scim

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/ast"
)

// The SCIM filter subset (RFC 7644 section 3.4.2.2): eq, ne, co, sw and pr
// over a fixed set of attributes per resource, combined with and, or,
// not ( ... ) and parentheses. Everything else is 400 invalidFilter naming
// the construct.

const (
	// maxFilterLen bounds a filter's text.
	maxFilterLen = 4096
	// maxFilterDepth bounds its nesting: every and, or, not and pair of
	// parentheses is a level.
	maxFilterDepth = 32
)

// attrKind is the SCIM type of a filterable attribute.
type attrKind int

const (
	kindString attrKind = iota
	kindBool
)

// filterAttr is one filterable attribute and where it lives in a record.
type filterAttr struct {
	// name is the SCIM attribute name, as error messages and the JSON
	// representation spell it.
	name string
	kind attrKind
	// ext is set for an attribute of the resource's extension schema.
	ext bool
	// eqAttr is the record attribute eq and ne compare, and eqValue
	// turns the filter's value into that attribute's value.
	eqAttr  string
	eqValue func(string) string
	// subAttr is the record attribute co, sw and pr read.
	subAttr string
	// legacyAttr, when set, is the name eqAttr and subAttr had before; a
	// record that does not carry the current name is compared on it.
	legacyAttr string
	// enabled marks the Enabled flag, which is a boolean the schedd
	// writes as 0 or 1 and whose absence means true.
	enabled bool
}

// resourceSpec is the filterable attributes of one resource type.
type resourceSpec struct {
	resource string // "User" or "Group"
	core     string // the core schema URN
	ext      string // the extension schema URN
	attrs    map[string]*filterAttr
}

func userFilterSpec(domain string) *resourceSpec {
	id := &filterAttr{
		name: "userName", kind: kindString,
		eqAttr: "User", eqValue: func(v string) string { return v + "@" + domain },
		subAttr: "Owner",
	}
	idAttr := *id
	idAttr.name = "id"
	return &resourceSpec{
		resource: "User",
		core:     SchemaUser,
		ext:      SchemaUserExtension,
		attrs: map[string]*filterAttr{
			"id":       &idAttr,
			"username": id,
			"externalid": {name: "externalId", kind: kindString, eqAttr: AttrExternalID, subAttr: AttrExternalID,
				legacyAttr: legacyAttrExternalID},
			"active":        {name: "active", kind: kindBool, enabled: true},
			"disablereason": {name: "disableReason", kind: kindString, ext: true, eqAttr: "DisableReason", subAttr: "DisableReason"},
		},
	}
}

func groupFilterSpec() *resourceSpec {
	return &resourceSpec{
		resource: "Group",
		core:     SchemaGroup,
		ext:      SchemaGroupExtension,
		attrs: map[string]*filterAttr{
			"id":            {name: "id", kind: kindString, eqAttr: "Name", subAttr: "Name"},
			"displayname":   {name: "displayName", kind: kindString, eqAttr: "Name", subAttr: "Name"},
			"enabled":       {name: "enabled", kind: kindBool, ext: true, enabled: true},
			"disablereason": {name: "disableReason", kind: kindString, ext: true, eqAttr: "DisableReason", subAttr: "DisableReason"},
			// type is "project" or "access"; the records groups set it on
			// the ads they evaluate the filter on.
			"type": {name: "type", kind: kindString, ext: true, eqAttr: groupTypeAttr, subAttr: groupTypeAttr},
		},
	}
}

// filterNode is a parsed filter.
type filterNode interface{ isFilterNode() }

type cmpNode struct {
	attr  *filterAttr
	op    string // eq, ne, co, sw, pr
	str   string
	boolV bool
}

type logicNode struct {
	op          string // and, or
	left, right filterNode
}

type notNode struct{ x filterNode }

func (*cmpNode) isFilterNode()   {}
func (*logicNode) isFilterNode() {}
func (*notNode) isFilterNode()   {}

func invalidFilter(format string, args ...any) *Error {
	return errorf(http.StatusBadRequest, ScimTypeInvalidFilter, format, args...)
}

// token is one lexical element of a filter.
type token struct {
	kind  tokKind
	text  string // the word, or a string literal's decoded value
	pos   int
	quote bool // a string literal
}

type tokKind int

const (
	tokWord tokKind = iota
	tokString
	tokLParen
	tokRParen
	tokLBracket
	tokRBracket
	tokEOF
)

func lexFilter(s string) ([]token, *Error) {
	var out []token
	i := 0
	for i < len(s) {
		c := s[i]
		switch c {
		case ' ', '\t', '\n', '\r':
			i++
		case '(':
			out = append(out, token{kind: tokLParen, text: "(", pos: i})
			i++
		case ')':
			out = append(out, token{kind: tokRParen, text: ")", pos: i})
			i++
		case '[':
			out = append(out, token{kind: tokLBracket, text: "[", pos: i})
			i++
		case ']':
			out = append(out, token{kind: tokRBracket, text: "]", pos: i})
			i++
		case '"':
			start := i
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' {
					i++
				}
				i++
			}
			if i >= len(s) {
				return nil, invalidFilter("unterminated string starting at offset %d", start)
			}
			i++
			val, err := strconv.Unquote(s[start:i])
			if err != nil {
				return nil, invalidFilter("string at offset %d is not a valid JSON string", start)
			}
			out = append(out, token{kind: tokString, text: val, pos: start, quote: true})
		default:
			start := i
			for i < len(s) && !strings.ContainsRune(" \t\n\r()[]\"", rune(s[i])) {
				i++
			}
			out = append(out, token{kind: tokWord, text: s[start:i], pos: start})
		}
	}
	out = append(out, token{kind: tokEOF, pos: len(s)})
	return out, nil
}

type filterParser struct {
	toks []token
	i    int
	spec *resourceSpec
}

// parseFilter parses a SCIM filter for spec's resource.
func parseFilter(s string, spec *resourceSpec) (filterNode, *Error) {
	if len(s) > maxFilterLen {
		return nil, invalidFilter("the filter is longer than %d bytes", maxFilterLen)
	}
	if strings.TrimSpace(s) == "" {
		return nil, invalidFilter("the filter is empty")
	}
	toks, err := lexFilter(s)
	if err != nil {
		return nil, err
	}
	p := &filterParser{toks: toks, spec: spec}
	n, err := p.parseOr(0)
	if err != nil {
		return nil, err
	}
	if t := p.peek(); t.kind != tokEOF {
		return nil, invalidFilter("unexpected %q at offset %d", t.text, t.pos)
	}
	return n, nil
}

func (p *filterParser) peek() token { return p.toks[p.i] }
func (p *filterParser) next() token { t := p.toks[p.i]; p.i++; return t }

func isKeyword(t token, kw string) bool {
	return t.kind == tokWord && strings.EqualFold(t.text, kw)
}

func (p *filterParser) parseOr(depth int) (filterNode, *Error) {
	left, err := p.parseAnd(depth)
	if err != nil {
		return nil, err
	}
	for isKeyword(p.peek(), "or") {
		p.next()
		if depth+1 > maxFilterDepth {
			return nil, invalidFilter("the filter nests deeper than %d levels", maxFilterDepth)
		}
		right, err := p.parseAnd(depth + 1)
		if err != nil {
			return nil, err
		}
		left = &logicNode{op: "or", left: left, right: right}
		depth++
	}
	return left, nil
}

func (p *filterParser) parseAnd(depth int) (filterNode, *Error) {
	left, err := p.parseUnary(depth)
	if err != nil {
		return nil, err
	}
	for isKeyword(p.peek(), "and") {
		p.next()
		if depth+1 > maxFilterDepth {
			return nil, invalidFilter("the filter nests deeper than %d levels", maxFilterDepth)
		}
		right, err := p.parseUnary(depth + 1)
		if err != nil {
			return nil, err
		}
		left = &logicNode{op: "and", left: left, right: right}
		depth++
	}
	return left, nil
}

func (p *filterParser) parseUnary(depth int) (filterNode, *Error) {
	if depth > maxFilterDepth {
		return nil, invalidFilter("the filter nests deeper than %d levels", maxFilterDepth)
	}
	t := p.peek()
	switch {
	case isKeyword(t, "not"):
		p.next()
		if p.peek().kind != tokLParen {
			return nil, invalidFilter("\"not\" at offset %d must be followed by a parenthesised filter", t.pos)
		}
		x, err := p.parenthesised(depth + 1)
		if err != nil {
			return nil, err
		}
		return &notNode{x: x}, nil
	case t.kind == tokLParen:
		return p.parenthesised(depth + 1)
	case t.kind == tokWord:
		return p.parseComparison()
	case t.kind == tokEOF:
		return nil, invalidFilter("the filter ends where an expression was expected")
	default:
		return nil, invalidFilter("unexpected %q at offset %d", t.text, t.pos)
	}
}

func (p *filterParser) parenthesised(depth int) (filterNode, *Error) {
	if depth > maxFilterDepth {
		return nil, invalidFilter("the filter nests deeper than %d levels", maxFilterDepth)
	}
	open := p.next()
	n, err := p.parseOr(depth)
	if err != nil {
		return nil, err
	}
	if p.peek().kind != tokRParen {
		return nil, invalidFilter("the parenthesis at offset %d is not closed", open.pos)
	}
	p.next()
	return n, nil
}

// resolveAttr maps an attribute path to a filterable attribute, accepting
// the core or extension schema URN as a prefix.
func (p *filterParser) resolveAttr(path string, pos int) (*filterAttr, *Error) {
	name := path
	ext := false
	lower := strings.ToLower(path)
	switch {
	case strings.HasPrefix(lower, strings.ToLower(p.spec.ext)+":"):
		name = path[len(p.spec.ext)+1:]
		ext = true
	case strings.HasPrefix(lower, strings.ToLower(p.spec.core)+":"):
		name = path[len(p.spec.core)+1:]
	case strings.HasPrefix(lower, "urn:"):
		return nil, invalidFilter("attribute %q at offset %d is not in a schema this server filters on", path, pos)
	}
	if strings.Contains(name, ".") {
		return nil, invalidFilter("sub-attribute %q at offset %d is not supported in filters", path, pos)
	}
	a, ok := p.spec.attrs[strings.ToLower(name)]
	if !ok || a.ext != ext {
		if ok && a.ext && !ext {
			// The extension's attributes are unique names here, so the
			// short form is accepted too.
			return a, nil
		}
		return nil, invalidFilter("attribute %q at offset %d is not filterable; %s filters support %s",
			path, pos, p.spec.resource, p.spec.attrList())
	}
	return a, nil
}

func (s *resourceSpec) attrList() string {
	switch s.resource {
	case "User":
		return "id, userName, externalId, active and the extension's disableReason"
	default:
		return "id, displayName and the extension's enabled and disableReason"
	}
}

func (p *filterParser) parseComparison() (filterNode, *Error) {
	at := p.next()
	if p.peek().kind == tokLBracket {
		return nil, invalidFilter("value path %q[...] at offset %d is not supported", at.text, at.pos)
	}
	attr, err := p.resolveAttr(at.text, at.pos)
	if err != nil {
		return nil, err
	}
	opTok := p.next()
	if opTok.kind != tokWord {
		return nil, invalidFilter("expected an operator after %q at offset %d", at.text, opTok.pos)
	}
	op := strings.ToLower(opTok.text)
	switch op {
	case "pr":
		return &cmpNode{attr: attr, op: op}, nil
	case "eq", "ne", "co", "sw":
	case "gt", "ge", "lt", "le", "ew":
		return nil, invalidFilter("operator %q at offset %d is not supported; use eq, ne, co, sw or pr", opTok.text, opTok.pos)
	default:
		return nil, invalidFilter("unknown operator %q at offset %d", opTok.text, opTok.pos)
	}
	val := p.next()
	n := &cmpNode{attr: attr, op: op}
	switch attr.kind {
	case kindBool:
		if op != "eq" && op != "ne" {
			return nil, invalidFilter("%s supports eq, ne and pr, not %q", attr.name, opTok.text)
		}
		if val.kind != tokWord || (!strings.EqualFold(val.text, "true") && !strings.EqualFold(val.text, "false")) {
			return nil, invalidFilter("%s compares with true or false, at offset %d", attr.name, val.pos)
		}
		n.boolV = strings.EqualFold(val.text, "true")
	default:
		if val.kind != tokString {
			return nil, invalidFilter("%s compares with a string, at offset %d", attr.name, val.pos)
		}
		if err := checkFilterString(val.text); err != nil {
			return nil, invalidFilter("the string at offset %d %s", val.pos, err.Error())
		}
		n.str = val.text
	}
	return n, nil
}

// checkFilterString refuses a value that cannot travel to the schedd intact.
// Constraints reach it in old-ClassAd syntax, which has no escape for a
// backslash or a control character.
func checkFilterString(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("is not valid UTF-8")
	}
	for _, r := range s {
		if r == '\\' {
			return fmt.Errorf("contains a backslash, which filters do not support")
		}
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("contains a control character")
		}
	}
	return nil
}

// toClassAd translates a parsed filter to a ClassAd expression whose every
// comparison is true or false, never undefined.
func toClassAd(n filterNode) string {
	switch n := n.(type) {
	case *logicNode:
		op := "&&"
		if n.op == "or" {
			op = "||"
		}
		return "(" + toClassAd(n.left) + " " + op + " " + toClassAd(n.right) + ")"
	case *notNode:
		return "!(" + toClassAd(n.x) + ")"
	case *cmpNode:
		return cmpToClassAd(n)
	}
	return "false"
}

func cmpToClassAd(n *cmpNode) string {
	a := n.attr
	emptyCompare := (n.op == "eq" || n.op == "ne") && n.str == ""
	if a.legacyAttr != "" && !a.enabled && !emptyCompare {
		// The current name where the record carries it, else the old one.
		cur, old := *a, *a
		cur.legacyAttr, old.legacyAttr = "", ""
		old.eqAttr, old.subAttr = a.legacyAttr, a.legacyAttr
		pos := *n
		if pos.op == "ne" {
			pos.op = "eq"
		}
		pos.attr = &cur
		e := cmpToClassAd(&pos)
		pos.attr = &old
		e = "(" + e + " || (" + a.eqAttr + " =?= undefined && " + cmpToClassAd(&pos) + "))"
		if n.op == "ne" {
			return "!" + e
		}
		return e
	}
	if a.enabled {
		disabled := "(Enabled =?= false || Enabled =?= 0)"
		switch {
		case n.op == "pr":
			return "true"
		case (n.op == "eq") == n.boolV:
			return "!" + disabled
		default:
			return disabled
		}
	}
	switch n.op {
	case "pr":
		return "(isString(" + a.subAttr + ") && " + a.subAttr + " != \"\")"
	case "eq", "ne":
		if n.str == "" {
			// An empty attribute is not served, so nothing equals "".
			if n.op == "eq" {
				return "false"
			}
			return "true"
		}
		v := n.str
		if a.eqValue != nil {
			v = a.eqValue(v)
		}
		e := "(isString(" + a.eqAttr + ") && " + a.eqAttr + " == " + ast.QuoteString(v) + ")"
		if n.op == "ne" {
			return "!" + e
		}
		return e
	case "co", "sw":
		if n.str == "" {
			return "(isString(" + a.subAttr + ") && " + a.subAttr + " != \"\")"
		}
		re := literalPattern(n.str)
		if n.op == "sw" {
			re = "^" + re
		}
		return "(isString(" + a.subAttr + ") && regexp(" + ast.QuoteString(re) + ", " + a.subAttr + "))"
	}
	return "false"
}

// literalPattern is a regular expression matching s literally, with ASCII
// letters matched in either case. Case is spelled out as [aA] rather than
// left to a case-insensitive flag, because the two engines that run it
// (golang classads' Go regexp, libclassad's PCRE2) fold non-ASCII letters
// differently, and ClassAd's == folds ASCII only. Every other
// metacharacter is escaped, so a value is only ever compared.
func literalPattern(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteString("[" + string(r) + string(r-'a'+'A') + "]")
		case r >= 'A' && r <= 'Z':
			b.WriteString("[" + string(r-'A'+'a') + string(r) + "]")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return b.String()
}

// asciiLower lower-cases ASCII letters only: the case-insensitivity ClassAd's
// == and the patterns above give.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}

// matchJSON evaluates a parsed filter against a resource's SCIM
// representation, by RFC 7644's rules: every string attribute here is
// caseExact false (folding ASCII letters only, as the translation does), and
// an attribute that is absent equals nothing.
func matchJSON(n filterNode, res map[string]any, extURN string) bool {
	switch n := n.(type) {
	case *logicNode:
		if n.op == "and" {
			return matchJSON(n.left, res, extURN) && matchJSON(n.right, res, extURN)
		}
		return matchJSON(n.left, res, extURN) || matchJSON(n.right, res, extURN)
	case *notNode:
		return !matchJSON(n.x, res, extURN)
	case *cmpNode:
		src := res
		if n.attr.ext {
			ext, _ := res[extURN].(map[string]any)
			src = ext
		}
		var v any
		if src != nil {
			v = src[n.attr.name]
		}
		if n.attr.kind == kindBool {
			b, ok := v.(bool)
			if n.op == "pr" {
				return ok
			}
			eq := ok && b == n.boolV
			if n.op == "eq" {
				return eq
			}
			return !eq
		}
		s, ok := v.(string)
		ok = ok && s != ""
		switch n.op {
		case "pr":
			return ok
		case "eq":
			return ok && asciiLower(s) == asciiLower(n.str)
		case "ne":
			return !ok || asciiLower(s) != asciiLower(n.str)
		case "co":
			return ok && strings.Contains(asciiLower(s), asciiLower(n.str))
		case "sw":
			return ok && strings.HasPrefix(asciiLower(s), asciiLower(n.str))
		}
	}
	return false
}
