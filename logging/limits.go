package logging

import (
	"math"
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

// ParseLogSize parses a log size as HTCondor's dprintf_parse_log_size
// reads MAX_<NAME>_LOG: an integer, optionally signed, then optionally a
// unit, with spaces allowed around both. The units are B (bytes), K, M, G
// and T (powers of 1024), in any case and optionally followed by more
// letters ("Kb", "MiB", "Gbytes"). A lowercase m alone, or Min, is minutes,
// and S, H, D and W are times: HTCondor rotates such a log by time, which
// these logs do not, so they are not sizes. A negative size, a fraction, an
// unknown unit, or a size that overflows is not a size either.
func ParseLogSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	end := 0
	if end < len(s) && (s[end] == '+' || s[end] == '-') {
		end++
	}
	digits := end
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == digits {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:end], 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	shift, ok := logSizeShift(strings.TrimSpace(s[end:]))
	if !ok || n > math.MaxInt64>>shift {
		return 0, false
	}
	return n << shift, true
}

// logSizeShift returns the power of two a ParseLogSize unit multiplies by.
func logSizeShift(unit string) (uint, bool) {
	for i := 0; i < len(unit); i++ {
		c := unit[i] | 0x20 // lower case, for letters
		if c < 'a' || c > 'z' {
			return 0, false
		}
	}
	switch {
	case unit == "":
		return 0, true
	case unit == "M":
		return 20, true
	case len(unit) >= 2 && (unit[0]|0x20) == 'm':
		u := strings.ToUpper(unit)
		if u[1] != 'B' && !strings.HasPrefix(u, "MIB") {
			return 0, false // minutes, or not a unit
		}
		return 20, true
	}
	switch unit[0] | 0x20 {
	case 'b':
		return 0, true
	case 'k':
		return 10, true
	case 'g':
		return 30, true
	case 't':
		return 40, true
	}
	return 0, false
}
