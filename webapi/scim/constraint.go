package scim

import (
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"
)

// The constraint= extension: a raw ClassAd expression from an administrator,
// evaluated against the records as stored. It is held to the rules
// htcondordb applies to a row policy (table-acl section 5.6): pure and
// deterministic built-ins only, nothing outside the row, bounded in size and
// depth.

const (
	// maxConstraintLen bounds a constraint's text.
	maxConstraintLen = 4096
	// maxConstraintDepth is libclassad's evaluator recursion cap, the
	// tighter of the two engines'.
	maxConstraintDepth = 400
)

// pureFunctions are the built-in ClassAd functions a constraint may call:
// those whose result depends only on their arguments. Names are lower case;
// ClassAd function names are case-insensitive.
//
// Absent on purpose: time and random (clock and randomness), formatTime
// (the clock when called with no time, and the host's time zone either
// way), eval (the expression it runs is not known when the constraint is
// checked), countMatches and evalInEachContext (they evaluate against other
// ads), and every name not here, which includes user-defined functions.
var pureFunctions = map[string]bool{
	"ifthenelse": true, "strcat": true, "substr": true, "size": true,
	"tolower": true, "toupper": true, "floor": true, "ceiling": true,
	"ceil": true, "round": true, "int": true, "real": true, "string": true,
	"bool": true, "isundefined": true, "iserror": true, "isstring": true,
	"isinteger": true, "isreal": true, "isboolean": true, "islist": true,
	"isclassad": true, "member": true, "identicalmember": true,
	"anycompare": true, "allcompare": true, "stringlistmember": true,
	"stringlistimember": true, "stringlistsize": true, "stringlistsum": true,
	"stringlistavg": true, "stringlistmin": true, "stringlistmax": true,
	"stringlistsintersect": true, "stringlistsubsetmatch": true,
	"stringlistregexpmember": true, "regexp": true, "regexps": true,
	"regexpmember": true, "replace": true, "replaceall": true, "pow": true,
	"quantize": true, "sum": true, "avg": true, "min": true, "max": true,
	"join": true, "split": true, "splitusername": true, "splitslotname": true,
	"strcmp": true, "stricmp": true, "versioncmp": true,
	"version_in_range": true, "versionge": true, "versiongt": true,
	"versionle": true, "versionlt": true, "versioneq": true, "interval": true,
	"unparse": true,
}

// clockAttributes are attribute names HTCondor evaluates to the current time.
var clockAttributes = map[string]bool{"currenttime": true}

// parseConstraint parses and checks a constraint, returning its text as the
// ClassAd library prints it.
func parseConstraint(s string) (string, *Error) {
	if len(s) > maxConstraintLen {
		return "", invalidFilter("the constraint is longer than %d bytes", maxConstraintLen)
	}
	if strings.TrimSpace(s) == "" {
		return "", invalidFilter("the constraint is empty")
	}
	expr, err := classad.ParseExpr(s)
	if err != nil {
		return "", invalidFilter("the constraint does not parse: %v", err)
	}
	if e := checkPure(expr.AST(), 0); e != nil {
		return "", e
	}
	return expr.String(), nil
}

// checkPure walks a constraint and refuses any construct outside the rules.
func checkPure(n ast.Expr, depth int) *Error {
	if depth > maxConstraintDepth {
		return invalidFilter("the constraint nests deeper than %d levels", maxConstraintDepth)
	}
	kids, err := pureChildren(n)
	if err != nil {
		return err
	}
	for _, k := range kids {
		if err := checkPure(k, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// pureChildren checks one node and returns the expressions under it.
func pureChildren(n ast.Expr) ([]ast.Expr, *Error) {
	switch n := n.(type) {
	case nil, *ast.IntegerLiteral, *ast.RealLiteral, *ast.StringLiteral, *ast.BooleanLiteral,
		*ast.UndefinedLiteral, *ast.ErrorLiteral:
		return nil, nil
	case *ast.AttributeReference:
		return nil, checkAttrRef(n)
	case *ast.BinaryOp:
		return []ast.Expr{n.Left, n.Right}, nil
	case *ast.UnaryOp:
		return []ast.Expr{n.Expr}, nil
	case *ast.ParenExpr:
		return []ast.Expr{n.Inner}, nil
	case *ast.ListLiteral:
		return n.Elements, nil
	case *ast.RecordLiteral:
		return adValues(n.ClassAd), nil
	case *ast.ClassAd:
		return adValues(n), nil
	case *ast.ConditionalExpr:
		return []ast.Expr{n.Condition, n.TrueExpr, n.FalseExpr}, nil
	case *ast.ElvisExpr:
		return []ast.Expr{n.Left, n.Right}, nil
	case *ast.SelectExpr:
		return []ast.Expr{n.Record}, nil
	case *ast.SubscriptExpr:
		return []ast.Expr{n.Container, n.Index}, nil
	case *ast.FunctionCall:
		if !pureFunctions[strings.ToLower(n.Name)] {
			return nil, invalidFilter("the constraint calls %s(), which is not a pure built-in function", n.Name)
		}
		return n.Args, nil
	default:
		return nil, invalidFilter("the constraint uses a construct (%T) that is not allowed", n)
	}
}

func adValues(ad *ast.ClassAd) []ast.Expr {
	if ad == nil {
		return nil
	}
	out := make([]ast.Expr, 0, len(ad.Attributes))
	for _, a := range ad.Attributes {
		out = append(out, a.Value)
	}
	return out
}

// checkAttrRef refuses references outside the row and to the clock.
func checkAttrRef(n *ast.AttributeReference) *Error {
	switch n.Scope {
	case ast.TargetScope:
		return invalidFilter("the constraint refers to TARGET.%s; only the record's own attributes are allowed", n.Name)
	case ast.ParentScope:
		return invalidFilter("the constraint refers to PARENT.%s; only the record's own attributes are allowed", n.Name)
	}
	lower := strings.ToLower(n.Name)
	if lower == "target" || lower == "parent" {
		return invalidFilter("the constraint refers to %s; only the record's own attributes are allowed", n.Name)
	}
	if clockAttributes[lower] {
		return invalidFilter("the constraint refers to %s, which is the clock", n.Name)
	}
	return nil
}
