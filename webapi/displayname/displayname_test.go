package displayname

import (
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	htcondor "github.com/htcondor/golang-htcondor"
)

func TestCheck(t *testing.T) {
	ok := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"My analysis", "My analysis"},
		{"  padded  ", "padded"},
		{`say "hi"`, `say "hi"`},
		{`C:\data\run`, `C:\data\run`},
		{`a\\b`, `a\\b`},
		{"cost $(Cluster)", "cost $(Cluster)"},
		{"$ENV(HOME)", "$ENV(HOME)"},
		{"$5 budget", "$5 budget"},
		{"run # 3", "run # 3"},
		{"# leading hash", "# leading hash"},
		{"Ünïcödé 日本語 🙂", "Ünïcödé 日本語 🙂"},
		{"queue", "queue"},
		{strings.Repeat("x", MaxRunes), strings.Repeat("x", MaxRunes)},
		{strings.Repeat("é", MaxRunes), strings.Repeat("é", MaxRunes)},
	}
	for _, c := range ok {
		got, err := Check(c.in)
		if err != nil {
			t.Errorf("Check(%q): %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("Check(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	bad := []string{
		strings.Repeat("x", MaxRunes+1),
		strings.Repeat("é", MaxRunes+1),
		"line\nbreak",
		"x\nqueue 100",
		"carriage\rreturn",
		"tab\there",
		"nul\x00",
		"bell\a",
		"del\x7f",
		"c1\u0085x",
		"sep\u2028arator",
		"para\u2029graph",
		"$$(Memory)",
		"a$$b",
		"$(DOLLAR)",
		"x $(dollar) y",
		`ends in \`,
		`back\"slash`,
		"bad utf8 \xff",
	}
	for _, in := range bad {
		if got, err := Check(in); err == nil {
			t.Errorf("Check(%q) = %q, want a refusal", in, got)
		} else if !IsError(err) {
			t.Errorf("Check(%q): %v is not a display-name refusal", in, err)
		}
	}
}

func TestEmptyNameWritesNoLine(t *testing.T) {
	if got := SubmitLine(""); got != "" {
		t.Fatalf("SubmitLine(\"\") = %q, want nothing", got)
	}
}

// TestSubmitLineRoundTrips runs the real submit engine over the line
// SubmitLine writes and reads the attribute back off the job ad, then
// sends that through the old-syntax text a SetAttribute carries to the
// schedd and parses it again. Each encoding on its own looks right; only
// the pairing shows they agree.
func TestSubmitLineRoundTrips(t *testing.T) {
	names := []string{
		"My analysis",
		`say "hi"`,
		`"quoted"`,
		`C:\data\run`,
		`a\\b`,
		`\leading`,
		"cost $(Cluster)",
		"$ENV(PATH)",
		"$RANDOM_INTEGER(1,10)",
		"$(DOLLARS)",
		"$(DOLLAR",
		"$5 budget",
		"$",
		"x$",
		"run # 3",
		"# leading hash",
		"Ünïcödé 日本語 🙂",
		"queue",
		"a = b",
		"' single 'quotes'",
		strings.Repeat("é", MaxRunes),
	}
	for _, raw := range names {
		t.Run(raw, func(t *testing.T) {
			name, err := Check(raw)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			line := SubmitLine(name)
			if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") {
				t.Fatalf("SubmitLine is not one line: %q", line)
			}
			submit := "executable = /bin/true\n" + line + "queue\n"
			sf, err := htcondor.ParseSubmitFile(strings.NewReader(submit))
			if err != nil {
				t.Fatalf("does not parse: %v\n%s", err, submit)
			}
			ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1, Proc: 0}, nil)
			if err != nil {
				t.Fatalf("does not build a job ad: %v\n%s", err, submit)
			}
			if got := FromAd(ad); got != name {
				t.Fatalf("job ad carries %q, want %q\nline: %s", got, name, line)
			}

			// The schedd's copy: the value as SetAttribute text, parsed
			// back the way the schedd parses it.
			expr, ok := ad.Lookup(Attr)
			if !ok {
				t.Fatalf("no %s on the ad", Attr)
			}
			back, err := classad.ParseOld(Attr + " = " + expr.UnparseOld())
			if err != nil {
				t.Fatalf("old-syntax text %q does not parse: %v", expr.UnparseOld(), err)
			}
			if got := FromAd(back); got != name {
				t.Fatalf("after the schedd's syntax: %q, want %q (text %s)", got, name, expr.UnparseOld())
			}
		})
	}
}

// TestSubmitLineEscapesMacros pins the escape itself, so the round trip
// above cannot pass by an engine that simply stopped expanding.
func TestSubmitLineEscapesMacros(t *testing.T) {
	line := SubmitLine("$ENV(HOME)")
	if strings.Contains(line, "$ENV") {
		t.Fatalf("SubmitLine left a macro reference: %q", line)
	}
	if want := `MY.SessionDisplayName = "$(DOLLAR)ENV(HOME)"` + "\n"; line != want {
		t.Fatalf("SubmitLine = %q, want %q", line, want)
	}
	if want := `MY.SessionDisplayName = "say \"hi\""` + "\n"; SubmitLine(`say "hi"`) != want {
		t.Fatalf("SubmitLine = %q, want %q", SubmitLine(`say "hi"`), want)
	}
}
