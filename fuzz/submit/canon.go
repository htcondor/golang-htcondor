// Package fuzzsubmit holds the differential fuzz target comparing the native Go
// submit-file parser against HTCondor's reference C++ SubmitHash
// (src/condor_utils/submit_utils.cpp). See README.md for design and usage.
package fuzzsubmit

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/ast"
	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/fuzz/internal/unparse"
)

// AdKey identifies one ad in a submission. Proc is -1 for the cluster ad.
type AdKey struct {
	Cluster int
	Proc    int
}

func (k AdKey) String() string { return strconv.Itoa(k.Cluster) + "." + strconv.Itoa(k.Proc) }

// Ads is one side's view of a submission: the attributes of each ad it
// produced, keyed by ad.
type Ads struct {
	// ByKey maps an ad to its attributes. Attribute names are kept as the
	// producing side spelled them; lookups must fold case, since ClassAd
	// attribute names are case-insensitive.
	ByKey map[AdKey]map[string]string
	// Truncated is set when the queue statement asked for more procs than the
	// cap, so the two sides must only be compared over the procs present.
	Truncated bool
}

// Keys returns the ad keys in a stable order: the cluster ad first, then procs
// in numeric order.
func (a Ads) Keys() []AdKey {
	keys := make([]AdKey, 0, len(a.ByKey))
	for k := range a.ByKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Cluster != keys[j].Cluster {
			return keys[i].Cluster < keys[j].Cluster
		}
		return keys[i].Proc < keys[j].Proc
	})
	return keys
}

// ParseCanon decodes the oracle's canonical encoding (see oracle/shim.h):
// "#ad <cluster>.<proc>" header lines, then "<Name>\x1f<value>" attribute
// lines, optionally ending with "#truncated".
func ParseCanon(s string) (Ads, error) {
	ads := Ads{ByKey: make(map[AdKey]map[string]string)}
	var cur map[string]string
	for _, line := range strings.Split(s, "\n") {
		if line == "" {
			continue
		}
		if line == "#truncated" {
			ads.Truncated = true
			continue
		}
		if rest, ok := strings.CutPrefix(line, "#ad "); ok {
			key, err := parseAdKey(rest)
			if err != nil {
				return ads, err
			}
			cur = make(map[string]string)
			ads.ByKey[key] = cur
			continue
		}
		name, value, ok := strings.Cut(line, "\x1f")
		if !ok {
			return ads, fmt.Errorf("malformed attribute line %q", line)
		}
		if cur == nil {
			return ads, fmt.Errorf("attribute line %q before any #ad header", line)
		}
		cur[name] = value
	}
	return ads, nil
}

func parseAdKey(s string) (AdKey, error) {
	c, p, ok := strings.Cut(s, ".")
	if !ok {
		return AdKey{}, fmt.Errorf("malformed ad header %q", s)
	}
	cluster, err := strconv.Atoi(c)
	if err != nil {
		return AdKey{}, fmt.Errorf("malformed cluster in ad header %q: %w", s, err)
	}
	proc, err := strconv.Atoi(p)
	if err != nil {
		return AdKey{}, fmt.Errorf("malformed proc in ad header %q: %w", s, err)
	}
	return AdKey{Cluster: cluster, Proc: proc}, nil
}

// lookupFold finds an attribute however either side spelled it. ClassAd
// attribute names are case-insensitive, so a case difference is not a
// divergence.
func lookupFold(attrs map[string]string, name string) (string, bool) {
	if v, ok := attrs[name]; ok {
		return v, true
	}
	for k, v := range attrs {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

// namesFold returns the attribute names of an ad, lowercased and sorted, so the
// two sides' name sets can be compared without case noise.
func namesFold(attrs map[string]string) []string {
	out := make([]string, 0, len(attrs))
	for k := range attrs {
		out = append(out, strings.ToLower(k))
	}
	sort.Strings(out)
	return out
}

// sameValue reports whether two rendered attribute values mean the same thing.
//
// The two sides print ClassAd values with different unparsers, so comparing the
// text directly reports differences that are pure formatting (0.0 vs 0.000000,
// spacing inside an expression). Both are parsed as ClassAd expressions and
// compared structurally; text comparison is the fallback for anything that does
// not parse.
func sameValue(cpp, goVal string) bool {
	if cpp == goVal {
		return true
	}
	ea, erra := classad.ParseExpr(cpp)
	eb, errb := classad.ParseExpr(goVal)
	if erra != nil && errb == nil {
		// C++ wrote text no ClassAd parser reads. That is expected of a
		// selection such as `0 .A`, which it writes as `0.A`; anything else
		// is a difference. A text that does parse is never excused here, so
		// two strings that differ by a blank are still reported.
		return unparse.SelectorWrittenRaw(goVal, cpp)
	}
	if erra != nil || errb != nil || ea == nil || eb == nil {
		return false
	}
	return ea.Equal(eb) || equalBarNegatedZero(cpp, goVal)
}

// equalBarNegatedZero compares two expressions with every minus sign on an
// integer zero taken off.
//
// C++ keeps the zero of `- 0` and of `-0` apart: the first is a negation and
// prints its sign, the second is the literal 0. The Go library holds both as a
// negation and prints 0, so `---- 0` comes out with one sign fewer. An integer
// zero has no sign, so the expressions are the same.
func equalBarNegatedZero(a, b string) bool {
	parse := func(s string) *classad.Expr {
		// Inside a list, so that a zero at the top has a parent to be
		// replaced in. The expression is this function's own to change.
		e, err := classad.ParseExpr("{ " + s + " }")
		if err != nil {
			return nil
		}
		dropNegatedZeros(e.AST())
		return e
	}
	ea, eb := parse(a), parse(b)
	return ea != nil && eb != nil && ea.Equal(eb)
}

// dropNegatedZeros replaces each negated integer zero under e with the zero,
// and returns what e itself becomes.
func dropNegatedZeros(e ast.Expr) ast.Expr {
	switch v := e.(type) {
	case *ast.UnaryOp:
		v.Expr = dropNegatedZeros(v.Expr)
		operand := v.Expr
		for {
			paren, ok := operand.(*ast.ParenExpr)
			if !ok {
				break
			}
			operand = paren.Inner
		}
		if zero, ok := operand.(*ast.IntegerLiteral); ok && v.Op == "-" && zero.Value == 0 {
			return zero
		}
	case *ast.BinaryOp:
		v.Left, v.Right = dropNegatedZeros(v.Left), dropNegatedZeros(v.Right)
	case *ast.ConditionalExpr:
		v.Condition = dropNegatedZeros(v.Condition)
		v.TrueExpr, v.FalseExpr = dropNegatedZeros(v.TrueExpr), dropNegatedZeros(v.FalseExpr)
	case *ast.ElvisExpr:
		v.Left, v.Right = dropNegatedZeros(v.Left), dropNegatedZeros(v.Right)
	case *ast.SubscriptExpr:
		v.Container, v.Index = dropNegatedZeros(v.Container), dropNegatedZeros(v.Index)
	case *ast.SelectExpr:
		v.Record = dropNegatedZeros(v.Record)
	case *ast.ParenExpr:
		v.Inner = dropNegatedZeros(v.Inner)
	case *ast.ListLiteral:
		for i := range v.Elements {
			v.Elements[i] = dropNegatedZeros(v.Elements[i])
		}
	case *ast.FunctionCall:
		for i := range v.Args {
			v.Args[i] = dropNegatedZeros(v.Args[i])
		}
	case *ast.RecordLiteral:
		for _, attr := range v.ClassAd.Attributes {
			attr.Value = dropNegatedZeros(attr.Value)
		}
	}
	return e
}
