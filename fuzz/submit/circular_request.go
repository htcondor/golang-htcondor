package fuzzsubmit

import (
	"strings"

	"github.com/PelicanPlatform/classad/classad"
)

// circularRequestClause reports whether two Requirements differ only in the
// clauses for resource requests that refer to themselves, as
// `request_gpus = RequestGpus % queue` does.
//
// Both sides evaluate the request to decide whether it asks for anything. An
// attribute that depends on itself is `undefined` to libclassad, and an
// undefined request keeps its clause; the Go ClassAd library answers `error`,
// deliberately, and an error gets none. The job can match nothing sensible
// either way.
//
// attrs is the Go side's ad. Only a clause C++ has and Go lacks is excused, and
// only for a request that really is circular.
func circularRequestClause(attrs map[string]string, cppReq, goReq string) bool {
	const prefix = "Request"
	ad := classad.New()
	for name, value := range attrs {
		if expr, err := classad.ParseExpr(value); err == nil {
			ad.InsertExpr(name, expr)
		}
	}
	dropped := false
	for name := range attrs {
		if len(name) <= len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) || !isCircular(ad, name) {
			continue
		}
		tag := name[len(prefix):]
		for _, clause := range []string{
			"(TARGET." + tag + " >= " + name + ")",
			"(countMatches(MY.Require" + tag + ",TARGET.Available" + tag + ") >= " + name + ")",
		} {
			if rest, ok := cutFold(cppReq, " && "+clause); ok {
				cppReq, dropped = rest, true
			}
		}
	}
	return dropped && sameValue(cppReq, goReq)
}

// isCircular reports whether evaluating the named attribute leads back to it.
func isCircular(ad *classad.ClassAd, name string) bool {
	seen := map[string]bool{}
	pending := []string{name}
	for len(pending) > 0 {
		expr, ok := ad.Lookup(pending[0])
		pending = pending[1:]
		if !ok {
			continue
		}
		for _, ref := range ad.InternalRefs(expr) {
			if strings.EqualFold(ref, name) {
				return true
			}
			if key := strings.ToLower(ref); !seen[key] {
				seen[key] = true
				pending = append(pending, ref)
			}
		}
	}
	return false
}

// cutFold removes the first occurrence of sub from s, ignoring ASCII case.
func cutFold(s, sub string) (string, bool) {
	for i := 0; i+len(sub) <= len(s); i++ {
		if strings.EqualFold(s[i:i+len(sub)], sub) {
			return s[:i] + s[i+len(sub):], true
		}
	}
	return s, false
}
