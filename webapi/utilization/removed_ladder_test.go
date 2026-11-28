package utilization

import (
	"encoding/json"
	"strings"
	"testing"
)

// A job removed for outgrowing the top rung of its retry ladder has no
// known starting request (startMemory), so its peak is bounded by what it
// used alone. It used to be max(usage, NaN) -- NaN -- which reached the
// workflow's memory figures and made the whole response impossible to
// encode, failing the Utilization request for any window holding such a
// job. Without a usage figure either, the job says nothing about its peak.
func TestRemovedLadderJobLeavesTheAnalysisEncodable(t *testing.T) {
	lost := climbedTwice
	lost.lost = true
	for _, c := range []struct {
		name     string
		dropUsed bool
	}{{"with usage", false}, {"without usage", true}} {
		t.Run(c.name, func(t *testing.T) {
			var jobs []Job
			for i := range 20 {
				jobs = append(jobs, FromAd(ladderAd(i, climbedTwice, true), ""))
			}
			ad := ladderAd(99, lost, true)
			if c.dropUsed {
				ad.Delete("MemoryUsage")
			}
			jobs = append(jobs, FromAd(ad, ""))

			resp := Analyze(jobs, Options{Days: 30})
			b, err := json.Marshal(resp)
			if err != nil {
				t.Fatalf("the analysis cannot be encoded: %v", err)
			}
			if strings.Contains(string(b), "NaN") {
				t.Errorf("NaN in the response")
			}
			mj, ok := memorySample(&jobs[len(jobs)-1])
			switch {
			case c.dropUsed && ok:
				t.Errorf("a sample with peak %v from a job that recorded neither usage nor its start", mj.peak)
			case !c.dropUsed && (!ok || mj.peak != lost.peak+99 || !mj.atLeast):
				t.Errorf("sample ok=%v peak=%v atLeast=%v; want its usage %v as a lower bound", ok, mj.peak, mj.atLeast, lost.peak+99)
			}
		})
	}
}
