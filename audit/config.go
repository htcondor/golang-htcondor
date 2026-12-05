package audit

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/logging"
)

// DefaultFlushInterval is AUDIT_FLUSH_INTERVAL's default.
const DefaultFlushInterval = time.Second

// OptionsFromConfig returns the journal options for the daemon subsys
// (SCHEDD, HTTP_API, ...) from HTCondor configuration:
//
//   - <SUBSYS>_AUDIT_LOG: the active file. Default $(LOG)/<Subsys>AuditLog.
//   - MAX_<SUBSYS>_AUDIT_LOG: the size at which it rotates. Default
//     $(MAX_DEFAULT_LOG).
//   - MAX_NUM_<SUBSYS>_AUDIT_LOG: rotated files kept. Default 1.
//   - AUDIT_FLUSH_INTERVAL: seconds between writes. Default 1; 0 writes
//     each event as it arrives.
//   - AUDIT_COMMAND_LEVELS: the authorization levels whose allowed commands
//     are recorded. Default WRITE, ADMINISTRATOR, CONFIG.
//   - AUDIT_LOG_COMPRESS: gzip rotated files. Default true.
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
		Compress:      true,
		FlushInterval: DefaultFlushInterval,
		CommandLevels: DefaultCommandLevels,
	}
	if p, ok := cfg.Get(name + "_LOG"); ok && p != "" {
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
		if err != nil || secs < 0 {
			return Options{}, fmt.Errorf("audit: AUDIT_FLUSH_INTERVAL %q is not a number of seconds", s)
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
		b, ok := config.StringIsBooleanParam(s)
		if !ok {
			return Options{}, fmt.Errorf("audit: AUDIT_LOG_COMPRESS %q is not a boolean", s)
		}
		opts.Compress = b
	}
	if h, ok := cfg.Get("FULL_HOSTNAME"); ok {
		opts.Host = h
	}
	return opts, nil
}
