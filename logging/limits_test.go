package logging

import "testing"

// ParseLogSize accepts what HTCondor's dprintf_parse_log_size accepts as a
// size.
func TestParseLogSize(t *testing.T) {
	for in, want := range map[string]int64{
		"10485760":            10485760,
		"+5":                  5,
		"10 Mb":               10 << 20,
		"10M":                 10 << 20,
		"10 MiB":              10 << 20,
		"512k":                512 << 10,
		"1G":                  1 << 30,
		"2 Gbytes":            2 << 30,
		"100b":                100,
		" 7 ":                 7,
		"0":                   0,
		"9007199254740993":    9007199254740993, // above 2^53: exact
		"9223372036854775807": 9223372036854775807,
		"8388607 T":           8388607 << 40,
	} {
		if got, ok := ParseLogSize(in); !ok || got != want {
			t.Errorf("ParseLogSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{
		"", "Mb", "-1", "10 Q", "ten", "1.5 KB", "10m", "10 min", "1h", "2 d",
		"8388608 T", "99999999999999999999", "10 K B",
	} {
		if got, ok := ParseLogSize(in); ok {
			t.Errorf("ParseLogSize(%q) = %d, want failure", in, got)
		}
	}
}
