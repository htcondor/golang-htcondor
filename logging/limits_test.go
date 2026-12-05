package logging

import "testing"

func TestParseLogSize(t *testing.T) {
	for in, want := range map[string]int64{
		"10485760": 10485760,
		"10 Mb":    10 << 20,
		"512k":     512 << 10,
		"1G":       1 << 30,
		"1.5 KB":   1536,
		" 7 ":      7,
	} {
		if got, ok := ParseLogSize(in); !ok || got != want {
			t.Errorf("ParseLogSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "Mb", "10 Q", "ten"} {
		if got, ok := ParseLogSize(in); ok {
			t.Errorf("ParseLogSize(%q) = %d, want failure", in, got)
		}
	}
}
