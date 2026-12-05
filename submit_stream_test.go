package htcondor

import (
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// hugeQueue asks for four billion jobs. The number is the one the nightly
// fuzzer reached (`queue 0000004000000000`, whose leading zeros fall off),
// and it is the shape that matters: the count comes from the submit file,
// so anything sized by it is sized by text the submitter chose.
const hugeQueue = "executable = /bin/sleep\nqueue 4000000000\n"

func parseSubmit(t *testing.T, src string, params SubmitParams) *SubmitFile {
	t.Helper()
	sf, err := ParseSubmitFileWithOptions(strings.NewReader(src), SubmitParseOptions{Params: params})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return sf
}

// TestSubmitRefusesMoreThanMaxJobsPerSubmission pins that Submit checks the
// count BEFORE it builds anything. It holds every ad at once, so a count it
// cannot hold has to be refused rather than attempted.
//
// Without the check this did not return: it reserved a slice of four
// billion pointers and then set about filling it.
func TestSubmitRefusesMoreThanMaxJobsPerSubmission(t *testing.T) {
	sf := parseSubmit(t, hugeQueue, nil)

	done := make(chan error, 1)
	go func() {
		_, err := sf.Submit(1)
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Submit accepted four billion jobs")
		}
		for _, want := range []string{"MAX_JOBS_PER_SUBMISSION", "4000000000", "SubmitEach"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Submit did not refuse the submission; it is building the ads")
	}
}

// TestMaxJobsPerSubmissionComesFromConfig pins that the limit is the knob
// rather than a number of this library's own, so an access point that has
// raised MAX_JOBS_PER_SUBMISSION is not held to someone else's ceiling.
func TestMaxJobsPerSubmissionComesFromConfig(t *testing.T) {
	src := "executable = /bin/sleep\nqueue 50\n"

	if _, err := parseSubmit(t, src, SubmitParamMap{"MAX_JOBS_PER_SUBMISSION": "10"}).Submit(1); err == nil {
		t.Error("a limit of 10 accepted 50 jobs")
	}

	res, err := parseSubmit(t, src, SubmitParamMap{"MAX_JOBS_PER_SUBMISSION": "100"}).Submit(1)
	if err != nil {
		t.Fatalf("a limit of 100 refused 50 jobs: %v", err)
	}
	if len(res.ProcAds) != 50 {
		t.Errorf("built %d ads, want 50", len(res.ProcAds))
	}

	// A value that does not parse is not a limit of zero. param_integer
	// falls back to the default, and so does this.
	if _, err := parseSubmit(t, src, SubmitParamMap{"MAX_JOBS_PER_SUBMISSION": "lots"}).Submit(1); err != nil {
		t.Errorf("an unparseable limit refused an ordinary submission: %v", err)
	}
}

// TestSubmitEachIsLazy is the other half, and the reason Submit can afford
// to refuse: SubmitEach builds an ad only when one is asked for, so a caller
// that wants two of four billion pays for two.
//
// Completing at all is the assertion. An eager implementation would still be
// building when the test timed out.
func TestSubmitEachIsLazy(t *testing.T) {
	sf := parseSubmit(t, hugeQueue, nil)

	done := make(chan int, 1)
	go func() {
		n := 0
		for ad, err := range sf.SubmitEach(1) {
			if err != nil {
				t.Errorf("SubmitEach: %v", err)
				break
			}
			if ad == nil {
				t.Error("SubmitEach yielded a nil ad with no error")
				break
			}
			n++
			if n == 2 {
				break
			}
		}
		done <- n
	}()

	select {
	case n := <-done:
		if n != 2 {
			t.Errorf("took %d ads, want 2", n)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("SubmitEach did not stop when the range stopped; it is not lazy")
	}
}

// TestSubmitEachAgreesWithSubmit pins that the two produce the same ads, so
// the streaming path is not a second implementation that can drift. Submit
// is built on SubmitEach, and this is what says so. The two are separate
// submissions, each reading the clock once, so QDate is compared only for
// being there: it differs whenever they straddle a second.
func TestSubmitEachAgreesWithSubmit(t *testing.T) {
	const src = "executable = /bin/sleep\narguments = $(Process)\noutput = o.$(Process)\nqueue 4\n"

	withoutQDate := func(what string, i int, ad *classad.ClassAd) string {
		t.Helper()
		if _, ok := ad.EvaluateAttrInt("QDate"); !ok {
			t.Errorf("%s proc %d has no QDate", what, i)
		}
		ad.Delete("QDate")
		return ad.String()
	}

	res, err := parseSubmit(t, src, nil).Submit(1)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	var streamed []string
	for ad, err := range parseSubmit(t, src, nil).SubmitEach(1) {
		if err != nil {
			t.Fatalf("SubmitEach: %v", err)
		}
		streamed = append(streamed, withoutQDate("SubmitEach", len(streamed), ad))
	}

	if len(streamed) != len(res.ProcAds) {
		t.Fatalf("SubmitEach gave %d ads, Submit gave %d", len(streamed), len(res.ProcAds))
	}
	for i, ad := range res.ProcAds {
		if got := withoutQDate("Submit", i, ad); got != streamed[i] {
			t.Errorf("proc %d differs:\n Submit: %s\n   Each: %s", i, got, streamed[i])
		}
	}
}

// TestQueueCountSaturatesInsteadOfWrapping pins that a count built from a
// multiplication cannot come out negative.
//
// `queue N in (a b c)` is rows times repeats, and both come from the file,
// so the product is a number the file chooses. int multiplication wraps:
// `queue 4000000000000000000 in (a b c)` gave a count of about -6.4e18,
// which is not merely wrong but the one value that defeats every "more than
// the limit" guard and then reaches make() as a negative capacity.
func TestQueueCountSaturatesInsteadOfWrapping(t *testing.T) {
	cases := []string{
		"executable = /bin/sleep\nqueue 4000000000000000000 in (a b c)\n",
		"executable = /bin/sleep\nqueue 9223372036854775807 in (a b)\n",
	}
	for _, src := range cases {
		t.Run(strings.TrimSuffix(strings.TrimPrefix(src, "executable = /bin/sleep\n"), "\n"), func(t *testing.T) {
			sf := parseSubmit(t, src, nil)
			if got := sf.QueueCount(); got < 0 {
				t.Fatalf("QueueCount() = %d, want a saturated positive count", got)
			}
			// And the refusal, rather than a panic from make().
			if _, err := sf.Submit(1); err == nil {
				t.Error("Submit accepted a saturated count")
			}
		})
	}
}

// TestQueueTotalSaturates covers the arithmetic directly, including the
// edges a submit file cannot easily reach.
func TestQueueTotalSaturates(t *testing.T) {
	const maxInt = int(^uint(0) >> 1)
	cases := []struct {
		rows, repeats, want int
	}{
		{3, 4, 12},
		{0, 5, 0},
		{5, 0, 0},
		{-1, 5, 0},
		{5, -1, 0},
		{maxInt, 2, maxInt},
		{2, maxInt, maxInt},
		{maxInt, 1, maxInt},
		{1, maxInt, maxInt},
	}
	for _, c := range cases {
		if got := queueTotal(c.rows, c.repeats); got != c.want {
			t.Errorf("queueTotal(%d, %d) = %d, want %d", c.rows, c.repeats, got, c.want)
		}
	}
}
