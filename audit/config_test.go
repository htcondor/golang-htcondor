package audit

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

func TestOptionsFromConfigDefaults(t *testing.T) {
	cfg := config.NewEmpty()
	dir := t.TempDir()
	cfg.Set("LOG", dir)
	opts, err := OptionsFromConfig(cfg, "foo_bar")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "FooBarAuditLog"); opts.Path != want {
		t.Errorf("Path = %q, want %q", opts.Path, want)
	}
	if opts.MaxSize != 10<<20 {
		t.Errorf("MaxSize = %d, want MAX_DEFAULT_LOG (10 Mb)", opts.MaxSize)
	}
	if opts.MaxNum != 1 {
		t.Errorf("MaxNum = %d, want 1", opts.MaxNum)
	}
	if !opts.Compress {
		t.Error("Compress off by default")
	}
	if opts.FlushInterval != time.Second {
		t.Errorf("FlushInterval = %v", opts.FlushInterval)
	}
	if fmt.Sprint(opts.CommandLevels) != "[WRITE ADMINISTRATOR CONFIG]" {
		t.Errorf("CommandLevels = %v", opts.CommandLevels)
	}
	if opts.Subsys != "FOO_BAR" {
		t.Errorf("Subsys = %q", opts.Subsys)
	}
}

func TestOptionsFromConfigSettings(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("LOG", t.TempDir())
	cfg.Set("MAX_DEFAULT_LOG", "2 Mb")
	cfg.Set("FOO_AUDIT_LOG", "/var/log/condor/Audit")
	cfg.Set("MAX_NUM_FOO_AUDIT_LOG", "4")
	cfg.Set("AUDIT_FLUSH_INTERVAL", "0.25")
	cfg.Set("AUDIT_COMMAND_LEVELS", "write daemon")
	cfg.Set("AUDIT_LOG_COMPRESS", "false")
	opts, err := OptionsFromConfig(cfg, "FOO")
	if err != nil {
		t.Fatal(err)
	}
	if opts.Path != "/var/log/condor/Audit" || opts.MaxSize != 2<<20 || opts.MaxNum != 4 ||
		opts.Compress || opts.FlushInterval != 250*time.Millisecond ||
		fmt.Sprint(opts.CommandLevels) != "[WRITE DAEMON]" {
		t.Errorf("options %+v", opts)
	}
	cfg.Set("MAX_FOO_AUDIT_LOG", "512k")
	opts, err = OptionsFromConfig(cfg, "FOO")
	if err != nil {
		t.Fatal(err)
	}
	if opts.MaxSize != logging.MaxLogSizeFromConfig(cfg, "FOO_AUDIT") || opts.MaxSize != 512<<10 {
		t.Errorf("MaxSize = %d", opts.MaxSize)
	}
	cfg.Set("AUDIT_COMMAND_LEVELS", "")
	if opts, _ = OptionsFromConfig(cfg, "FOO"); opts.CommandLevels == nil || len(opts.CommandLevels) != 0 {
		t.Errorf("empty AUDIT_COMMAND_LEVELS gave %#v, want no levels", opts.CommandLevels)
	}
	cfg.Set("AUDIT_LOG_COMPRESS", "sometimes")
	if _, err := OptionsFromConfig(cfg, "FOO"); err == nil {
		t.Error("a non-boolean AUDIT_LOG_COMPRESS was accepted")
	}
}
