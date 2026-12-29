package htcondor

import (
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// The skip timestamp is read when the schedd publishes it and left 0 when it
// does not, as older schedds do.
func TestParseStartupLimitAdLastSkipped(t *testing.T) {
	ad, err := classad.Parse(`[StartupLimitUUID = "u1"; StartupLimitJobsSkipped = 7; StartupLimitLastSkippedTime = 1798513692; StartupLimitLastIgnoredTime = 1798513600]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := parseStartupLimitAd(ad)
	if got.LastSkipped != 1798513692 || got.LastIgnored != 1798513600 || got.JobsSkipped != 7 {
		t.Errorf("parsed %+v", got)
	}

	old, err := classad.Parse(`[StartupLimitUUID = "u2"; StartupLimitJobsSkipped = 7]`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := parseStartupLimitAd(old); got.LastSkipped != 0 {
		t.Errorf("LastSkipped = %d from an ad without it", got.LastSkipped)
	}
}
