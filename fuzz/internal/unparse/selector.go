// Package unparse recognizes places where HTCondor's ClassAd unparser writes
// text that differs from the Go library's for the same expression. The
// differential fuzz targets share it.
package unparse

import "strings"

// SelectorWrittenRaw reports whether cppText is goText with SOME of its
// attribute selections written the way ClassAdUnParser::UnparseAux (sink.cpp)
// writes them, and nothing else changed.
//
// With a base expression C++ does `buffer += '.' + attrName` and stops there.
// Two things Go writes are therefore missing:
//
//   - the blank that keeps a numeric base apart from the dot. `0 .A` comes
//     back as `0.A`, which C++'s own lexer reads as the real `0.` and rejects.
//   - the quotes that make an arbitrary string a name, and the backslashes
//     that escape it inside them. `A.'0'` comes back as `A.0`, `A.'\\0'` as
//     `A.\0`, and an empty name as `A.`.
//
// Both can happen to one selector, as with an empty name selected from `0`. Go's text parses back to the
// expression it came from and C++'s mostly does not, so the difference is
// recognized rather than matched.
//
// Some rather than all, because a dot outside the expression reaches both
// texts untouched. The differences may only run one way: a blank or a quote
// that C++ has and Go lacks is not this.
func SelectorWrittenRaw(goText, cppText string) bool {
	return SelectorWrittenRawWith(goText, cppText, nil)
}

// SelectorWrittenRawWith is SelectorWrittenRaw for texts that may show another
// known difference as well: bytes C++ escapes and Go writes as they are.
// escapeLen returns the length of b's escape when cppText starts with it, and 0
// when it does not.
func SelectorWrittenRawWith(goText, cppText string, escapeLen func(b byte, cppText string) int) bool {
	return goText != cppText && selectorsMatch(goText, cppText, escapeLen)
}

func selectorsMatch(g, c string, escapeLen func(byte, string) int) bool {
	afterDot := false
	for g != "" {
		if afterDot && g[0] == '\'' {
			if gRest, cRest, ok := matchRawName(g, c); ok && selectorsMatch(gRest, cRest, escapeLen) {
				return true
			}
		}
		if c != "" && g[0] == c[0] {
			afterDot = g[0] == '.'
			g, c = g[1:], c[1:]
			continue
		}
		if escapeLen != nil {
			if n := escapeLen(g[0], c); n > 0 {
				afterDot = false
				g, c = g[1:], c[n:]
				continue
			}
		}
		rest := strings.TrimLeft(g, " \t")
		if len(rest) == len(g) || !strings.HasPrefix(rest, ".") {
			return false
		}
		g = rest
	}
	return c == ""
}

// matchRawName consumes the quoted name g starts with, and the same name
// written raw at the start of c.
func matchRawName(g, c string) (gRest, cRest string, ok bool) {
	for i := 1; i < len(g); i++ {
		b := g[i]
		switch {
		case b == '\'':
			return g[i+1:], c, true
		case b == '\\' && i+1 < len(g) && (g[i+1] == '\\' || g[i+1] == '\''):
			i++
			b = g[i]
		}
		if c == "" || c[0] != b {
			return "", "", false
		}
		c = c[1:]
	}
	return "", "", false
}
