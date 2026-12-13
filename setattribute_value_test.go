package htcondor

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// A submit-file value is read in old ClassAd syntax, and condor_submit sends
// it to the schedd as the same text. These are the values HTCondor 26's
// condor_submit wrote to job_queue.log for each submit-file value.
func TestSetAttributeTextMatchesCondorSubmit(t *testing.T) {
	for _, tc := range []struct {
		submit, want string
	}{
		{`"C:\temp"`, `"C:\temp"`},
		{`"a\"b"`, `"a\"b"`},
		{`"C:\"`, `"C:\"`},
		{`"x\ny\tz"`, `"x\ny\tz"`},
		{`"\u00e9 é"`, `"\u00e9 é"`},
		{`"a\\b"`, `"a\\b"`},
		{`"a\\"`, `"a\\"`},
		{`"a\\\"b"`, `"a\\\"b"`},
		{`strcat("p\q", "r")`, `strcat("p\q","r")`},
	} {
		expr, err := classad.ParseExprOld(tc.submit)
		if err != nil {
			t.Fatalf("ParseExprOld(%s): %v", tc.submit, err)
		}
		if got := setAttributeText(expr); got != tc.want {
			t.Errorf("setAttributeText(%s) = %s, want %s", tc.submit, got, tc.want)
		}
	}
}

// The schedd reads a SetAttribute value in old syntax: whatever string a
// value holds, the text must read back as that string.
func TestSetAttributeStringRoundTrip(t *testing.T) {
	for _, s := range []string{
		`plain`,
		`C:\temp`,
		`a"b`,
		`C:\`,
		`a\\`,
		`a\"b`,
		`"`,
		`\`,
		`x\ny\tz`,
		"tab\there",
		"é and \u2028",
		`\u00e9`,
		"",
	} {
		lit := QuoteSetAttributeString(s)
		back, err := classad.ParseExprOld(lit)
		if err != nil {
			t.Errorf("%q: ParseExprOld(%s): %v", s, lit, err)
			continue
		}
		if got, err := back.Eval(nil).StringValue(); err != nil || got != s {
			t.Errorf("%q: %s reads back as %q", s, lit, got)
		}

		// The same string held in an ad goes out as the same text.
		ad := classad.New()
		ad.InsertAttrString("A", s)
		expr, _ := ad.Lookup("A")
		if text := setAttributeText(expr); text != lit {
			t.Errorf("%q: setAttributeText = %s, QuoteSetAttributeString = %s", s, text, lit)
		}
	}
}

// The old syntax has no spelling for a newline, and the schedd refuses to log
// a value holding one: it goes out as \n, two characters, as it did before.
func TestSetAttributeStringNewline(t *testing.T) {
	lit := QuoteSetAttributeString("a\nb\\")
	if strings.Contains(lit, "\n") {
		t.Fatalf("QuoteSetAttributeString kept a newline: %q", lit)
	}
	if lit != `"a\nb\"` {
		t.Errorf("QuoteSetAttributeString = %s, want %s", lit, `"a\nb\"`)
	}
	ad := classad.New()
	ad.InsertAttrString("A", "one\ntwo")
	expr, _ := ad.Lookup("A")
	if got := setAttributeText(expr); got != `"one\ntwo"` {
		t.Errorf("setAttributeText = %s, want %s", got, `"one\ntwo"`)
	}
}

// Values other than strings: the text is what condor_submit writes, and it
// reads back as the same expression. A whole-number real stays a real.
func TestSetAttributeTextExpressions(t *testing.T) {
	for _, tc := range []struct {
		submit, want string
	}{
		{`8.0`, `8.0`},
		{`0.5`, `0.5`},
		{`1024`, `1024`},
		{`true`, `true`},
		{`RequestMemory >= 1024 && TARGET.Arch == "X86_64"`, `RequestMemory >= 1024 && TARGET.Arch == "X86_64"`},
		{`(a || b) && c`, `(a || b) && c`},
		{`{ "a\b", "c" }`, `{ "a\b","c" }`},
		{`[ x = "y\z"; n = 1 ]`, `[ x = "y\z"; n = 1 ]`},
	} {
		expr, err := classad.ParseExprOld(tc.submit)
		if err != nil {
			t.Fatalf("ParseExprOld(%s): %v", tc.submit, err)
		}
		got := setAttributeText(expr)
		if got != tc.want {
			t.Errorf("setAttributeText(%s) = %s, want %s", tc.submit, got, tc.want)
		}
		back, err := classad.ParseExprOld(got)
		if err != nil || !back.Equal(expr) {
			t.Errorf("%s reads back as %v (err %v), want %s", got, back, err, tc.submit)
		}
	}
}
