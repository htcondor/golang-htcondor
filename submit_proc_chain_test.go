package htcondor

import (
	"strings"
	"testing"
)

// TestProcAdsChainToTheClusterAd pins that every proc after the first starts
// from the first proc's ad.
//
// condor_submit folds proc 0's ad into its base ad and chains each later proc
// ad to it (SubmitHash::fold_job_into_base_ad), so the `job->Lookup` guards in
// the Set* functions see what proc 0 settled on. Building each proc's ad from
// nothing instead made those guards answer differently per proc.
//
// The visible case is OnExitRemove with retries on: SetJobRetries leaves an
// OnExitRemove that is already on the ad alone, so proc 0's expression is the
// one the whole cluster gets -- $(Process) frozen at 0 and all. Measured
// against HTCondor's own parser (SubmitHash).
func TestProcAdsChainToTheClusterAd(t *testing.T) {
	t.Run("retry-wrapped OnExitRemove is proc 0's", func(t *testing.T) {
		src := "executable = /bin/sleep\nmax_retries = 0\non_exit_remove = ($(Process) == JobStatus)\nqueue 2\n"
		got := procAttrs(t, src, "OnExitRemove")
		want := []string{
			"NumJobCompletions > JobMaxRetries || ExitCode is 0 || (0 == JobStatus)",
			"NumJobCompletions > JobMaxRetries || ExitCode is 0 || (0 == JobStatus)",
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("OnExitRemove = %q, want %q", got, want)
		}
	})

	// Without retries the expression is the submitter's own and is written
	// afresh for every proc, so $(Process) still counts.
	t.Run("without retries each proc expands its own", func(t *testing.T) {
		src := "executable = /bin/sleep\non_exit_remove = ($(Process) == JobStatus)\nqueue 2\n"
		got := procAttrs(t, src, "OnExitRemove")
		want := []string{"(0 == JobStatus)", "(1 == JobStatus)"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("OnExitRemove = %q, want %q", got, want)
		}
	})

	// The chain does not freeze a per-proc attribute that every proc writes.
	t.Run("per-proc attributes still differ", func(t *testing.T) {
		src := "executable = /bin/sleep\nmax_retries = 0\noutput = out.$(Process)\nqueue 2\n"
		got := procAttrs(t, src, "Out")
		if len(got) != 2 || got[0] == got[1] {
			t.Errorf("Out = %q, want two different names", got)
		}
	})
}

// procAttrs submits src and returns one attribute's unparsed value from each
// proc ad, or "<absent>" where the proc has none.
func procAttrs(t *testing.T, src, attr string) []string {
	t.Helper()
	sf, err := ParseSubmitFile(strings.NewReader(src))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res, err := sf.Submit(1)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	out := make([]string, 0, len(res.ProcAds))
	for _, ad := range res.ProcAds {
		expr, ok := ad.Lookup(attr)
		if !ok || expr == nil {
			out = append(out, "<absent>")
			continue
		}
		out = append(out, expr.Unparse())
	}
	return out
}
