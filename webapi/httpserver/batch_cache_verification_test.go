package httpserver

import (
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// A batch is computed once and shared, and whether it was read from the
// mirror depends on whether the computing request's caller passed the
// mirror's READ check. So that answer is part of the cache key: a caller
// the schedd has not accepted at READ is never handed a snapshot read out
// of the mirror for another credential of the same owner.
func TestBatchCacheKeysOnMirrorVerification(t *testing.T) {
	jobs, history := batchFixtureAds(t)
	// The mirror's copy lacks 601.1, so a snapshot read from it has one
	// live job where the schedd's has two.
	var mirrorJobs []*classad.ClassAd
	for _, ad := range jobs {
		c, _ := ad.EvaluateAttrInt("ClusterId")
		p, _ := ad.EvaluateAttrInt("ProcId")
		if c == 601 && p == 1 {
			continue
		}
		mirrorJobs = append(mirrorJobs, ad)
	}
	run := func(warmWithVerified bool) (verified, unverified int) {
		f := batchFixtureFrom(t, jobs, history)
		withBatchMirror(t, f, mirrorJobs, history, batchMirror{})
		if warmWithVerified {
			verified = f.batch(t, "/api/v1/batches/601", f.bearer(t, "alice")).LiveJobs
		}
		// alice's session credential is one the schedd refused at READ.
		f.s.mirrorReaders.put("alice", "", time.Hour)
		return verified, f.batch(t, "/api/v1/batches/601", f.session(t, "alice")).LiveJobs
	}
	_, cold := run(false)
	verified, warm := run(true)
	if verified != 1 {
		t.Fatalf("the verified bearer read %d live jobs, want the mirror's 1; the fixture is not exercising the mirror", verified)
	}
	if cold != 2 || warm != cold {
		t.Errorf("unverified caller: %d live jobs on a cold cache, %d after a verified read; want the schedd's 2 both times", cold, warm)
	}
}
