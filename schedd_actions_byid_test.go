package htcondor

import (
	"errors"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/internal/testnet"
)

// An AR_LONG answer gives each job its own result, and the counts are the
// jobs'.
func TestParseJobActionResultsPerJob(t *testing.T) {
	ad := classad.New()
	_ = ad.Set("ActionResultType", int64(AR_LONG))
	_ = ad.Set("job_12_0", int64(AR_SUCCESS))
	_ = ad.Set("job_13_0", int64(AR_NOT_FOUND))
	_ = ad.Set("Job_14_2", int64(AR_ALREADY_DONE))
	_ = ad.Set("cluster_15", int64(AR_SUCCESS)) // a cluster, not a job
	_ = ad.Set("job_x_0", int64(AR_SUCCESS))
	r := parseJobActionResults(ad)
	want := map[string]ActionResult{"12.0": AR_SUCCESS, "13.0": AR_NOT_FOUND, "14.2": AR_ALREADY_DONE}
	if len(r.Jobs) != len(want) {
		t.Fatalf("jobs %v", r.Jobs)
	}
	for id, res := range want {
		if r.Jobs[id] != res {
			t.Errorf("%s: %d, want %d", id, r.Jobs[id], res)
		}
	}
	if r.Success != 1 || r.NotFound != 1 || r.AlreadyDone != 1 || r.Attempted() != 3 {
		t.Errorf("counts %+v", r)
	}
	// A totals answer has no per-job results.
	tot := classad.New()
	_ = tot.Set("result_total_1", int64(2))
	if r := parseJobActionResults(tot); r.Jobs != nil || r.Success != 2 {
		t.Errorf("totals %+v", r)
	}
}

func TestActOnJobsByIDRefusesOtherActions(t *testing.T) {
	if _, err := NewSchedd("s", testnet.HangUpAddr(t)).ActOnJobsByID(t.Context(), JA_VACATE_JOBS, []string{"1.0"}, ""); err == nil {
		t.Fatal("vacate accepted")
	}
	if _, err := NewSchedd("s", testnet.HangUpAddr(t)).ActOnJobsByID(t.Context(), JA_HOLD_JOBS, nil, ""); err == nil {
		t.Fatal("no ids accepted")
	}
}

// The history queue's "undefined in remote configuration" answer is
// ErrHistoryNotConfigured; other errors are not.
func TestHistoryQueryErrorNotConfigured(t *testing.T) {
	final := classad.New()
	_ = final.Set("ErrorCode", int64(5))
	_ = final.Set("ErrorString", "HISTORY undefined in remote configuration. No such related history to be queried.")
	err := finishHistory(final, 0, nil)
	var he *HistoryQueryError
	if !errors.Is(err, ErrHistoryNotConfigured) || !errors.As(err, &he) || he.Code != 5 ||
		err.Error() != "history query error 5: HISTORY undefined in remote configuration. No such related history to be queried." {
		t.Fatalf("%v", err)
	}
	_ = final.Set("ErrorCode", int64(4))
	if err := finishHistory(final, 0, nil); err == nil || errors.Is(err, ErrHistoryNotConfigured) {
		t.Fatalf("code 4: %v", err)
	}
}
