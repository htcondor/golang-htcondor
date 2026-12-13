package htcondor

import (
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// The value of a SetAttribute is expression text that the schedd parses in
// the old ClassAd syntax. In a string literal there, a backslash is an
// ordinary character unless a double quote follows it, so "C:\temp" is the
// seven characters C:\temp and "a\"b" is a"b. A backslash ending the string
// is kept too, when the closing quote ends the value: "C:\" is C:\.
// condor_submit and condor_qedit write their values this way, and so does
// everything here that turns a value into SetAttribute text.
//
// The old syntax has no spelling for a newline: the text carries the
// character itself, and the schedd will not write a value holding one to
// its job queue log. A newline is sent as the two characters \n instead,
// which is what the schedd stored for one before these values were written
// in old syntax.

// setAttributeText is expr as the value of a SetAttribute: the old-syntax
// text the schedd reads back as expr. condor_submit sends the same text for
// a job ad's attributes.
func setAttributeText(expr *classad.Expr) string {
	return escapeNewlines(expr.UnparseOld())
}

// QuoteSetAttributeString quotes s as a string-valued value for
// Schedd.EditJob, Schedd.EditJobs and QmgmtConnection.SetAttribute, whose
// values are old-syntax ClassAd text: the schedd stores s exactly, except
// that a newline is stored as the two characters \n (see above).
//
// It differs from QuoteClassAdString, which writes a new-syntax literal for
// an expression this library parses before sending, such as a query
// constraint: there a backslash is written as two.
func QuoteSetAttributeString(s string) string {
	return escapeNewlines(string(ast.AppendQuoteStringOld(nil, s)))
}

// escapeNewlines replaces each newline in old-syntax text with \n. A newline
// can only appear inside a string literal, so nothing else changes.
func escapeNewlines(text string) string {
	if !strings.Contains(text, "\n") {
		return text
	}
	return strings.ReplaceAll(text, "\n", `\n`)
}
