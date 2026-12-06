package htcondor

import "testing"

// TestSizeRoundingMatchesCondorSubmit guards that a size command rounds up
// the way condor_submit does, which is not the way arithmetic does.
//
// parse_int64_bytes (metric_units.cpp) computes
//
//	val = (int64_t)((val + fract) * mult + base-1) / base;
//
// in float64 and only then takes the integer. Past 2^53 bytes the sum no
// longer lands on a representable double, and rounding it up can carry the
// ceiling a whole unit further than the exact answer. Doing the same
// arithmetic in int64 gives the mathematically right result and the wrong
// job ad.
//
// The wanted values were measured against HTCondor 26.3.0.
func TestSizeRoundingMatchesCondorSubmit(t *testing.T) {
	cases := []struct {
		in   string
		base int64
		want int64
	}{
		// 10485760000000000 + 1048575 rounds to 10485760001048576, which
		// is exactly 10000000001 MiB -- one more than the exact ceiling.
		{"10000000000", unitMiB, 10000000001},
		{"10000000000.5", unitMiB, 10000000001},
		{"8589934592", unitMiB, 8589934593},
		{"9007199254", unitMiB, 9007199255},
		{"12000000000", unitMiB, 12000000001},
		{"17179869184", unitMiB, 17179869185},
		{"100000000000", unitMiB, 100000000001},

		// NOT tested here: 8796093022208 MiB is exactly 2^63 bytes, so the
		// product overflows int64 on both sides. Converting an out-of-range
		// float64 is undefined in Go and in C++, and the two platforms
		// disagree -- arm64 saturates, amd64 wraps negative. There is no
		// parity to assert at or past that boundary.

		// Large, but still exact.
		{"1000000000", unitMiB, 1000000000},
		{"5000000000", unitMiB, 5000000000},

		// Below the point where double precision runs out, the quirk does
		// not fire and the exact answer stands.
		{"0", unitMiB, 0},
		{"1", unitMiB, 1},
		{"1023", unitMiB, 1023},
		{"1024", unitMiB, 1024},
		{"1025", unitMiB, 1025},
		{"1000", unitMiB, 1000},
		{"2.2M", unitMiB, 3},
		{"1G", unitMiB, 1024},
		{"1K", unitMiB, 1},
	}
	for _, c := range cases {
		got, ok := parseSizeWithUnits(c.in, c.base)
		if !ok {
			t.Errorf("%q: refused", c.in)
			continue
		}
		if got != c.want {
			t.Errorf("%q = %d, want %d", c.in, got, c.want)
		}
	}
}
