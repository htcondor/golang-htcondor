// Package displayname is the free-text name a person gives an
// interactive session: a JupyterLab, an app (VS Code, a desktop), a
// browser terminal or a named session.
//
// The name lives on the session's job ad and nowhere else, as the
// custom attribute SessionDisplayName. It is only a label: nothing finds
// a session by it, and it is not the named session's identifier (that
// is the strict name in its JobBatchName, which an SSH gateway parses).
//
// The value reaches the job ad through a line of a generated submit
// file, so it passes through two quoting layers: the submit language,
// which expands macros, and an old-syntax ClassAd string literal. Check
// refuses what neither can carry and SubmitLine writes the rest.
package displayname

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/ast"

	"github.com/htcondor/golang-htcondor/webapi/connectors"
)

// Attr is the job attribute that holds a session's display name.
const Attr = "SessionDisplayName"

// MaxRunes is the longest display name, in characters.
const MaxRunes = 100

// Error is a display name that cannot be used, and why.
type Error struct{ Reason string }

func (e *Error) Error() string { return "display_name " + e.Reason }

// Check trims raw and reports the display name it stands for, or why it
// cannot be one. An empty result means no name.
//
// Refused:
//
//   - more than MaxRunes characters;
//   - a control character, including tab, newline and carriage return,
//     the Unicode line and paragraph separators, and the invisible
//     format characters other than the zero-width joiner and non-joiner
//     (bidirectional controls, zero-width spaces, the byte order mark).
//     The submit file is line-based, so a line break in a value would
//     start a new submit command;
//   - two dollar signs in a row, or a dollar sign followed by a name, or
//     by nothing, and an opening parenthesis: "$$", "$(", "$INT(". Every
//     other dollar sign is escaped as $(DOLLAR). The expander replaces
//     that escape in a last pass that still recognizes macro calls and
//     steps over each one whole, so an escape inside anything shaped
//     like a macro call would stay in the value; and an escaped pair
//     becomes $$(DOLLAR), which it leaves for the startd;
//   - a backslash at the end or directly before a double quote. An
//     old-syntax ClassAd string has no spelling for either: \" is an
//     escaped quote and there is no escape for the backslash;
//   - text that reads as a connector file reference
//     (<service>+gdrive://...). Submit text is searched for those, and
//     each one found is replaced by the name of a fetched file;
//   - text that is not UTF-8.
func Check(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", nil
	}
	if !utf8.ValidString(name) {
		return "", &Error{Reason: "is not valid UTF-8"}
	}
	if n := utf8.RuneCountInString(name); n > MaxRunes {
		return "", &Error{Reason: fmt.Sprintf("is %d characters; the limit is %d", n, MaxRunes)}
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return "", &Error{Reason: "contains a control character or line break"}
		}
		if unicode.Is(unicode.Cf, r) && !joiner(r) {
			return "", &Error{Reason: fmt.Sprintf("contains the invisible formatting character U+%04X", r)}
		}
	}
	if strings.Contains(name, "$$") || macroCall.MatchString(name) {
		return "", &Error{Reason: `contains "$$" or a dollar sign before a parenthesis, such as "$(" or "$INT(", which a submit file cannot carry`}
	}
	if strings.HasSuffix(name, `\`) || strings.Contains(name, `\"`) {
		return "", &Error{Reason: "has a backslash at the end or before a double quote, which a job attribute cannot carry"}
	}
	// The line, as that is what the rewrite searches.
	if connectors.MentionsInputReference(SubmitLine(name)) {
		return "", &Error{Reason: "contains a connector file reference, which a session name cannot carry"}
	}
	return name, nil
}

// joiner reports the zero-width joiner and non-joiner, the two format
// characters ordinary text needs: emoji sequences and several scripts
// are spelled with them.
func joiner(r rune) bool { return r == '\u200c' || r == '\u200d' }

// macroCall is a dollar sign where the submit language's expander sees
// the start of a macro call: "$(", "$NAME(".
var macroCall = regexp.MustCompile(`\$[A-Za-z0-9_]*\(`)

// IsError reports whether err is a refusal from Check.
func IsError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}

// SubmitLine is the submit-file line that puts name on the job ad, or ""
// for no name. name must have come from Check.
//
// The literal is old-syntax (only a double quote is escaped), which is
// what the submit language parses a custom attribute's value as; every
// dollar sign is then written $(DOLLAR), so that nothing in the name is
// expanded as a macro and the job ad carries it as typed.
//
// MY. rather than +: the two mean the same to the submit language, and
// this one cannot be read as continuing the line above.
func SubmitLine(name string) string {
	if name == "" {
		return ""
	}
	lit := string(ast.AppendQuoteStringOld(nil, name))
	lit = strings.ReplaceAll(lit, "$", "$(DOLLAR)")
	return "MY." + Attr + " = " + lit + "\n"
}

// FromAd reads the display name off a job ad, or "" for none.
func FromAd(ad interface {
	EvaluateAttrString(name string) (string, bool)
}) string {
	if ad == nil {
		return ""
	}
	v, _ := ad.EvaluateAttrString(Attr)
	return v
}
