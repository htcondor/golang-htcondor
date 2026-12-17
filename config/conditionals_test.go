package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/version"
)

func TestEvaluateConditionDefined(t *testing.T) {
	cfg := &Config{
		values: map[string]string{
			"FOO": "bar",
		},
	}

	tests := []struct {
		condition string
		expected  bool
	}{
		{"defined(FOO)", true},
		{"defined(BAR)", false},
		{"defined(NONEXISTENT)", false},
	}

	for _, tt := range tests {
		result, err := cfg.evaluateCondition(tt.condition)
		if err != nil {
			t.Errorf("%s failed: %v", tt.condition, err)
			continue
		}

		if result != tt.expected {
			t.Errorf("%s: expected %v, got %v", tt.condition, tt.expected, result)
		}
	}
}

func TestEvaluateConditionTruthy(t *testing.T) {
	cfg := &Config{
		values: make(map[string]string),
	}

	tests := []struct {
		value    string
		expected bool
	}{
		{"true", true},
		{"TRUE", true},
		{"yes", true},
		{"YES", true},
		{"1", true},
		{"on", true},
		{"false", false},
		{"FALSE", false},
		{"no", false},
		{"NO", false},
		{"0", false},
		{"off", false},
		{"", false},
		{"anything", true}, // Non-empty strings are truthy
	}

	for _, tt := range tests {
		result := cfg.isTruthy(tt.value)
		if result != tt.expected {
			t.Errorf("isTruthy(%q): expected %v, got %v", tt.value, tt.expected, result)
		}
	}
}

func TestEvaluateConditionComparison(t *testing.T) {
	cfg := &Config{
		values: map[string]string{
			"NUM": "42",
			"STR": "hello",
		},
	}

	tests := []struct {
		condition string
		expected  bool
	}{
		{"$(NUM) == 42", true},
		{"$(NUM) != 43", true},
		{"$(NUM) > 40", true},
		{"$(NUM) < 50", true},
		{"$(NUM) >= 42", true},
		{"$(NUM) <= 42", true},
		{"$(STR) == hello", true},
		{"$(STR) != world", true},
	}

	for _, tt := range tests {
		result, err := cfg.evaluateCondition(tt.condition)
		if err != nil {
			t.Errorf("%s failed: %v", tt.condition, err)
			continue
		}

		if result != tt.expected {
			t.Errorf("%s: expected %v, got %v", tt.condition, tt.expected, result)
		}
	}
}

func TestEvaluateConditionLogical(t *testing.T) {
	cfg := &Config{
		values: map[string]string{
			"FOO": "bar",
			"NUM": "42",
		},
	}

	tests := []struct {
		condition string
		expected  bool
	}{
		{"defined(FOO) && defined(NUM)", true},
		{"defined(FOO) && defined(BAR)", false},
		{"defined(FOO) || defined(BAR)", true},
		{"defined(BAZ) || defined(QUX)", false},
		{"!defined(BAR)", true},
		{"!defined(FOO)", false},
	}

	for _, tt := range tests {
		result, err := cfg.evaluateCondition(tt.condition)
		if err != nil {
			t.Errorf("%s failed: %v", tt.condition, err)
			continue
		}

		if result != tt.expected {
			t.Logf("Condition: %q", tt.condition)
			t.Logf("Config values: %v", cfg.values)
			t.Errorf("%s: expected %v, got %v", tt.condition, tt.expected, result)
		}
	}
}

// ifVersionCases are `if version` conditions with their answer for a
// program at version.HTCondorCompat, built from that constant so they hold
// when it is raised.
func ifVersionCases(t *testing.T) []struct {
	cond string
	want bool
} {
	t.Helper()
	var maj, minor, sub int
	if n, _ := fmt.Sscanf(version.HTCondorCompat, "%d.%d.%d", &maj, &minor, &sub); n != 3 {
		t.Fatalf("HTCondorCompat = %q is not a three-part version", version.HTCondorCompat)
	}
	same := version.HTCondorCompat
	older := fmt.Sprintf("%d.0.0", maj-1)
	nextSub := fmt.Sprintf("%d.%d.%d", maj, minor, sub+1)
	nextMajor := fmt.Sprintf("%d.0.0", maj+1)
	twoPart := fmt.Sprintf("%d.%d", maj, minor) // the subminor is taken from ours
	return []struct {
		cond string
		want bool
	}{
		{"version >= " + same, true},
		{"version <= " + same, true},
		{"version == " + same, true},
		{"version > " + same, false},
		{"version < " + same, false},
		{"version != " + same, false},
		{"version > " + older, true},
		{"version >= 9.0.0", true},
		{"version < " + nextSub, true},
		{"version >= " + nextMajor, false},
		{"version > " + nextMajor, false},
		{"version == " + twoPart, true},
		{"version >= v" + same, true},
		{"VERSION >= " + older, true},
	}
}

// TestIfVersionConfigFile covers `if version` in a config file, which the
// port of HTCondor's reader evaluates.
func TestIfVersionConfigFile(t *testing.T) {
	for _, tc := range ifVersionCases(t) {
		src := "X = else\nif " + tc.cond + "\nX = then\nendif\n"
		cfg, err := NewFromReader(strings.NewReader(src))
		if err != nil {
			t.Errorf("if %s: %v", tc.cond, err)
			continue
		}
		got, _ := cfg.Get("X")
		if want := map[bool]string{true: "then", false: "else"}[tc.want]; got != want {
			t.Errorf("if %s: X = %q, want %q (HTCondorCompat %s)", tc.cond, got, want, version.HTCondorCompat)
		}
	}
}

// TestIfVersionSubmitFile covers `if version` reached the way a submit file
// reaches it: ParseStrict, then ExecuteStatements. It must agree with the
// config-file reader.
func TestIfVersionSubmitFile(t *testing.T) {
	for _, tc := range ifVersionCases(t) {
		src := "X = else\nif " + tc.cond + "\nX = then\nendif\n"
		stmts, err := ParseStrict(NewLexer(strings.NewReader(src)))
		if err != nil {
			t.Errorf("if %s: parse: %v", tc.cond, err)
			continue
		}
		cfg := NewSubmitMacroSet(ConfigOptions{})
		if err := cfg.ExecuteStatements(stmts); err != nil {
			t.Errorf("if %s: %v", tc.cond, err)
			continue
		}
		got, _ := cfg.Get("X")
		if want := map[bool]string{true: "then", false: "else"}[tc.want]; got != want {
			t.Errorf("if %s: X = %q, want %q (HTCondorCompat %s)", tc.cond, got, want, version.HTCondorCompat)
		}
	}
}

// TestIfVersionInvalidLiteral: HTCondor rejects a version condition it
// cannot read, or a literal below 6.x, and so do both paths here, also
// outside HTCondorCompat mode.
func TestIfVersionInvalidLiteral(t *testing.T) {
	for _, cond := range []string{"version > junk", "version > 5.0", "version >= 26", "version >=", "version !> 9.0.0", "version"} {
		src := "if " + cond + "\nX = then\nendif\n"
		if _, err := NewFromReader(strings.NewReader(src)); err == nil {
			t.Errorf("config file: if %s: no error", cond)
		}
		stmts, err := ParseStrict(NewLexer(strings.NewReader(src)))
		if err != nil {
			continue // rejected by the grammar, which is also fine
		}
		cfg := NewSubmitMacroSet(ConfigOptions{})
		if err := cfg.ExecuteStatements(stmts); err == nil {
			t.Errorf("submit path: if %s: no error", cond)
		}
	}
}

// TestCondorVersionCompatIsHTCondorCompat pins the deprecated alias to the
// one version this library reports.
func TestCondorVersionCompatIsHTCondorCompat(t *testing.T) {
	if CondorVersionCompat != version.HTCondorCompat {
		t.Errorf("CondorVersionCompat = %q, want version.HTCondorCompat %q", CondorVersionCompat, version.HTCondorCompat)
	}
}

// TestElifBranches covers `elif`, which did not parse at all until the
// conditional keywords were removed from the identifier rule: goyacc
// reported elif_clause as "never reduced", so every configuration
// containing an elif was a syntax error. Each case checks which branch
// actually ran, not merely that the input parses.
func TestElifBranches(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			"elif taken when if is false",
			"if false\nbranch = if\nelif true\nbranch = elif\nendif\n",
			"elif",
		},
		{
			"elif skipped when if is true",
			"if true\nbranch = if\nelif true\nbranch = elif\nendif\n",
			"if",
		},
		{
			"second elif taken",
			"if false\nbranch = if\nelif false\nbranch = elif1\nelif true\nbranch = elif2\nendif\n",
			"elif2",
		},
		{
			"else after elif",
			"if false\nbranch = if\nelif false\nbranch = elif\nelse\nbranch = else\nendif\n",
			"else",
		},
		{
			"no branch taken",
			"branch = none\nif false\nbranch = if\nelif false\nbranch = elif\nendif\n",
			"none",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := NewFromReader(strings.NewReader(tc.input))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got, _ := cfg.Get("branch"); got != tc.want {
				t.Errorf("branch = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestElifInRootConfigFile is the same thing through the root
// configuration file, which is where an unparseable elif would stop a
// daemon from starting.
func TestElifInRootConfigFile(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "condor_config")
	body := "if false\nBRANCH = if\nelif true\nBRANCH = elif\nendif\n"
	if err := os.WriteFile(root, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_CONFIG", root)

	cfg, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, _ := cfg.Get("BRANCH"); got != "elif" {
		t.Errorf("Get(BRANCH) = %q, want elif", got)
	}
}

// TestIfVersionPrefixedVariable: only the bare keyword is a version
// condition; a variable whose name starts with "version" is looked up.
func TestIfVersionPrefixedVariable(t *testing.T) {
	cfg, err := NewFromReader(strings.NewReader("version_tag = true\nX = else\nif version_tag\nX = then\nendif\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Get("X"); got != "then" {
		t.Errorf("if version_tag: X = %q, want \"then\"", got)
	}
}
