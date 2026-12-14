package scim

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

func heartbeat(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	ad, err := classad.ParseOld(text)
	if err != nil {
		t.Fatal(err)
	}
	return ad
}

// Freshness on this component's own clock. A sequence number seen for the
// first time is of unknown age; the mirror counts as fresh only once the
// number has been seen to advance, and then lag + time since the previous
// number was last seen + one interval must be within the tolerance.
func TestFreshnessJudgement(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000, 0)}
	f := newFreshness(clock.Now)
	tolerance := 30 * time.Second
	row := func(seq, lag int) *classad.ClassAd {
		return heartbeat(t, "HeartbeatSeq = "+itoa(seq)+"\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = "+itoa(lag)+"\nHeartbeatTime = 99999999\n")
	}
	if st := f.judge(row(7, 3), tolerance); st.fresh || !strings.Contains(st.reason, "advance") {
		t.Fatalf("first sight: %+v, want not fresh (age unknown)", st)
	}
	clock.advance(2 * time.Second)
	if st := f.judge(row(7, 3), tolerance); st.fresh {
		t.Fatalf("the same number again: %+v", st)
	}
	clock.advance(3 * time.Second)
	// Advanced: written no earlier than the last sight of 7, 3 s ago.
	if st := f.judge(row(8, 3), tolerance); !st.fresh || st.age != 3+3+5 {
		t.Fatalf("after an advance: %+v, want fresh with age 3+3+5", st)
	}
	// The same number ages on the local clock.
	clock.advance(15 * time.Second)
	if st := f.judge(row(8, 3), tolerance); !st.fresh || st.age != 3+18+5 {
		t.Fatalf("after 15 s: %+v", st)
	}
	clock.advance(5 * time.Second)
	if st := f.judge(row(8, 3), tolerance); st.fresh || st.age != 3+23+5 {
		t.Fatalf("a heartbeat that stopped advancing past the tolerance: %+v", st)
	}
	// Advancing again, soon after the last sight, is fresh again.
	clock.advance(time.Second)
	if st := f.judge(row(9, 3), tolerance); !st.fresh || st.age != 3+1+5 {
		t.Fatalf("advanced again: %+v", st)
	}
	// HeartbeatTime is never compared with the local clock.
	if st := f.judge(heartbeat(t, "HeartbeatSeq = 9\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 3\nHeartbeatTime = 1\n"), tolerance); !st.fresh {
		t.Fatalf("HeartbeatTime changed the verdict: %+v", st)
	}
	// A number going backwards (a restored mirror) is unknown again.
	if st := f.judge(row(2, 0), tolerance); st.fresh {
		t.Fatalf("after a reset: %+v", st)
	}
	for name, text := range map[string]string{
		"not caught up": "HeartbeatSeq = 50\nJobQueueCaughtUp = false\nJobQueueLagSeconds = 0\n",
		"lag unknown":   "HeartbeatSeq = 51\nJobQueueCaughtUp = true\n",
		"no sequence":   "JobQueueCaughtUp = true\nJobQueueLagSeconds = 0\n",
		"lag too large": "HeartbeatSeq = 52\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 40\n",
	} {
		if st := f.judge(heartbeat(t, text), tolerance); st.fresh {
			t.Errorf("%s judged fresh: %+v", name, st)
		} else if st.reason == "" {
			t.Errorf("%s: no reason", name)
		}
	}
}

// The reviewer's case: a mirror whose heartbeat froze at 101, caught up and
// claiming no lag, is never fresh, however often it is read, and whether
// this component first saw it frozen or saw it reach 101 long ago.
func TestFrozenHeartbeatIsNeverFresh(t *testing.T) {
	clock := &fakeClock{now: time.Unix(5_000, 0)}
	frozen := heartbeat(t, "HeartbeatSeq = 101\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 0\n")
	f := newFreshness(clock.Now)
	for i := range 20 {
		if st := f.judge(frozen, 30*time.Second); st.fresh {
			t.Fatalf("read %d of a frozen heartbeat judged fresh: %+v", i, st)
		}
		clock.advance(time.Second)
	}
	// Seen at 100 an hour ago, then 101 (and frozen since): the advance
	// bounds 101's age by that hour, not by now.
	g := newFreshness(clock.Now)
	g.judge(heartbeat(t, "HeartbeatSeq = 100\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 0\n"), 30*time.Second)
	clock.advance(time.Hour)
	if st := g.judge(frozen, 30*time.Second); st.fresh {
		t.Fatalf("101 seen an hour after 100 judged fresh: %+v", st)
	}

	// Through the handler: every read goes to the schedd.
	e := newEnv(t, envOpts{mirror: true})
	e.schedd.addOwner(t, `[User = "alice@ap.example"]`)
	e.mirror.sync()
	e.mirror.setHeartbeat(101, 0, true)
	for range 5 {
		e.reads = nil
		r := e.must(e.do("GET", "/Users/alice", ""), 200)
		if strings.Join(e.reads, ",") != "schedd" || r.header.Get("Age") != "" {
			t.Fatalf("frozen mirror: reads %v, Age %q", e.reads, r.header.Get("Age"))
		}
		e.clock.advance(time.Second)
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestMirrorFirstReads(t *testing.T) {
	e := newEnv(t, envOpts{mirror: true})
	e.schedd.addOwner(t, `[User = "alice@ap.example"; _htc_ScimExternalId = "x"]`)
	e.mirror.sync()

	// Never seen to advance: the schedd answers.
	e.reads = nil
	e.must(e.do("GET", "/Users/alice", ""), 200)
	if strings.Join(e.reads, ",") != "schedd" {
		t.Fatalf("an unseen heartbeat served from %v", e.reads)
	}
	// Seen to advance: served by the mirror, with Age.
	e.primeMirror()
	e.reads = nil
	r := e.must(e.do("GET", "/Users/alice", ""), 200)
	if strings.Join(e.reads, ",") != "mirror" || r.header.Get("Age") != "8" {
		t.Fatalf("reads %v, Age %q; want the mirror with Age 2+1+5", e.reads, r.header.Get("Age"))
	}
	mirrorETag := r.header.Get("ETag")

	// Cache-Control: no-cache skips it, and the schedd's answer has no Age
	// and the same ETag for the same state.
	e.reads = nil
	r = e.must(e.do("GET", "/Users/alice", "", "Cache-Control", "no-cache"), 200)
	if strings.Join(e.reads, ",") != "schedd" || r.header.Get("Age") != "" {
		t.Fatalf("no-cache: reads %v, Age %q", e.reads, r.header.Get("Age"))
	}
	if r.header.Get("ETag") != mirrorETag {
		t.Errorf("the same state gave ETag %s from the schedd and %s from the mirror", r.header.Get("ETag"), mirrorETag)
	}

	// A change the mirror has not read yet: the mirror shows the previous
	// state and version until it syncs.
	e.schedd.disable("alice@ap.example", "review")
	if g := e.must(e.do("GET", "/Users/alice", ""), 200); g.body["active"] != true {
		t.Errorf("the mirror answered with state it had not read: %v", g.body)
	}
	e.mirror.sync()
	e.primeMirror()
	if g := e.must(e.do("GET", "/Users/alice", ""), 200); g.body["active"] != false || g.header.Get("Age") == "" {
		t.Errorf("after sync: %v", g.body)
	}

	// Each way of not being fresh falls back to the schedd, with no Age.
	// Each way of not being fresh, starting from a fresh mirror, falls
	// back to the schedd with no Age.
	cases := map[string]func(){
		"not caught up": func() { e.mirror.setHeartbeat(e.mirror.seq+1, 1, false) },
		"lag unknown": func() {
			e.mirror.heartbeat = "HeartbeatSeq = " + itoa(int(e.mirror.seq+1)) + "\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\n"
		},
		"stalled heartbeat": func() { e.clock.advance(time.Minute) },
		"no heartbeat row":  func() { e.mirror.heartbeat = "" },
		"no answer":         func() { e.mirror.down = true },
		"reset":             func() { e.mirror.setHeartbeat(1, 1, true) },
	}
	base := int64(100)
	for name, setup := range cases {
		e.mirror.down = false
		base += 10
		e.mirror.setHeartbeat(base, 1, true)
		e.primeMirror()
		e.reads = nil
		e.must(e.do("GET", "/Users/alice", ""), 200)
		if strings.Join(e.reads, ",") != "mirror" {
			t.Fatalf("%s: the primed mirror did not serve (%v)", name, e.reads)
		}
		setup()
		e.reads = nil
		r := e.must(e.do("GET", "/Users/alice", ""), 200)
		if strings.Join(e.reads, ",") != "schedd" || r.header.Get("Age") != "" {
			t.Errorf("%s: reads %v, Age %q; want the schedd and no Age", name, e.reads, r.header.Get("Age"))
		}
	}
}

// A constraint is served by the mirror only: never sent to the schedd,
// answered from a stale mirror with Age, and 503 with no mirror.
func TestConstraintIsMirrorOnly(t *testing.T) {
	e := newEnv(t, envOpts{mirror: true})
	e.schedd.addOwner(t, `[User = "alice@ap.example"; Enabled = 0; DisableReason = "Account review"]`)
	e.schedd.addOwner(t, `[User = "lab-bob@ap.example"; Enabled = 0; DisableReason = "other"]`)
	e.schedd.addOwner(t, `[User = "lab-carol@ap.example"]`)
	e.mirror.sync()
	before := len(e.schedd.queries)

	r := e.must(e.do("GET", `/Users?filter=active+eq+false&constraint=`+urlq(`regexp("^lab-", Owner)`), ""), 200)
	if r.body["totalResults"] != float64(1) || r.body["Resources"].([]any)[0].(map[string]any)["id"] != "lab-bob" {
		t.Fatalf("filter and constraint did not select their intersection: %v", r.body)
	}
	if r.header.Get("Age") == "" {
		t.Error("a mirror-served read without Age")
	}
	// Stale: still served, with Age and a Warning.
	e.mirror.setHeartbeat(5, 600, true)
	r = e.must(e.do("GET", `/Users?constraint=`+urlq(`DisableReason == "Account review"`), "", "Cache-Control", "no-cache"), 200)
	if r.body["totalResults"] != float64(1) || r.header.Get("Age") == "" || r.header.Get("Warning") == "" {
		t.Errorf("stale constraint read: %v %v", r.body, r.header)
	}
	// The live counters are not stored, so a constraint on one matches
	// nothing.
	if r := e.must(e.do("GET", `/Users?constraint=`+urlq(`NumRunning =?= 0`), ""), 200); r.body["totalResults"] != float64(0) {
		t.Errorf("a constraint on a live counter matched %v", r.body["totalResults"])
	}
	// A filter the subset refuses is 400 whether or not a constraint is
	// given; a constraint cannot widen the resource scope.
	e.must(e.do("GET", `/Users?filter=userName+gt+%22a%22&constraint=true`, ""), 400)
	e.schedd.addOwner(t, `[User = "zed@other.example"]`)
	e.mirror.sync()
	if r := e.must(e.do("GET", `/Users?constraint=true`, ""), 200); r.body["totalResults"] != float64(3) {
		t.Errorf("constraint=true widened the scope: %v", r.body["totalResults"])
	}
	// A refused construct.
	if r := e.must(e.do("GET", `/Users?constraint=`+urlq(`time() > 0`), ""), 400); r.body["scimType"] != ScimTypeInvalidFilter {
		t.Errorf("time(): %v", r.body)
	}
	if after := len(e.schedd.queries); after != before {
		t.Fatalf("a constraint read reached the schedd (%d queries)", after-before)
	}
	// No mirror answering: 503 with Retry-After.
	e.mirror.down = true
	r = e.must(e.do("GET", `/Users?constraint=true`, ""), 503)
	if r.header.Get("Retry-After") != "30" {
		t.Errorf("Retry-After = %q", r.header.Get("Retry-After"))
	}
	if len(e.schedd.queries) != before {
		t.Fatal("a constraint fell back to the schedd")
	}
	// No mirror configured at all.
	e2 := newEnv(t, envOpts{})
	e2.must(e2.do("GET", `/Users?constraint=true`, ""), 503)
	if len(e2.schedd.queries) != 0 {
		t.Fatal("a constraint reached the schedd with no mirror configured")
	}
}

func urlq(s string) string {
	r := strings.NewReplacer(" ", "%20", `"`, "%22", "^", "%5E", "(", "%28", ")", "%29", ",", "%2C", "=", "%3D", ">", "%3E", "?", "%3F")
	return r.Replace(s)
}
