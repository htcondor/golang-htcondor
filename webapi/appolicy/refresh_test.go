package appolicy

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/webapi/tracing"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// testClock is a clock the test moves and a reading goroutine reads.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)}
}

func (k *testClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.t
}

func (k *testClock) Add(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.t = k.t.Add(d)
}

// waitIdle waits for the access point's reading in progress, if any, to
// finish.
func waitIdle(t *testing.T, c *Cache, ap string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		e := c.entries[strings.ToLower(ap)]
		idle := e == nil || e.reading == nil
		c.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the reading never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// returnsWithin runs fn and fails the test if it has not returned in d.
func returnsWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s waited on the schedd", what)
	}
}

func (f *fakeSchedd) askedNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func isRequestDefaultKnob(name string) bool { return isRequestDefault(name) }

// A submission with nothing cached asks for the four request defaults and
// nothing else before it goes ahead: the rest of the policy is read after,
// in the background, and is held here until the submission has returned.
// The report waits for the rest, and gets every knob, with no knob asked
// twice.
func TestColdSubmitAsksOnlyForRequestDefaults(t *testing.T) {
	f := newFake(with(builtins(), map[string]string{
		"JOB_DEFAULT_REQUESTMEMORY": "3072",
		"SUBMIT_REQUIREMENT_NAMES":  "A B",
	}))
	f.hold = make(chan struct{})
	f.holdIf = func(name string) bool { return !isRequestDefaultKnob(name) }
	c := NewCache()

	var sctx context.Context
	var err error
	returnsWithin(t, 5*time.Second, "a cold submission", func() {
		sctx, err = c.SubmitContext(context.Background(), "ap1", f, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY"); v != "3072" || !ok {
		t.Errorf("JOB_DEFAULT_REQUESTMEMORY = %q, %v; want the access point's 3072", v, ok)
	}
	// Whatever else has been asked by now is the background reading's,
	// held: nothing but the request defaults has been answered.
	var answered []string
	for _, n := range f.askedNames() {
		if isRequestDefaultKnob(n) {
			answered = append(answered, n)
		}
	}
	slices.Sort(answered)
	want := slices.Clone(RequestDefaultKnobs)
	slices.Sort(want)
	if !slices.Equal(answered, want) {
		t.Errorf("the submission asked for %v, want exactly %v", answered, want)
	}
	if c.Cached("ap1") != nil {
		t.Error("the first part of a reading is held as a complete one")
	}

	got := make(chan *Snapshot, 1)
	go func() {
		snap, err := c.Get(context.Background(), "ap1", f)
		if err != nil {
			t.Error(err)
		}
		got <- snap
	}()
	select {
	case <-got:
		t.Fatal("the report was answered before the rest of the policy was read")
	case <-time.After(50 * time.Millisecond):
	}
	close(f.hold)
	snap := <-got
	for _, name := range append(staticKnobs(), "SUBMIT_REQUIREMENT_A", "SUBMIT_REQUIREMENT_B_REASON") {
		if !snap.Get(name).Asked {
			t.Errorf("the report's reading never asked for %s", name)
		}
	}
	waitIdle(t, c, "ap1")
	if n, want := f.calls.Load(), int64(len(staticKnobs())+2*3); n != want {
		t.Errorf("%d reads for the submission and the report, want one reading's %d", n, want)
	}
}

// An expired reading is served to every caller at once while one new
// reading is made; twenty concurrent callers, submissions and reports
// both, start one.
func TestExpiredReadingIsServedWhileOneRefreshRuns(t *testing.T) {
	clock := newTestClock()
	c := NewCache(WithTTL(10*time.Minute), WithClock(clock.Now))
	f := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTMEMORY": "1024"}))
	ctx := context.Background()
	first, err := c.Get(ctx, "ap1", f)
	if err != nil {
		t.Fatal(err)
	}
	per := f.calls.Load()

	clock.Add(9 * time.Minute)
	if _, err := c.Get(ctx, "AP1", f); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, c, "ap1")
	if f.calls.Load() != per {
		t.Errorf("read again inside the TTL; keys should ignore case")
	}

	clock.Add(2 * time.Minute)
	f.mu.Lock()
	f.values["JOB_DEFAULT_REQUESTMEMORY"] = "2048"
	f.mu.Unlock()
	f.hold = make(chan struct{})
	f.holdIf = func(string) bool { return true }

	var wg sync.WaitGroup
	returnsWithin(t, 5*time.Second, "a caller with an expired reading", func() {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i%2 == 0 {
					snap, err := c.Get(ctx, "ap1", f)
					if err != nil || snap != first {
						t.Errorf("report: %v, %v; want the expired reading", snap, err)
					}
					return
				}
				sctx, err := c.SubmitContext(ctx, "ap1", f, nil)
				if v, _ := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY"); err != nil || v != "1024" {
					t.Errorf("submission: %q, %v; want the expired reading's 1024", v, err)
				}
			}(i)
		}
		wg.Wait()
	})
	close(f.hold)
	waitIdle(t, c, "ap1")
	if n := f.calls.Load() - per; n != per {
		t.Errorf("20 callers made %d reads, want one reading's %d", n, per)
	}
	if v := c.Cached("ap1").Get("JOB_DEFAULT_REQUESTMEMORY").Raw; v != "2048" {
		t.Errorf("after the refresh: %q", v)
	}
	sctx, _ := c.SubmitContext(ctx, "ap1", f, nil)
	if v, _ := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY"); v != "2048" {
		t.Errorf("a submission after the refresh got %q", v)
	}
}

// A refresh that fails leaves the previous reading served, and the next
// refresh waits a while rather than following on every request.
func TestFailedRefreshServesStaleAndBacksOff(t *testing.T) {
	clock := newTestClock()
	c := NewCache(WithTTL(10*time.Minute), WithClock(clock.Now))
	f := newFake(builtins())
	ctx := context.Background()
	first, err := c.Get(ctx, "ap1", f)
	if err != nil {
		t.Fatal(err)
	}

	clock.Add(11 * time.Minute)
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	before := f.calls.Load()
	if got, err := c.Get(ctx, "ap1", f); err != nil || got != first {
		t.Fatalf("got %v, %v; want the previous reading", got, err)
	}
	waitIdle(t, c, "ap1")
	if n := f.calls.Load() - before; n != int64(len(RequestDefaultKnobs)) {
		t.Errorf("the failed refresh made %d reads, want %d", n, len(RequestDefaultKnobs))
	}

	before = f.calls.Load()
	for i := 0; i < 5; i++ {
		if got, err := c.Get(ctx, "ap1", f); err != nil || got != first {
			t.Fatalf("got %v, %v", got, err)
		}
		if _, err := c.SubmitContext(ctx, "ap1", f, nil); err != nil {
			t.Fatal(err)
		}
	}
	waitIdle(t, c, "ap1")
	if n := f.calls.Load() - before; n != 0 {
		t.Errorf("%d reads right after a failed refresh, want none until the retry interval", n)
	}

	clock.Add(retryAfterFailure)
	f.mu.Lock()
	f.down = false
	f.values["MAX_JOBS_PER_OWNER"] = "7"
	f.mu.Unlock()
	if got, err := c.Get(ctx, "ap1", f); err != nil || got != first {
		t.Fatalf("got %v, %v; want the previous reading while refreshing", got, err)
	}
	waitIdle(t, c, "ap1")
	if v := c.Cached("ap1").Get("MAX_JOBS_PER_OWNER").Raw; v != "7" {
		t.Errorf("after recovery: %q", v)
	}
}

// Past the max-stale bound a caller waits for the new reading; and if
// that fails, still gets the old one.
func TestPastMaxStaleWaitsForTheSchedd(t *testing.T) {
	clock := newTestClock()
	c := NewCache(WithTTL(10*time.Minute), WithMaxStale(time.Hour), WithClock(clock.Now))
	f := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTMEMORY": "1024"}))
	ctx := context.Background()
	first, err := c.Get(ctx, "ap1", f)
	if err != nil {
		t.Fatal(err)
	}

	clock.Add(59 * time.Minute)
	f.mu.Lock()
	f.values["JOB_DEFAULT_REQUESTMEMORY"] = "2048"
	f.mu.Unlock()
	if got, _ := c.Get(ctx, "ap1", f); got != first {
		t.Error("a reading inside the max-stale bound was not served")
	}
	waitIdle(t, c, "ap1")

	clock.Add(2 * time.Hour)
	f.mu.Lock()
	f.values["JOB_DEFAULT_REQUESTMEMORY"] = "4096"
	f.mu.Unlock()
	sctx, err := c.SubmitContext(ctx, "ap1", f, nil)
	if v, _ := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY"); err != nil || v != "4096" {
		t.Errorf("a submission past the bound got %q, %v; want the new 4096", v, err)
	}
	waitIdle(t, c, "ap1")

	clock.Add(2 * time.Hour)
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	prev := c.Cached("ap1")
	got, err := c.Get(ctx, "ap1", f)
	if err != nil || got != prev {
		t.Errorf("a failed reading past the bound: %v, %v; want the old reading", got, err)
	}
}

// A caller past the max-stale bound who gives up waiting for the new
// reading gets the old one rather than nothing.
func TestWaiterGivingUpGetsTheOldReading(t *testing.T) {
	clock := newTestClock()
	c := NewCache(WithClock(clock.Now))
	f := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTMEMORY": "1024"}))
	first, err := c.Get(context.Background(), "ap1", f)
	if err != nil {
		t.Fatal(err)
	}
	clock.Add(2 * DefaultMaxStale)
	f.hold = make(chan struct{})
	f.holdIf = func(string) bool { return true }
	defer close(f.hold)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if got, err := c.Get(ctx, "ap1", f); err != nil || got != first {
		t.Errorf("report: %v, %v; want the old reading", got, err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	sctx, err := c.SubmitContext(ctx2, "ap1", f, nil)
	if v, _ := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY"); err != nil || v != "1024" {
		t.Errorf("submission: %q, %v; want the old reading's 1024", v, err)
	}
}

// A max-stale bound shorter than the TTL would serve nothing stale and
// make a TTL meaningless; it is raised to the TTL.
func TestMaxStaleIsAtLeastTheTTL(t *testing.T) {
	if c := NewCache(WithTTL(10*time.Minute), WithMaxStale(time.Minute)); c.maxStale != 10*time.Minute {
		t.Errorf("maxStale = %v", c.maxStale)
	}
	if c := NewCache(); c.maxStale != DefaultMaxStale {
		t.Errorf("default maxStale = %v", c.maxStale)
	}
}

// Each access point is read from its own schedd and cached under its own
// name, without regard to case.
func TestSubmitDefaultsPerAccessPoint(t *testing.T) {
	f1 := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTMEMORY": "1111"}))
	f2 := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTMEMORY": "2222"}))
	c := NewCache()
	ctx := context.Background()
	memory := func(ap string, f *fakeSchedd) string {
		sctx, err := c.SubmitContext(ctx, ap, f, nil)
		if err != nil {
			t.Fatal(err)
		}
		v, _ := htcondor.SubmitParamsFromContext(sctx).Get("JOB_DEFAULT_REQUESTMEMORY")
		return v
	}
	if v := memory("ap1.example.org", f1); v != "1111" {
		t.Errorf("ap1: %q", v)
	}
	waitIdle(t, c, "ap1.example.org")
	if f2.calls.Load() != 0 {
		t.Error("reading ap1 asked ap2's schedd")
	}
	if v := memory("ap2.example.org", f2); v != "2222" {
		t.Errorf("ap2: %q", v)
	}
	waitIdle(t, c, "ap2.example.org")
	n1 := f1.calls.Load()
	if v := memory("AP1.EXAMPLE.ORG", f1); v != "1111" || f1.calls.Load() != n1 {
		t.Errorf("ap1 again, in capitals: %q after %d more reads", v, f1.calls.Load()-n1)
	}
	if a, b := c.Cached("ap1.example.org"), c.Cached("ap2.example.org"); a == nil || b == nil || a == b {
		t.Error("the access points do not have readings of their own")
	}
}

// One request default the schedd refuses falls back to local
// configuration on its own; the others are the access point's.
func TestSubmitContextOneKnobRefused(t *testing.T) {
	local := config.NewEmpty()
	local.Set("JOB_DEFAULT_REQUESTMEMORY", "4096")
	f := newFake(with(builtins(), map[string]string{"JOB_DEFAULT_REQUESTCPUS": "3"}))
	f.errs["JOB_DEFAULT_REQUESTMEMORY"] = errors.New("permission denied")
	sctx, err := NewCache().SubmitContext(context.Background(), "ap1", f, local)
	if err != nil {
		t.Fatal(err)
	}
	p := htcondor.SubmitParamsFromContext(sctx)
	if v, _ := p.Get("JOB_DEFAULT_REQUESTMEMORY"); v != "4096" {
		t.Errorf("refused knob = %q, want the local 4096", v)
	}
	if v, _ := p.Get("JOB_DEFAULT_REQUESTCPUS"); v != "3" {
		t.Errorf("answered knob = %q, want the access point's 3", v)
	}
}

// Only the request defaults are answered from a reading, so a submission
// behaves the same whether it got a complete reading or only its first
// part.
func TestSubmitParamsAnswerOnlyRequestDefaults(t *testing.T) {
	local := config.NewEmpty()
	local.Set("APPEND_REQUIREMENTS", "local")
	snap := NewSnapshot("ap1", time.Now(), map[string]string{
		"APPEND_REQUIREMENTS":       "from-the-reading",
		"JOB_DEFAULT_REQUESTMEMORY": "1024",
	})
	p := SubmitParams(snap, local)
	if v, _ := p.Get("APPEND_REQUIREMENTS"); v != "local" {
		t.Errorf("APPEND_REQUIREMENTS = %q, want the local value", v)
	}
	if v, _ := p.Get("job_default_requestmemory"); v != "1024" {
		t.Errorf("JOB_DEFAULT_REQUESTMEMORY = %q", v)
	}
}

// listingFake is a fakeSchedd that also answers ?names and the extended
// reply, as *htcondor.Schedd does against a real schedd. A knob is
// "defined" when its map holds it; defaulted names the ones whose value
// is HTCondor's built-in default.
type listingFake struct {
	*fakeSchedd
	defaulted map[string]bool
	listing   func(pattern string) ([]string, error)
	lists     int
}

func (l *listingFake) ConfigNames(_ context.Context, pattern string) ([]string, error) {
	l.calls.Add(1)
	l.lists++
	if l.listing != nil {
		return l.listing(pattern)
	}
	re, err := regexp.Compile("(?i)" + pattern)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for k := range l.values {
		if re.MatchString(k) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (l *listingFake) ConfigValInfo(ctx context.Context, name string) (htcondor.ConfigValue, error) {
	v, ok, err := l.ConfigVal(ctx, name)
	if err != nil || !ok {
		return htcondor.ConfigValue{Name: name}, err
	}
	cv := htcondor.ConfigValue{Name: name, Value: v, Defined: true, NameUsed: strings.ToUpper(name),
		Unexpanded: v, Location: "/etc/condor/config.d/50-site.conf, line 1"}
	if def, ok := config.BuiltinDefault(name); ok {
		cv.Default = def
	}
	if l.defaulted[strings.ToUpper(name)] {
		cv.Location = htcondor.ConfigLocationDefault
	}
	return cv, nil
}

// ap1Config is the policy of a production OSPool access point
// (ap1.facility.path-cc.io, as get_access_point_policy reported it on
// 2026-11-29): twelve submit requirements, twenty transforms, three
// named hold policies and one named remove policy, over HTCondor's
// defaults. It is the shape of configuration a reading pays for.
func ap1Config() (values map[string]string, defaulted map[string]bool) {
	values = builtins()
	defaulted = map[string]bool{}
	for k := range values {
		defaulted[k] = true
	}
	site := map[string]string{ //nolint:gosec // configuration knobs, not credentials
		"MAX_JOBS_PER_OWNER":                   "50000",
		"MAX_RUNNING_SCHEDULER_JOBS_PER_OWNER": "500",
		"JOB_DEFAULT_REQUESTMEMORY":            "ifThenElse(MemoryUsage =!= UNDEFINED, MemoryUsage, 500)",
		"JOB_DEFAULT_REQUESTDISK":              "DiskUsage",
		"MAX_TRANSFER_INPUT_MB":                "5000",
		"MAX_CONCURRENT_UPLOADS":               "500",
		"MAX_CONCURRENT_DOWNLOADS":             "500",
		"START_SCHEDULER_UNIVERSE":             "TotalSchedulerJobsRunning < 1200",
		"LOCAL_CREDMON_PROVIDER_NAMES":         "scitokens, nrao",
	}
	reqs := []string{"EmailNotifications", "IwdWarning", "ModulesWarning", "cant_change_maxtransferinputmb",
		"JobDuration", "ULogsInHomeDir", "rhel_requirement", "CheckRequestedGroup", "AssignAccountingGroup",
		"no_sif_from_local_disk", "sif_and_os_requirement", "Restrict_WantOSPool"}
	warnings := []string{"EmailNotifications", "IwdWarning", "ModulesWarning", "ULogsInHomeDir",
		"rhel_requirement", "no_sif_from_local_disk", "sif_and_os_requirement"}
	site["SUBMIT_REQUIREMENT_NAMES"] = strings.Join(reqs, " ")
	for _, r := range reqs {
		site["SUBMIT_REQUIREMENT_"+r] = "true"
		site["SUBMIT_REQUIREMENT_"+r+"_REASON"] = `"reason"`
	}
	for _, r := range warnings {
		site["SUBMIT_REQUIREMENT_"+r+"_IS_WARNING"] = "TRUE"
	}
	transforms := []string{"AssignAnnex", "AddSciToken", "DurationIn", "JobDuration", "ReleaseLimit",
		"ExecuteEventAttrs", "rhel_requirement", "MUNGE_REQUESTED_PROJECT", "COPY_REQUESTED_PROJECT",
		"AssignAccountingGroup", "ASSIGN_PROJECT_NAME", "container_universe", "singularity",
		"DockerURL_expand_1_part", "DockerURL_expand_2_part_no_repo", "DockerURL_expand_2_part_no_registry",
		"set_DockerRegistry", "ADD_NRAO_TOKEN", "No_WantOSPool", "PelicanRetry"}
	site["JOB_TRANSFORM_NAMES"] = strings.Join(transforms, " ")
	for _, tr := range transforms {
		site["JOB_TRANSFORM_"+tr] = "SET Foo 1"
	}
	site["SYSTEM_PERIODIC_HOLD_NAMES"] = "JobStarts ShadowStarts CpuUsage"
	for _, h := range []string{"JobStarts", "ShadowStarts", "CpuUsage"} {
		site["SYSTEM_PERIODIC_HOLD_"+h] = "false"
		site["SYSTEM_PERIODIC_HOLD_"+h+"_REASON"] = `"reason"`
		site["SYSTEM_PERIODIC_HOLD_"+h+"_SUBCODE"] = "100"
	}
	site["SYSTEM_PERIODIC_REMOVE_NAMES"] = "LongHold"
	site["SYSTEM_PERIODIC_REMOVE_LongHold"] = "false"
	for k, v := range site {
		values[strings.ToUpper(k)] = v
		delete(defaulted, strings.ToUpper(k))
	}
	return values, defaulted
}

// With ?names, a reading asks only for the knobs the schedd has, and
// reads the same policy as one that asks for every knob.
func TestListingSkipsKnobsTheScheddDoesNotHave(t *testing.T) {
	values, defaulted := ap1Config()
	plain := newFake(values)
	all, err := NewCache().Get(context.Background(), "ap1", plain)
	if err != nil {
		t.Fatal(err)
	}
	listed := &listingFake{fakeSchedd: newFake(values), defaulted: defaulted}
	some, err := NewCache().Get(context.Background(), "ap1", listed)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("DC_CONFIG_VAL commands for a full reading of ap1's policy: %d asking for every knob, %d with ?names",
		plain.calls.Load(), listed.calls.Load())
	if listed.lists != 1 {
		t.Errorf("%d ?names commands, want 1", listed.lists)
	}
	if listed.calls.Load() >= plain.calls.Load() {
		t.Errorf("?names saved nothing: %d vs %d", listed.calls.Load(), plain.calls.Load())
	}
	for name, v := range all.values {
		w := some.Get(name)
		if !w.Asked || w.Raw != v.Raw || w.Set != v.Set || (w.Err == nil) != (v.Err == nil) {
			t.Errorf("%s: %+v with ?names, %+v without", name, w, v)
		}
	}
	// The request defaults are asked for before the listing, by the part
	// of a reading a submission waits for.
	for _, name := range listed.askedNames() {
		if _, ok := values[strings.ToUpper(name)]; !ok && !isRequestDefault(name) {
			t.Errorf("asked for %s, which the schedd does not have", name)
		}
	}
	// What the report says matches, except where the schedd now says
	// which values are its built-in defaults.
	if a, b := Render(all, RenderOptions{}).Text(0), Render(some, RenderOptions{}).Text(0); a != b {
		t.Logf("reports differ (sourced defaults):\n--- without\n%s\n--- with\n%s", a, b)
	}
}

// A listing that leaves out a knob the schedd reported set -- a daemon
// too old for ?names answers as for no match -- or that fails is not
// trusted, and every knob is read.
func TestUntrustworthyListingIsIgnored(t *testing.T) {
	values, defaulted := ap1Config()
	plain := newFake(values)
	if _, err := NewCache().Get(context.Background(), "ap1", plain); err != nil {
		t.Fatal(err)
	}
	for name, listing := range map[string]func(string) ([]string, error){
		"empty":   func(string) ([]string, error) { return nil, nil },
		"failed":  func(string) ([]string, error) { return nil, htcondor.ErrConfigNamesUnsupported },
		"partial": func(string) ([]string, error) { return []string{"MAX_JOBS_PER_OWNER"}, nil },
	} {
		l := &listingFake{fakeSchedd: newFake(values), defaulted: defaulted, listing: listing}
		if _, err := NewCache().Get(context.Background(), "ap1", l); err != nil {
			t.Fatal(err)
		}
		if got, want := l.calls.Load(), plain.calls.Load()+1; got != want {
			t.Errorf("%s listing: %d commands, want every knob's %d plus the listing", name, got, want)
		}
	}
}

// A listing nothing can vouch for -- the schedd reported every request
// default unset, so there is no knob the listing is known to have to
// hold -- is not trusted either.
func TestListingWithNothingToVouchForIsIgnored(t *testing.T) {
	values, defaulted := ap1Config()
	for _, k := range RequestDefaultKnobs {
		values[k] = ""
	}
	plain := newFake(values)
	if _, err := NewCache().Get(context.Background(), "ap1", plain); err != nil {
		t.Fatal(err)
	}
	l := &listingFake{fakeSchedd: newFake(values), defaulted: defaulted,
		listing: func(string) ([]string, error) { return []string{"MAX_JOBS_PER_OWNER"}, nil }}
	if _, err := NewCache().Get(context.Background(), "ap1", l); err != nil {
		t.Fatal(err)
	}
	if got, want := l.calls.Load(), plain.calls.Load()+1; got != want {
		t.Errorf("%d commands, want every knob's %d plus the listing", got, want)
	}
}

// The ?names pattern takes every allowlisted knob, qualified or not and
// in any case, and nothing else.
func TestDefinedPatternMatchesTheAllowlist(t *testing.T) {
	re := regexp.MustCompile("(?i)" + definedPattern())
	for _, name := range []string{"MAX_JOBS_PER_OWNER", "max_jobs_per_owner", "SCHEDD.MAX_JOBS_PER_OWNER",
		"SUBMIT_REQUIREMENT_MinMem", "schedd.submit_requirement_minmem_reason", "SCHEDD_X.JOB_TRANSFORM_Tag",
		"SYSTEM_PERIODIC_HOLD_Runtime_SUBCODE"} {
		if !re.MatchString(name) {
			t.Errorf("does not match %s", name)
		}
	}
	for _, name := range []string{"MAX_JOBS_PER_OWNERS", "SPOOL", "SEC_TOKEN_SYSTEM_DIRECTORY",
		"XMAX_JOBS_PER_OWNER", "SUBMIT_REQUIREMENT_", "A.B.MAX_JOBS_PER_OWNER"} {
		if re.MatchString(name) {
			t.Errorf("matches %s", name)
		}
	}
}

// A schedd that says where a value came from decides [site]: its own
// default is not the site's, and a configured value is compared as
// written with the default as written, $(...) and all.
func TestNonDefaultFromTheScheddsOwnAccount(t *testing.T) {
	for _, c := range []struct {
		name string
		v    Value
		want bool
	}{
		{"MAX_JOBS_PER_OWNER", Value{Raw: "100000", Set: true, Sourced: true, FromDefault: true, Default: "100000"}, false},
		{"MAX_JOBS_PER_OWNER", Value{Raw: "100000", Set: true, Sourced: true, Default: "100000", Unexpanded: "100000"}, false},
		{"MAX_JOBS_PER_OWNER", Value{Raw: "77", Set: true, Sourced: true, Default: "100000", Unexpanded: "77"}, true},
		{"MAX_JOBS_PER_OWNER", Value{Sourced: true, Default: "100000"}, true}, // cleared
		{"JOB_EPOCH_HISTORY", Value{Raw: "/var/lib/condor/spool/epoch_history", Set: true, Sourced: true,
			Default: "$(SPOOL)/epoch_history", Unexpanded: "$(SPOOL)/epoch_history"}, false},
		{"JOB_EPOCH_HISTORY", Value{Raw: "/scratch/epochs", Set: true, Sourced: true,
			Default: "$(SPOOL)/epoch_history", Unexpanded: "/scratch/epochs"}, true},
		{"SCHEDD_ENABLE_SSH_TO_JOB", Value{Raw: "true", Set: true, Sourced: true, Unexpanded: "true"}, false},
		{"SCHEDD_ENABLE_SSH_TO_JOB", Value{Raw: "false", Set: true, Sourced: true, Unexpanded: "false"}, true},
		{"JOB_TRANSFORM_NAMES", Value{Raw: "A", Set: true, Sourced: true, Unexpanded: "A"}, true},
	} {
		if got := isNonDefault(c.name, c.v); got != c.want {
			t.Errorf("%s %+v: non-default %v, want %v", c.name, c.v, got, c.want)
		}
	}
}

// The part of a reading a caller waits for is traced under its request;
// the part nobody waits for is not, but in a span of its own linked to
// the request, so the request's trace ends when the request does.
func TestBackgroundReadingIsTracedApart(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()), sdktrace.WithSpanProcessor(rec))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	restore := tracing.SetEnabledForTest(true)
	t.Cleanup(func() {
		restore()
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	src := &spanSource{fakeSchedd: newFake(builtins())}
	ctx, req := tp.Tracer("test").Start(context.Background(), "request")
	clock := newTestClock()
	c := NewCache(WithClock(clock.Now))
	if _, err := c.SubmitContext(ctx, "ap1", src, nil); err != nil {
		t.Fatal(err)
	}
	req.End()
	waitIdle(t, c, "ap1")

	reqTrace := req.SpanContext().TraceID()
	src.mu.Lock()
	for name, sc := range src.seen {
		under := sc.TraceID() == reqTrace
		if isRequestDefault(name) != under {
			t.Errorf("%s read under the request's trace: %v", name, under)
		}
	}
	var refresh sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == "appolicy.refresh" {
			refresh = s
		}
	}
	if refresh == nil {
		t.Fatal("no appolicy.refresh span")
	}
	if refresh.Parent().IsValid() || len(refresh.Links()) != 1 || refresh.Links()[0].SpanContext.SpanID() != req.SpanContext().SpanID() {
		t.Errorf("appolicy.refresh: parent %v, links %v; want a root linked to the request", refresh.Parent(), refresh.Links())
	}
	src.seen = nil
	src.mu.Unlock()

	// A refresh of an expired reading is nobody's wait: none of it is
	// traced under the request that started it.
	clock.Add(DefaultTTL + time.Minute)
	ctx2, req2 := tp.Tracer("test").Start(context.Background(), "request")
	if _, err := c.SubmitContext(ctx2, "ap1", src, nil); err != nil {
		t.Fatal(err)
	}
	req2.End()
	waitIdle(t, c, "ap1")
	src.mu.Lock()
	if len(src.seen) == 0 {
		t.Fatal("the expired reading was not refreshed")
	}
	for name, sc := range src.seen {
		if sc.TraceID() == req2.SpanContext().TraceID() {
			t.Errorf("%s, read by a background refresh, is traced under the request", name)
		}
	}
	src.mu.Unlock()
}

// spanSource records the span each knob was read under.
type spanSource struct {
	*fakeSchedd
	seen map[string]trace.SpanContext
}

func (s *spanSource) ConfigVal(ctx context.Context, name string) (string, bool, error) {
	s.mu.Lock()
	if s.seen == nil {
		s.seen = map[string]trace.SpanContext{}
	}
	s.seen[name] = trace.SpanContextFromContext(ctx)
	s.mu.Unlock()
	return s.fakeSchedd.ConfigVal(ctx, name)
}
