package audit

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// DefaultFlushInterval is AUDIT_FLUSH_INTERVAL's default.
const DefaultFlushInterval = time.Second

// maxFlushInterval bounds AUDIT_FLUSH_INTERVAL.
const maxFlushInterval = time.Hour

// OptionsFromConfig returns the journal options for the daemon subsys
// (SCHEDD, HTTP_API, ...) from HTCondor configuration:
//
//   - <SUBSYS>_AUDIT_LOG: the active file. Default $(LOG)/<Subsys>AuditLog.
//     Defined but empty, it turns the journal off: OptionsFromConfig
//     returns Options with an empty Path and no error, and the caller
//     does not Open a journal.
//   - MAX_<SUBSYS>_AUDIT_LOG: the size at which it rotates. Default
//     $(MAX_DEFAULT_LOG).
//   - MAX_NUM_<SUBSYS>_AUDIT_LOG: rotated files kept. Default 1.
//   - AUDIT_FLUSH_INTERVAL: seconds between writes, at most 3600. Default
//     1; 0 writes each event as it arrives.
//   - AUDIT_COMMAND_LEVELS: the authorization levels whose allowed commands
//     are recorded. Default WRITE, ADMINISTRATOR, CONFIG.
//   - AUDIT_LOG_COMPRESS: how rotated files are compressed: zstd, gzip, or
//     a false value for none. Default zstd; a true value means zstd too.
//
// Sizes and counts are read as for every other HTCondor log (see
// logging.MaxLogSizeFromConfig). Host is FULL_HOSTNAME. The caller sets
// SessionKey and DaemonName.
func OptionsFromConfig(cfg *config.Config, subsys string) (Options, error) {
	if cfg == nil {
		return Options{}, fmt.Errorf("audit: no configuration")
	}
	subsys = strings.ToUpper(subsys)
	name := subsys + "_AUDIT"
	opts := Options{
		Subsys:        subsys,
		FlushInterval: DefaultFlushInterval,
		CommandLevels: DefaultCommandLevels,
	}
	if p, ok := cfg.Get(name + "_LOG"); ok {
		if strings.TrimSpace(p) == "" {
			return Options{Subsys: subsys}, nil
		}
		opts.Path = p
	} else if dir, ok := cfg.Get("LOG"); ok && dir != "" {
		opts.Path = filepath.Join(dir, logging.LogFileName(name))
	} else {
		return Options{}, fmt.Errorf("audit: neither %s_LOG nor LOG is set", name)
	}
	opts.MaxSize = logging.MaxLogSizeFromConfig(cfg, name)
	opts.MaxNum = logging.MaxNumLogsFromConfig(cfg, name)

	if s, ok := cfg.Get("AUDIT_FLUSH_INTERVAL"); ok && strings.TrimSpace(s) != "" {
		secs, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(secs) || secs < 0 || secs > maxFlushInterval.Seconds() {
			return Options{}, fmt.Errorf("audit: AUDIT_FLUSH_INTERVAL %q is not a number of seconds from 0 to %v", s, maxFlushInterval.Seconds())
		}
		opts.FlushInterval = time.Duration(secs * float64(time.Second))
	}
	if s, ok := cfg.Get("AUDIT_COMMAND_LEVELS"); ok {
		levels := config.SplitConfigList(s)
		for i, l := range levels {
			levels[i] = strings.ToUpper(l)
		}
		if levels == nil {
			levels = []string{}
		}
		opts.CommandLevels = levels
	}
	if s, ok := cfg.Get("AUDIT_LOG_COMPRESS"); ok && strings.TrimSpace(s) != "" {
		c, err := ParseCompression(s)
		if err != nil {
			return Options{}, fmt.Errorf("audit: AUDIT_LOG_COMPRESS: %w", err)
		}
		opts.Compression = c
	}
	if h, ok := cfg.Get("FULL_HOSTNAME"); ok {
		opts.Host = h
	}
	return opts, nil
}
