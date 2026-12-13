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

// Bounds of AUDIT_RATE_LIMIT (other than 0, which turns limiting off) and
// AUDIT_RATE_BURST.
const (
	minRateLimit = 0.001
	maxRateLimit = 1e6
	maxRateBurst = 1_000_000
)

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
//   - AUDIT_RATE_LIMIT: failure and denial events recorded per second from
//     one unauthenticated peer host for one Reason, from 0.001 to 1000000.
//     Default 1 (DefaultRateLimit); 0 records every one (Options.RateLimit
//     -1).
//   - AUDIT_RATE_BURST: how many of those are recorded at once before
//     AUDIT_RATE_LIMIT applies, from 1 to 1000000. Default 10
//     (DefaultRateBurst).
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
		RateLimit:     DefaultRateLimit,
		RateBurst:     DefaultRateBurst,
	}
	if p, ok := cfg.Get(LogParam(subsys)); ok {
		if strings.TrimSpace(p) == "" {
			return Options{Subsys: subsys}, nil
		}
		opts.Path = p
	} else if dir, ok := cfg.Get("LOG"); ok && dir != "" {
		opts.Path = filepath.Join(dir, FileName(subsys))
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
	if err := rateFromConfig(cfg, &opts); err != nil {
		return Options{}, err
	}
	if h, ok := cfg.Get("FULL_HOSTNAME"); ok {
		opts.Host = h
	}
	return opts, nil
}

// LogParam is the setting naming subsys's journal file, <SUBSYS>_AUDIT_LOG.
func LogParam(subsys string) string {
	return strings.ToUpper(subsys) + "_AUDIT_LOG"
}

// FileName is the journal's default file name in $(LOG): HttpApiAuditLog
// for HTTP_API.
func FileName(subsys string) string {
	return logging.LogFileName(strings.ToUpper(subsys) + "_AUDIT")
}

// rateFromConfig sets opts.RateLimit and RateBurst from AUDIT_RATE_LIMIT and
// AUDIT_RATE_BURST, leaving them alone when unset or blank.
func rateFromConfig(cfg *config.Config, opts *Options) error {
	if s, ok := cfg.Get("AUDIT_RATE_LIMIT"); ok && strings.TrimSpace(s) != "" {
		rate, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		switch {
		case err == nil && rate == 0:
			opts.RateLimit = -1
		case err != nil || math.IsNaN(rate) || rate < minRateLimit || rate > maxRateLimit:
			return fmt.Errorf("audit: AUDIT_RATE_LIMIT %q is not 0 (no limit) or a number of events per second from %s to %s",
				s, strconv.FormatFloat(minRateLimit, 'f', -1, 64), strconv.FormatFloat(maxRateLimit, 'f', -1, 64))
		default:
			opts.RateLimit = rate
		}
	}
	if s, ok := cfg.Get("AUDIT_RATE_BURST"); ok && strings.TrimSpace(s) != "" {
		burst, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || burst < 1 || burst > maxRateBurst {
			return fmt.Errorf("audit: AUDIT_RATE_BURST %q is not a whole number of events from 1 to %d", s, maxRateBurst)
		}
		opts.RateBurst = burst
	}
	return nil
}
