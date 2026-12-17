package config

import (
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// paramIntegerCases are values as param() hands them to param_integer,
// already macro-expanded, with what condor 26.2.0's $INT() made of each
// (string_is_long_param, which param_integer also calls). cpp is the
// result, or ok false where HTCondor finds no integer. lossy marks the
// readings ParseInteger refuses although HTCondor gives a number: a
// fraction, a boolean, and a number out of an int64's range, which
// HTCondor saturates, reads as 0 or wraps.
var paramIntegerCases = []struct {
	raw   string
	cpp   int64
	ok    bool
	lossy bool
}{
	{raw: "2048", cpp: 2048, ok: true},
	{raw: "0", cpp: 0, ok: true},
	{raw: "-3", cpp: -3, ok: true},
	{raw: "+4", cpp: 4, ok: true},
	{raw: "007", cpp: 7, ok: true},
	{raw: "8 * 3600", cpp: 28800, ok: true},
	{raw: "86400 + 30 * 60", cpp: 88200, ok: true},
	{raw: "2 * (3 + 4)", cpp: 14, ok: true},
	{raw: "7/2", cpp: 3, ok: true},
	{raw: "-7/2", cpp: -3, ok: true},
	{raw: "1.5 * 3600", cpp: 5400, ok: true},
	{raw: "1e3", cpp: 1000, ok: true},
	{raw: "2.0", cpp: 2, ok: true},
	{raw: "int(2.7)", cpp: 2, ok: true},
	{raw: "ifThenElse(true, 3, 4)", cpp: 3, ok: true},
	{raw: "9223372036854775807", cpp: math.MaxInt64, ok: true},
	{raw: "-9223372036854775808", cpp: math.MinInt64, ok: true},
	{raw: "-(9223372036854775807) - 1", cpp: math.MinInt64, ok: true},
	{raw: "99999999999999999999", cpp: math.MaxInt64, ok: true, lossy: true},
	{raw: "-99999999999999999999", cpp: math.MinInt64, ok: true, lossy: true},
	{raw: "9223372036854775808", cpp: math.MaxInt64, ok: true, lossy: true},
	{raw: "99999999999999999999 * 1", cpp: 0, ok: true, lossy: true},
	{raw: "9223372036854775807 + 1", cpp: math.MinInt64, ok: true, lossy: true},
	{raw: "4611686018427387904 * 2 / 2", cpp: -4611686018427387904, ok: true, lossy: true},
	{raw: "1.5", cpp: 1, ok: true, lossy: true},
	{raw: "-1.5", cpp: -1, ok: true, lossy: true},
	{raw: "3600 / 7.0", cpp: 514, ok: true, lossy: true},
	{raw: "true", cpp: 1, ok: true, lossy: true},
	{raw: "false", cpp: 0, ok: true, lossy: true},
	{raw: "2 > 1", cpp: 1, ok: true, lossy: true},
	{raw: "2G"},
	{raw: "1000M"},
	{raw: "8h"},
	{raw: "0x10"},
	{raw: "nonsense"},
	{raw: "StartIdleTime * 2"},
	{raw: "undefined"},
	{raw: "error"},
	{raw: `"5"`},
	{raw: "1/0"},
	{raw: "8 * $(HOUR)"},
	{raw: ""},
}

func TestParseIntegerFollowsParamInteger(t *testing.T) {
	for _, tc := range paramIntegerCases {
		// The exact port, which $INT() uses, matches HTCondor everywhere.
		n, ok := stringIsLongParam(tc.raw)
		if ok != tc.ok || (ok && n != tc.cpp) {
			t.Errorf("stringIsLongParam(%q) = %d, %v; HTCondor: %d, %v", tc.raw, n, ok, tc.cpp, tc.ok)
		}
		got, err := ParseInteger(tc.raw)
		switch {
		case !tc.ok || tc.lossy:
			if err == nil {
				t.Errorf("ParseInteger(%q) = %d, want an error", tc.raw, got)
			}
		case err != nil:
			t.Errorf("ParseInteger(%q): %v, want %d", tc.raw, err, tc.cpp)
		case got != tc.cpp:
			t.Errorf("ParseInteger(%q) = %d, want %d", tc.raw, got, tc.cpp)
		}
	}
}

// The table above against the installed HTCondor, value by value, as
// $INT(X) for X = value: string_is_long_param, the reading
// param_integer makes of a parameter's expanded value.
func TestParseIntegerMatchesCondorConfigVal(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range paramIntegerCases {
		if strings.Contains(tc.raw, "$") || tc.raw == "" {
			continue // not a value param() would hand over
		}
		root := filepath.Join(dir, "condor_config")
		writeFile(t, root, "USER_CONFIG_FILE =\nX = "+tc.raw+"\nR = $INT(X)\n")
		// A value $INT() cannot read leaves R undefined, and the tool
		// exits non-zero.
		raw, runErr := runCondorConfigVal(t, root, nil, "R")
		out := strings.TrimSpace(raw)
		want, err := strconv.ParseInt(out, 10, 64)
		cppOK := runErr == nil && err == nil
		if cppOK != tc.ok || (cppOK && want != tc.cpp) {
			t.Errorf("%q: the table says %d, %v; condor_config_val says %q", tc.raw, tc.cpp, tc.ok, out)
			continue
		}
		got, perr := ParseInteger(tc.raw)
		switch {
		case !cppOK || tc.lossy:
			if perr == nil {
				t.Errorf("ParseInteger(%q) = %d; condor_config_val %q, want a refusal", tc.raw, got, out)
			}
		case perr != nil || got != want:
			t.Errorf("ParseInteger(%q) = %d, %v; condor_config_val says %d", tc.raw, got, perr, want)
		}
	}
}

// IntKnob evaluates expressions, reading the value after expansion, and
// still reports what it cannot read.
func TestIntKnobEvaluatesExpressions(t *testing.T) {
	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, TimeConstants: true})
	if err := c.ReadSource("t", strings.NewReader(strings.Join([]string{
		"TOKEN_LIFETIME = 8 * $(HOUR)",
		"MEMORY_MB = 2 * 1024",
		"HALF = 1.5",
		"FLAG = true",
		"UNIT = 2G",
		"",
	}, "\n"))); err != nil {
		t.Fatal(err)
	}
	var reported []string
	c.SetKnobErrorHandler(func(k Knob, raw string, _ error) {
		reported = append(reported, k.Name()+"="+raw)
	})
	for name, want := range map[string]int64{
		"TOKEN_LIFETIME": 8 * 3600,
		"MEMORY_MB":      2048,
		"HALF":           -1,
		"FLAG":           -1,
		"UNIT":           -1,
	} {
		if got := DefineInt(name, -1, Startup, "").Get(c); got != want {
			t.Errorf("%s = %d, want %d", name, got, want)
		}
	}
	if len(reported) != 3 {
		t.Errorf("reported %q, want HALF, FLAG and UNIT", reported)
	}
}

func TestSecondsKnob(t *testing.T) {
	k := DefineSeconds("FLEETD_SESSION_LIFETIME", 8*time.Hour, Reconfig, "doc")
	if k.Default() != 8*time.Hour || k.Name() != "FLEETD_SESSION_LIFETIME" || k.Scope() != Reconfig {
		t.Fatalf("declaration not kept: %v %q %v", k.Default(), k.Name(), k.Scope())
	}
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{"300", 5 * time.Minute},
		{"30 * 60", 30 * time.Minute},
		{"1.5 * 3600", 90 * time.Minute},
		{"0", 0},
		{"-1", -time.Second},
		// Out of an int64's range: malformed, not saturated.
		{"99999999999999999999", 8 * time.Hour},
		{"-99999999999999999999", 8 * time.Hour},
		// In range, but too long for a time.Duration: the longest.
		{"9223372036854775807", time.Duration(math.MaxInt64)},
		{"-9223372036854775807", time.Duration(math.MinInt64)},
		// A Go duration is not seconds; it is malformed here.
		{"30s", 8 * time.Hour},
		{"8h", 8 * time.Hour},
		{"1.5", 8 * time.Hour},
		{"", 8 * time.Hour},
	} {
		if got := k.Get(fakeSource{"FLEETD_SESSION_LIFETIME": tc.raw}); got != tc.want {
			t.Errorf("Get(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	if v, ok := k.Lookup(fakeSource{}); ok || v != 8*time.Hour {
		t.Errorf("Lookup of an absent value = (%v, %v)", v, ok)
	}
	if v, ok := k.Lookup(fakeSource{"FLEETD_SESSION_LIFETIME": "60"}); !ok || v != time.Minute {
		t.Errorf("Lookup(60) = (%v, %v)", v, ok)
	}

	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true, TimeConstants: true})
	if err := c.ReadSource("t", strings.NewReader("FLEETD_SESSION_LIFETIME = 2 * 24 * $(HOUR)\n")); err != nil {
		t.Fatal(err)
	}
	if got := k.Get(c); got != 48*time.Hour {
		t.Errorf("2 * 24 * $(HOUR) = %v, want 48h", got)
	}
	var gotErr error
	c.SetKnobErrorHandler(func(_ Knob, _ string, err error) { gotErr = err })
	c.Set("FLEETD_SESSION_LIFETIME", "8h")
	if got := k.Get(c); got != 8*time.Hour || gotErr == nil {
		t.Errorf("8h = %v, reported %v; want the default and a report", got, gotErr)
	}
}

// DurationKnob is unchanged: a bare number is still not a duration.
func TestDurationKnobStillWantsAUnit(t *testing.T) {
	k := DefineDuration("D", time.Minute, Startup, "")
	for raw, want := range map[string]time.Duration{"30s": 30 * time.Second, "300": time.Minute, "8 * 3600": time.Minute, "0": 0} {
		if got := k.Get(fakeSource{"D": raw}); got != want {
			t.Errorf("Get(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestParseIntegerErrorIsPlain(t *testing.T) {
	_, err := ParseInteger("2G")
	if err == nil || strings.Contains(err.Error(), "strconv") || !errors.Is(err, errNotWholeNumber) {
		t.Errorf("ParseInteger(2G) error = %v", err)
	}
	if _, err := ParseInteger("1.5"); err == nil || !strings.Contains(err.Error(), "1.5") {
		t.Errorf("ParseInteger(1.5) error = %v, want it to name the value", err)
	}
}

// The edge of an int64 as a real: 2^63 is the first value that does not
// fit, and -2^63 the last that does. Each is exact as a float64.
func TestParseIntegerRealBoundary(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"-9223372036854775808.0", math.MinInt64},
		{"9223372036854774784.0", 9223372036854774784}, // the largest float64 below 2^63
		{"-9223372036854774784.0", -9223372036854774784},
	} {
		if got, err := ParseInteger(tc.raw); err != nil || got != tc.want {
			t.Errorf("ParseInteger(%q) = %d, %v; want %d", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{
		"9223372036854775808.0",
		"9223372036854775807.0",  // rounds to 2^63
		"-9223372036854777856.0", // the next float64 below -2^63
		"1e19",
		"-1e19",
		"1e400",
	} {
		got, err := ParseInteger(raw)
		if !errors.Is(err, errOutOfRange) {
			t.Errorf("ParseInteger(%q) = %d, %v; want out of range", raw, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "whole number") {
			t.Errorf("ParseInteger(%q): %v; it is whole, but out of range", raw, err)
		}
	}
}

// IntKnob refuses an out-of-range value as malformed, and reports it,
// where it once saturated.
func TestIntKnobRefusesOutOfRange(t *testing.T) {
	var reported []string
	c := NewEmptyWithOptions(ConfigOptions{SkipDefaults: true})
	c.SetKnobErrorHandler(func(_ Knob, raw string, err error) {
		reported = append(reported, raw+": "+err.Error())
	})
	k := DefineInt("N", 7, Startup, "")
	for _, raw := range []string{"99999999999999999999", "9223372036854775807 * 2", "1 << 63", "x * 99999999999999999999"} {
		c.Set("N", raw)
		if got := k.Get(c); got != 7 {
			t.Errorf("N = %q read as %d, want the default", raw, got)
		}
	}
	if len(reported) != 4 {
		t.Errorf("reported %q, want 4 reports", reported)
	}
	for _, r := range reported {
		if !strings.Contains(r, "out of range") {
			t.Errorf("report %q does not say out of range", r)
		}
	}
}
