package httpserver

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestEncodeJobAttributeValue locks the JSON-shape → ClassAd-expression
// mapping for the PATCH /api/v1/jobs[/{id}] handler. The cases that
// matter most are:
//
//   - String escaping. The schedd reads an edit's value in old ClassAd
//     syntax, so a typed string goes through htcondor.QuoteSetAttributeString:
//     only a quote is escaped, and a newline (which would corrupt the
//     edit) is written as \n.
//
//   - Bare-value pass-through for the chat-tool API surface — strings
//     are assumed to be pre-encoded ClassAd, numbers/bools/null take
//     the obvious shape.
//
//   - Type validation: bad input never silently becomes a literal-bad
//     classad expression that the schedd parser rejects with a
//     mysterious 500.
func TestEncodeJobAttributeValue(t *testing.T) {
	t.Run("BareStringPassThrough", func(t *testing.T) {
		// The chat tool path: LLM provided a ClassAd expression like
		// `"already-quoted"` or `RequestMemory * 2`. Don't double-quote.
		got, err := encodeJobAttributeValue("X", `"already-quoted"`)
		if err != nil {
			t.Fatal(err)
		}
		if got != `"already-quoted"` {
			t.Errorf("bare string was rewritten: got %q", got)
		}
	})

	t.Run("BareNumber", func(t *testing.T) {
		got, _ := encodeJobAttributeValue("X", float64(42))
		if got != "42" {
			t.Errorf("integer-valued float lost: got %q", got)
		}
		got, _ = encodeJobAttributeValue("X", float64(3.5))
		if got != "3.5" {
			t.Errorf("real lost: got %q", got)
		}
	})

	t.Run("BareBool", func(t *testing.T) {
		gotT, _ := encodeJobAttributeValue("X", true)
		gotF, _ := encodeJobAttributeValue("X", false)
		if gotT != "true" || gotF != "false" {
			t.Errorf("bool encoding wrong: %q / %q", gotT, gotF)
		}
	})

	t.Run("BareNullIsUndefined", func(t *testing.T) {
		got, _ := encodeJobAttributeValue("X", nil)
		if got != "UNDEFINED" {
			t.Errorf("null encoding wrong: %q", got)
		}
	})

	t.Run("TypedStringQuotesViaLibrary", func(t *testing.T) {
		// The SPA path: user typed raw text including quotes,
		// backslashes, tabs and newlines. The schedd reads an edit in
		// old ClassAd syntax, where only a quote is escaped; the job ad
		// must end up holding what the user typed. A newline has no
		// old-syntax spelling and is written as \n.
		input := map[string]any{
			"type":  "string",
			"value": "line1\nline2\twith \"quotes\" and C:\\back",
		}
		got, err := encodeJobAttributeValue("X", input)
		if err != nil {
			t.Fatal(err)
		}
		want := "\"line1\\nline2\twith \\\"quotes\\\" and C:\\back\""
		if got != want {
			t.Errorf("encoded = %s, want %s", got, want)
		}
		if strings.ContainsRune(got, '\n') {
			t.Errorf("raw newline leaked into encoded string: %q", got)
		}
		back, err := classad.ParseExprOld(got)
		if err != nil {
			t.Fatalf("ParseExprOld(%s): %v", got, err)
		}
		if s, _ := back.Eval(nil).StringValue(); s != "line1\\nline2\twith \"quotes\" and C:\\back" {
			t.Errorf("schedd would store %q", s)
		}
	})

	t.Run("TypedInteger", func(t *testing.T) {
		got, err := encodeJobAttributeValue("X", map[string]any{
			"type": "integer", "value": "42",
		})
		if err != nil || got != "42" {
			t.Errorf("integer typed: got=%q err=%v", got, err)
		}
		// A leading + or surrounding whitespace should still parse.
		got, err = encodeJobAttributeValue("X", map[string]any{
			"type": "integer", "value": "  -7  ",
		})
		if err != nil || got != "-7" {
			t.Errorf("trimmed integer: got=%q err=%v", got, err)
		}
		// Non-integer rejected.
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"type": "integer", "value": "1.5",
		}); err == nil {
			t.Error("expected error on non-integer typed integer")
		}
	})

	t.Run("TypedReal", func(t *testing.T) {
		got, err := encodeJobAttributeValue("X", map[string]any{
			"type": "real", "value": "3.14",
		})
		if err != nil || got != "3.14" {
			t.Errorf("real: got=%q err=%v", got, err)
		}
	})

	t.Run("TypedBoolean", func(t *testing.T) {
		got, _ := encodeJobAttributeValue("X", map[string]any{
			"type": "boolean", "value": "TRUE",
		})
		if got != "true" {
			t.Errorf("uppercase TRUE not normalised: %q", got)
		}
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"type": "boolean", "value": "yes",
		}); err == nil {
			t.Error("expected error on non-true/false boolean")
		}
	})

	t.Run("TypedRaw", func(t *testing.T) {
		got, err := encodeJobAttributeValue("X", map[string]any{
			"type": "raw", "value": "RequestMemory * 2",
		})
		if err != nil || got != "RequestMemory * 2" {
			t.Errorf("raw passthrough: got=%q err=%v", got, err)
		}
		// Empty raw rejected — too easy to "set X to nothing"
		// silently and have it become a literal empty string.
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"type": "raw", "value": "   ",
		}); err == nil {
			t.Error("expected error on whitespace-only raw expression")
		}
	})

	t.Run("TypedUnknownType", func(t *testing.T) {
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"type": "octopus", "value": "8",
		}); err == nil {
			t.Error("expected error on unknown type")
		}
	})

	t.Run("TypedMissingFields", func(t *testing.T) {
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"value": "42",
		}); err == nil {
			t.Error("expected error when 'type' missing")
		}
		if _, err := encodeJobAttributeValue("X", map[string]any{
			"type": "string",
		}); err == nil {
			t.Error("expected error when 'value' missing")
		}
	})
}
