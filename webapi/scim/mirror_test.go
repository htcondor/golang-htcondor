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

// Freshness on this component's own clock: lag + time the sequence number
// has stood still + one interval, against the tolerance.
func TestFreshnessJudgement(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000, 0)}
	f := newFreshness(clock.Now)
	tolerance := 30 * time.Second
	row := func(seq, lag int) *classad.ClassAd {
		return heartbeat(t, "HeartbeatSeq = "+itoa(seq)+"\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = "+itoa(lag)+"\nHeartbeatTime = 99999999\n")
	}
	st := f.judge(row(7, 3), tolerance)
	if !st.fresh || st.age != 8 {
		t.Fatalf("first sight: %+v, want fresh with age 3+0+5", st)
	}
	// The same sequence number ages on the local clock.
	clock.advance(20 * time.Second)
	if st := f.judge(row(7, 3), tolerance); !st.fresh || st.age != 28 {
		t.Fatalf("after 20 s: %+v", st)
	}
	clock.advance(3 * time.Second)
	if st := f.judge(row(7, 3), tolerance); st.fresh || st.age != 31 {
		t.Fatalf("a heartbeat that stopped advancing past the tolerance: %+v", st)
	}
	// A new sequence number resets the clock.
	if st := f.judge(row(8, 3), tolerance); !st.fresh || st.age != 8 {
		t.Fatalf("new heartbeat: %+v", st)
	}
	// HeartbeatTime is never compared with the local clock: a row from
	// far in the future or past judges the same.
	if st := f.judge(heartbeat(t, "HeartbeatSeq = 8\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 3\nHeartbeatTime = 1\n"), tolerance); !st.fresh {
		t.Fatalf("HeartbeatTime changed the verdict: %+v", st)
	}
	for name, text := range map[string]string{
		"not caught up": "HeartbeatSeq = 9\nJobQueueCaughtUp = false\nJobQueueLagSeconds = 0\n",
		"lag unknown":   "HeartbeatSeq = 9\nJobQueueCaughtUp = true\n",
		"no sequence":   "JobQueueCaughtUp = true\nJobQueueLagSeconds = 0\n",
		"lag too large": "HeartbeatSeq = 9\nJobQueueCaughtUp = true\nJobQueueLagSeconds = 40\n",
	} {
		if st := f.judge(heartbeat(t, text), tolerance); st.fresh {
			t.Errorf("%s judged fresh: %+v", name, st)
		} else if st.reason == "" {
			t.Errorf("%s: no reason", name)
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestMirrorFirstReads(t *testing.T) {
	e := newEnv(t, envOpts{mirror: true})
	e.schedd.addOwner(t, `[User = "alice@ap.example"; ScimExternalId = "x"]`)
	e.mirror.sync()

	// Fresh: served by the mirror, with Age.
	e.reads = nil
	r := e.must(e.do("GET", "/Users/alice", ""), 200)
	if strings.Join(e.reads, ",") != "mirror" || r.header.Get("Age") != "7" {
		t.Fatalf("reads %v, Age %q; want the mirror with Age 2+0+5", e.reads, r.header.Get("Age"))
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
	if g := e.must(e.do("GET", "/Users/alice", ""), 200); g.body["active"] != false || g.header.Get("Age") == "" {
		t.Errorf("after sync: %v", g.body)
	}

	// Each way of not being fresh falls back to the schedd, with no Age.
	cases := map[string]func(){
		"not caught up": func() { e.mirror.setHeartbeat(2, 1, false) },
		"lag unknown": func() {
			e.mirror.heartbeat = "HeartbeatSeq = 3\nHeartbeatIntervalSeconds = 5\nJobQueueCaughtUp = true\n"
		},
		"stalled heartbeat": func() {
			e.mirror.setHeartbeat(4, 1, true)
			e.do("GET", "/Users/alice", "")
			e.clock.advance(time.Minute)
		},
		"no heartbeat row": func() { e.mirror.heartbeat = "" },
		"no answer":        func() { e.mirror.down = true },
	}
	for name, setup := range cases {
		e.mirror.down = false
		e.mirror.setHeartbeat(100, 1, true)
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
