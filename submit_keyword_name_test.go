package htcondor

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// keywordNameCase is one assignment to a macro named after a word the
// configuration grammar also uses as a keyword.
type keywordNameCase struct {
	name   string
	assign string
	// refused is whether condor_submit refuses the submit file.
	refused bool
}

// submitFile sets the macro, then reads it back through the arguments: a
// parser that drops the assignment leaves the arguments without the value.
func (c keywordNameCase) submitFile() string {
	return "executable = /bin/echo\ntransfer_executable = false\n" +
		c.assign + "\narguments = run $(" + c.name + ") end\nqueue\n"
}

// keywordNameArgs is what every accepted case's arguments come out as.
const keywordNameArgs = "run 1.2 end"

// keywordNameCases is every keyword in every spacing around the operator.
func keywordNameCases() []keywordNameCase {
	conditionals := []string{"if", "elif", "else", "endif"}
	names := append([]string{
		"defined", "version", "include", "use", "true", "false", "yes", "no",
		"error", "warning", "ifexist", "command", "into", "from", "in", "matching",
		"Version", "ERROR",
		// Not keywords, as controls.
		"output", "sample", "error_file", "version2",
	}, conditionals...)
	var cases []keywordNameCase
	for _, name := range names {
		for _, f := range []struct {
			format string
			spaced bool // whitespace between the name and the operator
		}{
			{"%s=1.2", false},
			{"%s= 1.2", false},
			{"  %s=1.2", false},
			{"%s =1.2", true},
			{"%s = 1.2", true},
			{"%s\t=\t1.2", true},
			{"%s                    = 1.2", true},
			{"%s @=end\n1.2\n@end", true},
		} {
			cases = append(cases, keywordNameCase{
				name:   name,
				assign: fmt.Sprintf(f.format, name),
				// A conditional keyword followed by whitespace is a
				// conditional, whatever comes after it.
				refused: f.spaced && slices.Contains(conditionals, name),
			})
		}
	}
	return cases
}

// TestKeywordAsMacroName guards that a macro may be named after a keyword.
//
// `error=job.err` was read as an error directive and refused the file, and
// `version = 1.2` was accepted with its value stored under an empty name, so
// $(version) expanded to nothing.
func TestKeywordAsMacroName(t *testing.T) {
	for _, c := range keywordNameCases() {
		t.Run(c.assign, func(t *testing.T) {
			got, err := submitArgs(c.submitFile())
			switch {
			case c.refused && err == nil:
				t.Errorf("accepted, with arguments %q; condor_submit refuses it", got)
			case !c.refused && err != nil:
				t.Errorf("refused: %v", err)
			case !c.refused && got != keywordNameArgs:
				t.Errorf("arguments = %q, want %q", got, keywordNameArgs)
			}
		})
	}
}

// TestIntegrationKeywordAsMacroName holds TestKeywordAsMacroName's
// expectations to condor_submit.
func TestIntegrationKeywordAsMacroName(t *testing.T) {
	if !condorSubmitAvailable() {
		t.Skip("condor_submit not available")
	}
	for _, c := range keywordNameCases() {
		t.Run(c.assign, func(t *testing.T) {
			t.Parallel()
			ad, err := runCondorSubmit(c.submitFile())
			if c.refused {
				if err == nil {
					t.Error("condor_submit accepts it")
				}
				return
			}
			if err != nil {
				t.Fatalf("condor_submit refuses it: %v", err)
			}
			if got, _ := ad.EvaluateAttrString("Args"); got != keywordNameArgs {
				t.Errorf("condor_submit's arguments = %q, want %q", got, keywordNameArgs)
			}
		})
	}
}

// TestErrorCommandSpacing checks the one submit command that is also a
// keyword reaches the job ad, with no space before its `=` in particular.
func TestErrorCommandSpacing(t *testing.T) {
	for _, line := range []string{"error=job.err", "error= job.err", "error =job.err", "error = job.err", "Error=job.err"} {
		sf, err := ParseSubmitFile(strings.NewReader("executable = /bin/echo\n" + line + "\nqueue\n"))
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		res, err := sf.Submit(1)
		if err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		if got, _ := res.ProcAds[0].EvaluateAttrString("Err"); got != "job.err" {
			t.Errorf("%q: Err = %q, want job.err", line, got)
		}
	}
}

// TestKeywordDirectivesStillWork checks the lines that use the same words as
// keywords are still read as directives and conditionals.
func TestKeywordDirectivesStillWork(t *testing.T) {
	const head = "executable = /bin/echo\nx = unset\n"
	const tail = "\narguments = $(x)\nqueue\n"
	for _, c := range []struct{ body, want string }{
		{"if true\nx = then\nelse\nx = else\nendif", "then"},
		{"if false\nx = then\nelif true\nx = elif\nelse\nx = else\nendif", "elif"},
		{"if defined x\nversion = 3\nx = $(version)\nendif", "3"},
		{"if version >= 8.0\nx = new\nendif", "new"},
	} {
		if got, err := submitArgs(head + c.body + tail); err != nil || got != c.want {
			t.Errorf("%q: arguments = %q, err = %v, want %q", c.body, got, err, c.want)
		}
	}
	for _, c := range []struct{ body, want string }{
		{"error : stop here", "stop here"},
		{"error: a = b", "a = b"},
		{"include : /nonexistent", "include"},
	} {
		if _, err := submitArgs(head + c.body + tail); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want one mentioning %q", c.body, err, c.want)
		}
	}
}

// submitArgs parses a submit file and returns its first job's arguments.
func submitArgs(text string) (string, error) {
	sf, err := ParseSubmitFile(strings.NewReader(text))
	if err != nil {
		return "", err
	}
	res, err := sf.Submit(1)
	if err != nil {
		return "", err
	}
	args, _ := res.ProcAds[0].EvaluateAttrString("Args")
	return args, nil
}
