package scim

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// ETags are strong validators computed from the resource's representation:
// the full SCIM JSON without meta, canonicalised by RFC 8785 (JSON
// Canonicalization Scheme), hashed with SHA-256 and truncated to 128 bits,
// base64url, quoted. Two reads of the same state give the same ETag whichever
// source answered, and any change to an attribute served changes it.

// computeETag returns the quoted strong ETag of a representation. meta is
// left out whatever it holds.
func computeETag(rep map[string]any) string {
	cp := make(map[string]any, len(rep))
	for k, v := range rep {
		if k == "meta" {
			continue
		}
		cp[k] = v
	}
	var b strings.Builder
	canonicalJSON(&b, cp)
	sum := sha256.Sum256([]byte(b.String()))
	return `"` + base64.RawURLEncoding.EncodeToString(sum[:16]) + `"`
}

// canonicalJSON writes v in RFC 8785 form. It handles what a SCIM
// representation here holds: objects, arrays, strings, booleans, null and
// numbers.
func canonicalJSON(b *strings.Builder, v any) {
	switch v := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeJCSString(b, v)
	case int:
		b.WriteString(strconv.Itoa(v))
	case int64:
		writeJCSNumber(b, float64(v))
	case float64:
		writeJCSNumber(b, v)
	case []any:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			canonicalJSON(b, e)
		}
		b.WriteByte(']')
	case []map[string]any:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			canonicalJSON(b, e)
		}
		b.WriteByte(']')
	case []string:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJCSString(b, e)
		}
		b.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		// RFC 8785 section 3.2.3: sort by UTF-16 code units.
		sort.Slice(keys, func(i, j int) bool { return utf16Less(keys[i], keys[j]) })
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			writeJCSString(b, k)
			b.WriteByte(':')
			canonicalJSON(b, v[k])
		}
		b.WriteByte('}')
	default:
		// A representation is built from the types above only; anything
		// else is a programming error, written so it still hashes stably.
		writeJCSString(b, fmt.Sprintf("%v", v))
	}
}

func utf16Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

// writeJCSString writes s as ECMAScript's JSON.stringify does: only the
// quote, the backslash and control characters are escaped, using the short
// forms where they exist and \u00xx (lower-case hex) otherwise.
func writeJCSString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// writeJCSNumber writes f as ECMAScript's Number.prototype.toString does
// (RFC 8785 section 3.2.2.3).
func writeJCSNumber(b *strings.Builder, f float64) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		b.WriteString("null")
		return
	}
	if f == 0 {
		b.WriteString("0")
		return
	}
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		// Go writes e+21 / e-07; ECMAScript writes e+21 / e-7.
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		digits := strings.TrimLeft(exp[1:], "0")
		b.WriteString(mant + "e" + string(sign) + digits)
		return
	}
	b.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
}

// parseETagList splits an If-Match or If-None-Match header into its
// entity tags. "*" is returned as itself.
func parseETagList(h string) []string {
	var out []string
	for _, p := range strings.Split(h, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// strongMatch is RFC 9110's strong comparison, which If-Match uses: both
// tags strong and byte-identical. A weak tag never matches.
func strongMatch(list []string, current string) bool {
	if strings.HasPrefix(current, "W/") {
		return false
	}
	for _, t := range list {
		if t == "*" || t == current {
			return true
		}
	}
	return false
}

// weakMatch is RFC 9110's weak comparison, which If-None-Match uses: the
// opaque tags match whether or not either is marked weak.
func weakMatch(list []string, current string) bool {
	cur := strings.TrimPrefix(current, "W/")
	for _, t := range list {
		if t == "*" || strings.TrimPrefix(t, "W/") == cur {
			return true
		}
	}
	return false
}
