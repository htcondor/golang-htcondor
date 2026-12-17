package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestNoLocalAccessInclude checks that a config parsed with
// NoLocalAccess refuses both include forms, and that the same text is
// accepted without the option — so the refusal is what stops it, not a
// grammar problem.
func TestNoLocalAccessInclude(t *testing.T) {
	dir := t.TempDir()
	included := filepath.Join(dir, "included.conf")
	if err := os.WriteFile(included, []byte("FROM_INCLUDE = yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, text string }{
		{"include", "include : \"" + included + "\"\n"},
		{"include ifexist", "include ifexist : \"" + included + "\"\n"},
	} {
		strict := NewEmptyWithOptions(ConfigOptions{NoLocalAccess: true})
		if err := strict.parseAndExecute(strings.NewReader(tc.text)); err == nil {
			t.Errorf("%s: expected a refusal", tc.name)
		} else if !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
		if got, _ := strict.Get("FROM_INCLUDE"); got != "" {
			t.Errorf("%s: included value reached the config: %q", tc.name, got)
		}

		relaxed := NewEmpty()
		if err := relaxed.parseAndExecute(strings.NewReader(tc.text)); err != nil {
			t.Errorf("%s: expected the default config to accept it: %v", tc.name, err)
			continue
		}
		if got, _ := relaxed.Get("FROM_INCLUDE"); got != "yes" {
			t.Errorf("%s: expected the include to be read by default, got %q", tc.name, got)
		}
	}
}

// TestNoLocalAccessIncludeCommand is the command-execution case: an
// `include command` runs a shell command as whoever is parsing.
func TestNoLocalAccessIncludeCommand(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")

	text := "include command : touch " + marker + "\n"
	strict := NewEmptyWithOptions(ConfigOptions{NoLocalAccess: true})
	if err := strict.parseAndExecute(strings.NewReader(text)); err == nil {
		t.Error("expected `include command` to be refused")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("`include command` ran the command despite NoLocalAccess")
	}

	if err := NewEmpty().parseAndExecute(strings.NewReader(text)); err != nil {
		t.Fatalf("expected the default config to run it: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("expected the command to have run by default: %v", err)
	}
}

// TestNoLocalAccessEnv checks $ENV() cannot read the parsing process's
// environment under NoLocalAccess.
func TestNoLocalAccessEnv(t *testing.T) {
	t.Setenv("NO_LOCAL_ACCESS_PROBE", "daemon-secret")

	strict := NewEmptyWithOptions(ConfigOptions{NoLocalAccess: true})
	if err := strict.parseAndExecute(strings.NewReader("VALUE = $ENV(NO_LOCAL_ACCESS_PROBE)\n")); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, _ := strict.Get("VALUE"); strings.Contains(got, "daemon-secret") {
		t.Errorf("$ENV() leaked the environment: %q", got)
	}

	relaxed := NewEmpty()
	if err := relaxed.parseAndExecute(strings.NewReader("VALUE = $ENV(NO_LOCAL_ACCESS_PROBE)\n")); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, _ := relaxed.Get("VALUE"); got != "daemon-secret" {
		t.Errorf("expected $ENV() to expand by default, got %q", got)
	}
}

// TestNoLocalAccessLocalChain is a Config whose root file the program
// names and trusts, with text from elsewhere read into it. The text
// sets LOCAL_CONFIG_FILE and LOCAL_CONFIG_DIR; LoadFromEnvironment must
// neither read them nor run the command.
func TestNoLocalAccessLocalChain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "condor_config")
	secret := filepath.Join(dir, "secret.conf")
	confd := filepath.Join(dir, "config.d")
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "touch-marker")
	mkdirs(t, confd)
	writeFile(t, root, "ROOT = 1\n")
	writeFile(t, secret, "SECRET = from-file\n")
	writeFile(t, filepath.Join(confd, "x"), "SECRET_DIR = from-dir\n")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}

	for _, text := range []string{
		"LOCAL_CONFIG_FILE = " + secret + "\n",
		"LOCAL_CONFIG_FILE = " + secret + ", " + script + " |\n",
		"LOCAL_CONFIG_FILE = " + script + " |\n",
		"LOCAL_CONFIG_DIR = " + confd + "\n",
	} {
		c := NewEmptyWithOptions(ConfigOptions{ConfigFile: root, NoLocalAccess: true, SkipDefaults: true, NoEnvOverrides: true})
		if err := c.ReadSource("repo.conf", strings.NewReader(text)); err != nil {
			t.Fatal(err)
		}
		err := c.LoadFromEnvironment()
		if err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("%q: err = %v, want a refusal", text, err)
		}
		if v, _ := c.Get("ROOT"); v != "1" {
			t.Errorf("%q: the root file was not read", text)
		}
		for _, name := range []string{"SECRET", "SECRET_DIR"} {
			if v, ok := c.Get(name); ok {
				t.Errorf("%q: %s = %q was read", text, name, v)
			}
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%q: the command ran", text)
		}
		if got := c.Files(); len(got) != 1 {
			t.Errorf("%q: Files() = %q, want only the root file", text, got)
		}
	}

	// Without NoLocalAccess the same chain is read and the command runs.
	c := NewEmptyWithOptions(ConfigOptions{ConfigFile: root, SkipDefaults: true, NoEnvOverrides: true})
	if err := c.ReadSource("repo.conf", strings.NewReader("LOCAL_CONFIG_DIR = "+confd+"\nLOCAL_CONFIG_FILE = "+script+" |\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.LoadFromEnvironment(); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.Get("SECRET_DIR"); v != "from-dir" {
		t.Errorf("without NoLocalAccess: SECRET_DIR = %q", v)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("without NoLocalAccess the command did not run: %v", err)
	}
}
