package fuzzsubmit

import (
	"regexp"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/fuzz/internal/unparse"
)

// sameTransformBody reports whether two transform bodies differ only in the
// two spellings sameValue already accepts in an ordinary attribute: a selection
// from a number, `0.A` for `0 .A`, and the sign of an integer zero. The blank
// before a negative number counts too, since sameValue ignores blanks.
//
// sameValue recognizes them in an attribute that IS an expression. A transform
// body is a string holding statements, and as a string it always parses, so
// the expression has to be taken out of it first. Any other difference in the
// text is still reported, even between equal expressions, because the schedd
// parses this text again.
func sameTransformBody(attr, cppVal, goVal string) bool {
	if !strings.HasPrefix(attr, "transformbody_") {
		return false
	}
	cppBody, ok := stringLiteral(cppVal)
	if !ok {
		return false
	}
	goBody, ok := stringLiteral(goVal)
	if !ok {
		return false
	}
	// The separator is onEvictBodySeparator, ASCII RS.
	cppStmts, goStmts := strings.Split(cppBody, "\x1e"), strings.Split(goBody, "\x1e")
	if len(cppStmts) != len(goStmts) {
		return false
	}
	for i, c := range cppStmts {
		g := goStmts[i]
		if c == g {
			continue
		}
		cppTarget, cppExpr, ok := evalSet(c)
		if !ok {
			return false
		}
		goTarget, goExpr, ok := evalSet(g)
		if !ok || cppTarget != goTarget {
			return false
		}
		if !sameBodyExpr(cppExpr, goExpr) {
			return false
		}
	}
	return true
}

func sameBodyExpr(cppExpr, goExpr string) bool {
	g, err := classad.ParseExprOld(goExpr)
	if err != nil {
		return false
	}
	if unparse.SelectorWrittenRaw(goExpr, cppExpr) {
		// `0.A` is not an expression at all, while `0.0.A` is the right one.
		c, err := classad.ParseExprOld(cppExpr)
		return err != nil || c.Equal(g)
	}
	return plainSigns(cppExpr) == plainSigns(goExpr) && equalBarNegatedZero(cppExpr, goExpr)
}

var (
	negatedZero    = regexp.MustCompile(` ?-\s*0($|[^\w.])`)
	negativeNumber = regexp.MustCompile(` -(\d)`)
)

// plainSigns removes what the two unparsers do differently with a sign: every
// minus in front of an integer zero, and the blank C++ writes before the sign
// of a negative number, `! -1` for `!-1`.
func plainSigns(text string) string {
	for {
		next := negatedZero.ReplaceAllString(text, "0$1")
		if next == text {
			return strings.TrimSpace(negativeNumber.ReplaceAllString(text, "-$1"))
		}
		text = next
	}
}

// evalSet splits `EVALSET <attr> <expression>`.
func evalSet(stmt string) (target, expr string, ok bool) {
	rest, ok := strings.CutPrefix(stmt, "EVALSET ")
	if !ok {
		return "", "", false
	}
	return strings.Cut(rest, " ")
}

func stringLiteral(text string) (string, bool) {
	e, err := classad.ParseExpr(text)
	if err != nil || e == nil {
		return "", false
	}
	s, ok := e.AST().(*ast.StringLiteral)
	if !ok {
		return "", false
	}
	return s.Value, true
}
