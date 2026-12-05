package logging

import (
	"strconv"
	"strings"

	"github.com/htcondor/golang-htcondor/config"
)

// LogFileName returns the file name HTCondor gives the log called name in
// $(LOG): FOO_BAR is FooBarLog, and an empty name is DaemonLog.
func LogFileName(name string) string {
	return daemonNameToCamelCase(name)
}

// MaxLogSizeFromConfig returns the size in bytes at which the log called name
// rotates: MAX_<NAME>_LOG, else MAX_DEFAULT_LOG, else DefaultMaxLogSize. A
// value that does not parse as a positive size is ignored. See ParseLogSize
// for the accepted forms.
func MaxLogSizeFromConfig(cfg *config.Config, name string) int64 {
	if cfg == nil {
		return DefaultMaxLogSize
	}
	for _, param := range []string{"MAX_" + strings.ToUpper(name) + "_LOG", "MAX_DEFAULT_LOG"} {
		if s, ok := cfg.Get(param); ok && s != "" {
			if size, ok := ParseLogSize(s); ok && size > 0 {
				return size
			}
		}
	}
	return DefaultMaxLogSize
}

// MaxNumLogsFromConfig returns how many rotated files of the log called name
// are kept: MAX_NUM_<NAME>_LOG, else DefaultMaxNumLogs. A value that is not a
// positive integer is ignored.
func MaxNumLogsFromConfig(cfg *config.Config, name string) int {
	if cfg == nil {
		return DefaultMaxNumLogs
	}
	param := "MAX_NUM_" + strings.ToUpper(name) + "_LOG"
	if s, ok := cfg.Get(param); ok && s != "" {
		if num, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && num > 0 {
			return num
		}
	}
	return DefaultMaxNumLogs
}

// ParseLogSize parses a log size as HTCondor writes one: a number of bytes,
// optionally followed by a unit K, M, G or T (powers of 1024, in any case,
// optionally followed by b or B, with optional space between). "10485760",
// "10 Mb" and "512k" are all sizes. A fractional number is rounded up to a
// whole byte.
func ParseLogSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && (s[end] >= '0' && s[end] <= '9' || s[end] == '.') {
		end++
	}
	if end == 0 {
		return 0, false
	}
	num, err := strconv.ParseFloat(s[:end], 64)
	if err != nil {
		return 0, false
	}
	unit := strings.ToLower(strings.TrimSpace(s[end:]))
	unit = strings.TrimSuffix(unit, "b")
	mult := 1.0
	switch unit {
	case "":
	case "k":
		mult = 1 << 10
	case "m":
		mult = 1 << 20
	case "g":
		mult = 1 << 30
	case "t":
		mult = 1 << 40
	default:
		return 0, false
	}
	v := num * mult
	if v >= 1<<63 {
		return 0, false
	}
	n := int64(v)
	if float64(n) < v {
		n++
	}
	return n, true
}
