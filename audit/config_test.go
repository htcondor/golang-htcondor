package audit

import (
	"fmt"
	"path/filepath"
	"strings"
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
	if opts.Compression != CompressZstd {
		t.Errorf("Compression = %v, want zstd by default", opts.Compression)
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
		opts.Compression != CompressNone || opts.FlushInterval != 250*time.Millisecond ||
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

func TestOptionsFromConfigCompression(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("LOG", t.TempDir())
	for in, want := range map[string]Compression{
		"zstd":  CompressZstd,
		"ZSTD":  CompressZstd,
		"gzip":  CompressGzip,
		"Gzip":  CompressGzip,
		"none":  CompressNone,
		"false": CompressNone,
		"FALSE": CompressNone,
		"0":     CompressNone,
		"true":  CompressZstd, // a true value means the default
		"1":     CompressZstd,
		"":      CompressZstd, // unset
	} {
		cfg.Set("AUDIT_LOG_COMPRESS", in)
		opts, err := OptionsFromConfig(cfg, "FOO")
		if err != nil || opts.Compression != want {
			t.Errorf("AUDIT_LOG_COMPRESS = %q: %v, %v; want %v", in, opts.Compression, err, want)
		}
	}
	for _, bad := range []string{"lz4", "zstd9", "xz"} {
		cfg.Set("AUDIT_LOG_COMPRESS", bad)
		if opts, err := OptionsFromConfig(cfg, "FOO"); err == nil {
			t.Errorf("AUDIT_LOG_COMPRESS = %q accepted as %v", bad, opts.Compression)
		}
	}
	if _, err := Open(Options{Path: filepath.Join(t.TempDir(), "A"), Compression: CompressNone + 1}); err == nil {
		t.Error("Open accepted an unknown Compression")
	}
}

// <SUBSYS>_AUDIT_LOG defined but empty turns the journal off; undefined, it
// defaults under $(LOG).
func TestOptionsFromConfigDisabled(t *testing.T) {
	dir := t.TempDir()
	cfg, err := config.NewFromReader(strings.NewReader("LOG = " + dir + "\nFOO_AUDIT_LOG =\n"))
	if err != nil {
		t.Fatal(err)
	}
	opts, err := OptionsFromConfig(cfg, "FOO")
	if err != nil || opts.Path != "" {
		t.Errorf("empty FOO_AUDIT_LOG: Path %q, error %v; want the journal off", opts.Path, err)
	}
	opts, err = OptionsFromConfig(cfg, "BAR")
	if err != nil || opts.Path != filepath.Join(dir, "BarAuditLog") {
		t.Errorf("undefined BAR_AUDIT_LOG: Path %q, error %v", opts.Path, err)
	}
	cfg.Set("BAR_AUDIT_LOG", " ")
	if opts, _ = OptionsFromConfig(cfg, "BAR"); opts.Path != "" {
		t.Errorf("blank BAR_AUDIT_LOG: Path %q", opts.Path)
	}
}

func TestOptionsFromConfigFlushInterval(t *testing.T) {
	cfg := config.NewEmpty()
	cfg.Set("LOG", t.TempDir())
	for _, bad := range []string{"Inf", "+Inf", "NaN", "-1", "3601", "1e300", "soon"} {
		cfg.Set("AUDIT_FLUSH_INTERVAL", bad)
		if opts, err := OptionsFromConfig(cfg, "FOO"); err == nil {
			t.Errorf("AUDIT_FLUSH_INTERVAL = %s accepted as %v", bad, opts.FlushInterval)
		}
	}
	for in, want := range map[string]time.Duration{"0": 0, "3600": time.Hour, "0.5": 500 * time.Millisecond} {
		cfg.Set("AUDIT_FLUSH_INTERVAL", in)
		if opts, err := OptionsFromConfig(cfg, "FOO"); err != nil || opts.FlushInterval != want {
			t.Errorf("AUDIT_FLUSH_INTERVAL = %s: %v, %v", in, opts.FlushInterval, err)
		}
	}
}
