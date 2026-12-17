package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// A LOCAL_CONFIG_FILE with a '|' in it is one command, arguments and
// all, as HTCondor's is_piped_command reads it -- not a list whose last
// word is run.
func TestLocalConfigFileCommandIsTheWholeValue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "gen.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho GEN_ARGS = \"[$*]\"\n"), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	_, lookErr := exec.LookPath("condor_config_val")
	haveCCV := lookErr == nil
	other := filepath.Join(dir, "other.conf")
	writeFile(t, other, "OTHER = read\n")

	for _, tc := range []struct {
		value, command, args string
	}{
		{script + " |", script, "[]"},
		{script + "|", script, "[]"},
		{script + " one two |", script + " one two", "[one two]"},
		{script + " one,two | ", script + " one,two", "[one,two]"},
	} {
		root := filepath.Join(dir, "condor_config")
		writeFile(t, root, "USER_CONFIG_FILE =\nLOCAL_CONFIG_FILE = "+tc.value+"\n")
		c, err := NewWithOptions(ConfigOptions{ConfigFile: root, NoEnvOverrides: true})
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		if v, _ := c.Get("GEN_ARGS"); v != tc.args {
			t.Errorf("%q: GEN_ARGS = %q, want %q", tc.value, v, tc.args)
		}
		if got, want := c.Commands(), []string{tc.command}; !reflect.DeepEqual(got, want) {
			t.Errorf("%q: Commands() = %q, want %q", tc.value, got, want)
		}
		if got, want := c.Files(), []string{root}; !reflect.DeepEqual(got, want) {
			t.Errorf("%q: Files() = %q, want %q", tc.value, got, want)
		}
		// condor_config_val, when there is one, reads it the same way.
		// (runCondorConfigVal skips the test without one, so it is not
		// called then.)
		if haveCCV {
			out, err := runCondorConfigVal(t, root, nil, "GEN_ARGS")
			if got := strings.TrimSpace(out); got != tc.args || err != nil {
				t.Errorf("%q: condor_config_val GEN_ARGS = %q (%v), want %q", tc.value, got, err, tc.args)
			}
		}
	}

	// A file named before the command is part of the command too: the
	// value is not split.
	root := filepath.Join(dir, "condor_config")
	writeFile(t, root, "USER_CONFIG_FILE =\nLOCAL_CONFIG_FILE = "+other+", "+script+" |\n")
	_, err := NewWithOptions(ConfigOptions{ConfigFile: root, NoEnvOverrides: true})
	if err == nil {
		t.Fatal("a list ending in a command ran as a list")
	}
	if !strings.Contains(err.Error(), other+", "+script) {
		t.Errorf("err = %v, want the whole value run as the command", err)
	}
}
