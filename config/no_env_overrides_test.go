package config

import (
	"os"
	"path/filepath"
	"testing"
)

// NoEnvOverrides reads the files alone: a _CONDOR_<PARAM> in the
// environment changes nothing.
func TestNoEnvOverrides(t *testing.T) {
	root := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(root, []byte("SCHEDD_NAME = fromfile\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONDOR_CONFIG", root)
	t.Setenv("_CONDOR_SCHEDD_NAME", "fromenv")
	t.Setenv("_CONDOR_ONLY_ENV_KNOB", "x")

	cfg, err := NewWithOptions(ConfigOptions{NoEnvOverrides: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Get("SCHEDD_NAME"); got != "fromfile" {
		t.Errorf("SCHEDD_NAME = %q, want fromfile", got)
	}
	if got, ok := cfg.Get("ONLY_ENV_KNOB"); ok {
		t.Errorf("ONLY_ENV_KNOB = %q from the environment", got)
	}
	// Without the option the environment wins, as before.
	cfg, err = New()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Get("SCHEDD_NAME"); got != "fromenv" {
		t.Errorf("default: SCHEDD_NAME = %q, want fromenv", got)
	}
}
