// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/annex"
	"github.com/htcondor/golang-htcondor/webapi/internal/fakeschedd"
)

const taccinfoOutput = "scratch=/scratch/01234/alice\n" +
	"allocation=TG-ABC123456|1234.5|2027-06-30\nallocation=CDA24001|0|2026-12-31\n"

// lookupCompleted is when finishLookup's jobs finished.
const lookupCompleted = 1_790_000_000

// finishLookup marks a lookup job finished at lookupCompleted with out
// as its output.
func (f *annexFixture) finishLookup(t *testing.T, jobID string, out string) {
	t.Helper()
	var cluster, proc int
	if _, err := fmt.Sscanf(jobID, "%d.%d", &cluster, &proc); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"JobStatus": "4", "CompletionDate": fmt.Sprint(lookupCompleted)} {
		if err := f.schedd.SetJobAttr(cluster, proc, name, v); err != nil {
			t.Fatal(err)
		}
	}
	f.schedd.AddSandbox(cluster, proc, fakeschedd.SandboxFile{Name: annex.AccountOutputFile, Size: int64(len(out)),
		Open: func() io.ReadCloser { return io.NopCloser(strings.NewReader(out)) }})
}

func (f *annexFixture) tapisCluster(t *testing.T, auth func(*http.Request), id string) AnnexCluster {
	t.Helper()
	status, raw := f.do(t, auth, http.MethodGet, annexClustersPath, nil)
	if status != http.StatusOK {
		t.Fatalf("listing: %d %s", status, raw)
	}
	for _, c := range decodeAs[AnnexClusterList](t, raw).Clusters {
		if c.ID == id {
			if c.Tapis == nil {
				t.Fatalf("%s has no tapis status: %s", id, raw)
			}
			return c
		}
	}
	t.Fatalf("no %s in %s", id, raw)
	return AnnexCluster{}
}

// A lookup is a FORK job submitted as alice, after her token is stored,
// with the $SCRATCH she gave; a second request follows it; once it
// finishes, the listing has her allocations and $SCRATCH, read from its
// output once.
func TestAnnexAccountLookup(t *testing.T) { //nolint:gocyclo // one lookup, every fact about it
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{
		Cluster: "tapis:stampede3", Scratch: "/scratch/01234/alice/",
	})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	lookup := decodeAs[AnnexAccountLookup](t, raw)
	if !lookup.Running || lookup.Cluster != "tapis:stampede3" || lookup.JobID == "" {
		t.Errorf("lookup %+v", lookup)
	}
	if f.credd.puts != 1 {
		t.Errorf("the credd got %d stores, want 1", f.credd.puts)
	}
	ad := submittedAds(t, f.schedd.SubmittedJobs())[lookup.JobID]
	if ad == nil {
		t.Fatalf("no job %s submitted", lookup.JobID)
	}
	for name, want := range map[string]string{ //nolint:gosec // G101: names of attributes, not credentials
		"GridResource": "batch tapis", "remote_TapisJobType": "FORK", "remote_TapisBaseUrl": "https://tacc.tapis.io",
		"remote_TapisCreddService": "webapi-site-tacc", "remote_TapisSetupFrom": "stampede3-tapis",
		"remote_TapisSetupRoot": "/scratch/01234/alice", "SiteAnnexCluster": "tapis:stampede3",
	} {
		if got := annexAdStr(ad, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if marked, _ := ad.EvaluateAttrBool(annex.AccountMarker); !marked {
		t.Errorf("no %s", annex.AccountMarker)
	}
	for _, s := range f.schedd.SubmittedJobs() {
		if s.User != "alice@test.domain" {
			t.Errorf("submitted as %q", s.User)
		}
	}
	spools := f.schedd.Spools()
	if len(spools) != 1 || len(spools[0].Names) != 1 || spools[0].Names[0] != annex.AccountExecutableName ||
		string(spools[0].Contents[0]) != string(annex.AccountScript) || spools[0].User != "alice@test.domain" {
		t.Errorf("spools %+v", spools)
	}

	status, raw = f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "stampede3"})
	if again := decodeAs[AnnexAccountLookup](t, raw); status != http.StatusOK || !again.Existing || again.JobID != lookup.JobID {
		t.Errorf("a second lookup: %d %s", status, raw)
	}
	if c := f.tapisCluster(t, alice, "tapis:stampede3"); c.Tapis.AccountLookup == nil || !c.Tapis.AccountLookup.Running ||
		len(c.Accounts) != 0 || c.Tapis.Scratch != "" {
		t.Errorf("while it runs: %+v %+v", c, c.Tapis)
	}
	if c := f.tapisCluster(t, alice, "tapis:vista"); c.Tapis.AccountLookup != nil {
		t.Errorf("vista has stampede3's lookup: %+v", c.Tapis.AccountLookup)
	}

	f.finishLookup(t, lookup.JobID, taccinfoOutput)
	c := f.tapisCluster(t, alice, "tapis:stampede3")
	if !slices.Equal(c.Accounts, []string{"TG-ABC123456", "CDA24001"}) || c.DefaultAccount != "" ||
		len(c.Allocations) != 2 || c.Allocations[0].SUs != "1234.5" || c.Allocations[0].Expires != "2027-06-30" ||
		c.Tapis.Scratch != "/scratch/01234/alice" || c.Tapis.AccountCheckedAt == nil ||
		c.Tapis.AccountCheckedAt.Unix() != 1_790_000_000 {
		t.Errorf("found: %+v %+v", c, c.Tapis)
	}
	if l := c.Tapis.AccountLookup; l == nil || l.Running || l.Failed || l.Message != "Found 2 allocations on Stampede3" {
		t.Errorf("the finished lookup: %+v", l)
	}
	status, raw = f.do(t, alice, http.MethodGet, annexAccountPath+"?cluster=tapis:stampede3", nil)
	if got := decodeAs[AnnexAccountLookup](t, raw); status != http.StatusOK || got.JobID != lookup.JobID || len(got.Allocations) != 2 {
		t.Errorf("GET: %d %s", status, raw)
	}
	// The output was read once: the listing, the GET and another listing
	// share it.
	_ = f.tapisCluster(t, alice, "tapis:stampede3")
	if n := len(f.schedd.Transfers()); n != 1 {
		t.Errorf("the output was read %d times, want 1", n)
	}
	// A launch is not held to the lookup's list, which may be older than
	// a new allocation.
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "tapis:stampede3", Project: "TG-NEW000001"})
	if status != http.StatusCreated {
		t.Errorf("a launch on an allocation the lookup did not list: %d %s", status, raw)
	}

	// Bob sees none of it.
	f.grantTACC(t, "bob")
	bob := f.session(t, "bob", "users")
	if c := f.tapisCluster(t, bob, "tapis:stampede3"); c.Tapis.AccountLookup != nil || len(c.Accounts) != 0 {
		t.Errorf("bob sees alice's lookup: %+v", c.Tapis.AccountLookup)
	}
	if status, raw := f.do(t, bob, http.MethodGet, annexAccountPath, nil); status != http.StatusNotFound {
		t.Errorf("bob's GET: %d %s", status, raw)
	}
}

// A new lookup keeps the newest finished one until it finishes; a held
// one says why, and the finished one's allocations stay listed; the
// next request replaces the held one.
func TestAnnexAccountLookupReplacesOnlyWhatFailed(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	submit := func() AnnexAccountLookup {
		t.Helper()
		status, raw := f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "tapis:vista"})
		if status != http.StatusCreated {
			t.Fatalf("%d %s", status, raw)
		}
		return decodeAs[AnnexAccountLookup](t, raw)
	}
	first := submit()
	f.finishLookup(t, first.JobID, "scratch=/scratch/1/alice\nallocation=TG-ONE000001|10|2027-01-01\n")
	second := submit()
	if acted := f.schedd.ActedOn(); len(acted) != 0 {
		t.Errorf("a new lookup removed %v", acted)
	}

	var cluster, proc int
	_, _ = fmt.Sscanf(second.JobID, "%d.%d", &cluster, &proc)
	for name, v := range map[string]string{
		"JobStatus": "5", "HoldReasonCode": "3",
		"HoldReason": `"tapis_gahp: asking Tapis for your $SCRATCH with a job on vista-alice: failed"`,
	} {
		if err := f.schedd.SetJobAttr(cluster, proc, name, v); err != nil {
			t.Fatal(err)
		}
	}
	c := f.tapisCluster(t, alice, "tapis:vista")
	if l := c.Tapis.AccountLookup; l == nil || l.JobID != second.JobID || l.Running || !l.Failed ||
		!strings.Contains(l.Message, "could not find your $SCRATCH on Vista") {
		t.Errorf("the held lookup: %+v", l)
	}
	if !slices.Equal(c.Accounts, []string{"TG-ONE000001"}) || c.DefaultAccount != "TG-ONE000001" || c.Tapis.Scratch != "/scratch/1/alice" {
		t.Errorf("the finished lookup's account: %+v %+v", c, c.Tapis)
	}

	third := submit()
	if acted := f.schedd.ActedOn(); !slices.Equal(acted, []string{second.JobID}) || third.JobID == second.JobID {
		t.Errorf("the next lookup removed %v, want only %s", acted, second.JobID)
	}
	if status, raw := f.do(t, alice, http.MethodDelete, annexPath+"/"+third.JobID, nil); status != http.StatusNoContent {
		t.Errorf("removing a lookup: %d %s", status, raw)
	}
}

// A lookup that has waited past annexAccountStale is replaced, not
// answered.
func TestAnnexAccountLookupReplacesAStaleOne(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "tapis:stampede3"})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	stale := decodeAs[AnnexAccountLookup](t, raw)
	var cluster, proc int
	_, _ = fmt.Sscanf(stale.JobID, "%d.%d", &cluster, &proc)
	old := time.Now().Add(-annexAccountStale - time.Minute).Unix()
	if err := f.schedd.SetJobAttr(cluster, proc, "QDate", fmt.Sprint(old)); err != nil {
		t.Fatal(err)
	}
	status, raw = f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "tapis:stampede3"})
	fresh := decodeAs[AnnexAccountLookup](t, raw)
	if status != http.StatusCreated || fresh.Existing || fresh.JobID == stale.JobID {
		t.Errorf("a lookup after a stale one: %d %s", status, raw)
	}
	if acted := f.schedd.ActedOn(); !slices.Equal(acted, []string{stale.JobID}) {
		t.Errorf("removed %v, want %s", acted, stale.JobID)
	}
}

func TestAnnexAccountLookupRefusals(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	alice := f.session(t, "alice", "users")
	for _, c := range []struct {
		name   string
		auth   func(*http.Request)
		req    AnnexAccountRequest
		status int
		want   string
	}{
		{"not connected", alice, AnnexAccountRequest{Cluster: "tapis:stampede3"}, http.StatusConflict, "/api/v1/connect/site:tacc"},
		{"agent cluster", alice, AnnexAccountRequest{Cluster: "agent:anvil"}, http.StatusBadRequest, "agent"},
		{"bearer", f.bearer(t, "alice"), AnnexAccountRequest{Cluster: "tapis:stampede3"}, http.StatusNotFound, "browser session"},
	} {
		if status, raw := f.do(t, c.auth, http.MethodPost, annexAccountPath, c.req); status != c.status ||
			!strings.Contains(string(raw), c.want) {
			t.Errorf("%s: %d %s", c.name, status, raw)
		}
	}
	f.grantTACC(t, "alice")
	for name, req := range map[string]AnnexAccountRequest{
		"relative scratch": {Cluster: "tapis:stampede3", Scratch: "scratch/alice"},
		"macro in scratch": {Cluster: "tapis:stampede3", Scratch: "/scratch/$(Owner)"},
		"root as scratch":  {Cluster: "tapis:stampede3", Scratch: "/"},
		"bad system":       {Cluster: "tapis:stampede3", TapisSystem: "stampede3 tapis"},
	} {
		if status, raw := f.do(t, alice, http.MethodPost, annexAccountPath, req); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, status, raw)
		}
	}
	if n := len(f.schedd.SubmittedJobs()); n != 0 || f.credd.puts != 0 {
		t.Errorf("%d jobs submitted and %d tokens stored for refused lookups", n, f.credd.puts)
	}
}

// A TACC launch passes on the $SCRATCH and Tapis system given; an agent
// launch refuses them.
func TestAnnexLaunchTapisOverrides(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	status, raw := f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{
		Cluster: "tapis:vista", Scratch: " /scratch/09876/alice ", TapisSystem: "vista-tapis-test",
	})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	resp := decodeAs[AnnexLaunchResponse](t, raw)
	ad := submittedAds(t, f.schedd.SubmittedJobs())[resp.JobIDs[0]]
	if got := annexAdStr(ad, "remote_TapisSetupRoot"); got != "/scratch/09876/alice" {
		t.Errorf("remote_TapisSetupRoot = %q", got)
	}
	if got := annexAdStr(ad, "remote_TapisSetupFrom"); got != "vista-tapis-test" {
		t.Errorf("remote_TapisSetupFrom = %q", got)
	}
	status, raw = f.do(t, alice, http.MethodPost, annexPath, AnnexLaunchRequest{Cluster: "agent:anvil", Scratch: "/scratch/alice"})
	if status != http.StatusBadRequest || !strings.Contains(string(raw), "TACC") {
		t.Errorf("an agent launch with a $SCRATCH: %d %s", status, raw)
	}
}

func (f *annexFixture) submitLookup(t *testing.T, auth func(*http.Request), cluster string) AnnexAccountLookup {
	t.Helper()
	status, raw := f.do(t, auth, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: cluster})
	if status != http.StatusCreated {
		t.Fatalf("%d %s", status, raw)
	}
	return decodeAs[AnnexAccountLookup](t, raw)
}

// setJob sets attributes of a queued job by its id.
func (f *annexFixture) setJob(t *testing.T, jobID string, attrs map[string]string) {
	t.Helper()
	var cluster, proc int
	if _, err := fmt.Sscanf(jobID, "%d.%d", &cluster, &proc); err != nil {
		t.Fatal(err)
	}
	for name, v := range attrs {
		if err := f.schedd.SetJobAttr(cluster, proc, name, v); err != nil {
			t.Fatal(err)
		}
	}
}

// Output written to fill the listing puts at most annex.AccountMax
// allocations on it, and a message of a few names.
func TestAnnexAccountLookupOutputIsBounded(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	var taccinfo, slurm strings.Builder
	for i := 0; taccinfo.Len() < annexReadMax; i++ {
		fmt.Fprintf(&taccinfo, "allocation=A%d|1|1\n", i)
		fmt.Fprintf(&slurm, "allocation=account-with-a-long-name-%d||\n", i)
	}
	f.finishLookup(t, f.submitLookup(t, alice, "tapis:stampede3").JobID, taccinfo.String())
	f.finishLookup(t, f.submitLookup(t, alice, "tapis:vista").JobID, slurm.String())
	if c := f.tapisCluster(t, alice, "tapis:stampede3"); len(c.Allocations) != annex.AccountMax || len(c.Accounts) != annex.AccountMax {
		t.Errorf("%d allocations and %d accounts listed", len(c.Allocations), len(c.Accounts))
	}
	v := f.tapisCluster(t, alice, "tapis:vista").Tapis.AccountLookup
	if v == nil || len(v.SlurmAccounts) != annex.AccountMax || len(v.Message) > 1024 ||
		!strings.Contains(v.Message, fmt.Sprintf("and %d more", annex.AccountMax-annexAccountMessageNames)) {
		t.Errorf("the Slurm lookup: %+v", v)
	}
}

// A finished lookup whose output cannot be read is not read again on
// every listing.
func TestAnnexAccountFailedReadIsNotRetriedAtOnce(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	// Finished, with no output in its sandbox.
	f.setJob(t, f.submitLookup(t, alice, "tapis:stampede3").JobID, map[string]string{"JobStatus": "4", "CompletionDate": "1790000000"})
	for range 5 {
		if l := f.tapisCluster(t, alice, "tapis:stampede3").Tapis.AccountLookup; l == nil || !l.Failed {
			t.Fatalf("the unreadable lookup: %+v", l)
		}
	}
	if n := len(f.schedd.Transfers()); n != 1 {
		t.Errorf("5 listings read the same finished lookup %d times, want 1", n)
	}
}

// blockedReader gives its text once release is closed.
type blockedReader struct {
	release <-chan struct{}
	r       io.Reader
}

func (b *blockedReader) Read(p []byte) (int, error) {
	<-b.release
	return b.r.Read(p)
}

func (b *blockedReader) Close() error { return nil }

// A read of a lookup's output that is slow does not hold up the
// listing: the lookup is listed as pending, and the read, done once,
// serves the next request.
func TestAnnexAccountSlowReadDoesNotHoldTheListing(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	l := f.submitLookup(t, alice, "tapis:stampede3")
	f.setJob(t, l.JobID, map[string]string{"JobStatus": "4", "CompletionDate": "1790000000"})
	release := make(chan struct{})
	var cluster, proc int
	_, _ = fmt.Sscanf(l.JobID, "%d.%d", &cluster, &proc)
	f.schedd.AddSandbox(cluster, proc, fakeschedd.SandboxFile{Name: annex.AccountOutputFile, Size: int64(len(taccinfoOutput)),
		Open: func() io.ReadCloser { return &blockedReader{release, strings.NewReader(taccinfoOutput)} }})
	setBudget := func(d time.Duration) {
		f.s.annexAccounts.mu.Lock()
		f.s.annexAccounts.budget = d
		f.s.annexAccounts.mu.Unlock()
	}

	// The read cannot finish until release is closed, so this listing
	// answered without it.
	setBudget(time.Millisecond)
	c := f.tapisCluster(t, alice, "tapis:stampede3")
	if lk := c.Tapis.AccountLookup; lk == nil || !lk.Pending || lk.Failed || lk.Running || len(c.Accounts) != 0 {
		t.Errorf("while its output is read: %+v %+v", lk, c.Accounts)
	}

	close(release)
	setBudget(time.Minute)
	status, raw := f.do(t, alice, http.MethodGet, annexAccountPath+"?cluster=tapis:stampede3", nil)
	if got := decodeAs[AnnexAccountLookup](t, raw); status != http.StatusOK || got.Pending || len(got.Allocations) != 2 {
		t.Errorf("once read: %d %s", status, raw)
	}
	if n := len(f.schedd.Transfers()); n != 1 {
		t.Errorf("the output was read %d times, want 1", n)
	}
}

// Requests sent at once submit one lookup; the others answer it.
func TestAnnexAccountConcurrentRequestsSubmitOne(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	var wg sync.WaitGroup
	statuses := make([]int, 5)
	for i := range statuses {
		wg.Go(func() {
			statuses[i], _ = f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "tapis:stampede3"})
		})
	}
	wg.Wait()
	slices.Sort(statuses)
	if n := len(submittedAds(t, f.schedd.SubmittedJobs())); n != 1 ||
		!slices.Equal(statuses, []int{http.StatusOK, http.StatusOK, http.StatusOK, http.StatusOK, http.StatusCreated}) {
		t.Errorf("%d lookups submitted; statuses %v", n, statuses)
	}
}

// The newest lookup is found among many.
func TestAnnexAccountNewestOfManyLookups(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	// The fake schedd answers in this order; the newest is last.
	for i := range 60 {
		ad := fakeschedd.JobAd(500+i, 0, "alice", 4)
		ad.InsertAttrBool(annex.AccountMarker, true)
		ad.InsertAttrString(annex.MarkerCluster, "tapis:stampede3")
		ad.InsertAttr("QDate", int64(1_790_000_000+i))
		ad.InsertAttr("CompletionDate", int64(1_790_000_060+i))
		f.schedd.AddJobs(ad)
		out := "allocation=OLD000001|1|2027-01-01\n"
		if i == 59 {
			out = taccinfoOutput
		}
		f.schedd.AddSandbox(500+i, 0, fakeschedd.SandboxFile{Name: annex.AccountOutputFile, Size: int64(len(out)),
			Open: func() io.ReadCloser { return io.NopCloser(strings.NewReader(out)) }})
	}
	c := f.tapisCluster(t, alice, "tapis:stampede3")
	if lk := c.Tapis.AccountLookup; lk == nil || lk.JobID != "559.0" || !slices.Equal(c.Accounts, []string{"TG-ABC123456", "CDA24001"}) {
		t.Errorf("listed %+v with %v, want 559.0's", lk, c.Accounts)
	}
}

// GET follows the newest lookup of the cluster named, by id or name; a
// lookup held for its input is still running.
func TestAnnexAccountGetByClusterAndSpoolingHold(t *testing.T) {
	t.Parallel()
	f := newAnnexFixture(t, nil)
	f.grantTACC(t, "alice")
	alice := f.session(t, "alice", "users")
	stampede := f.submitLookup(t, alice, "tapis:stampede3")
	vista := f.submitLookup(t, alice, "tapis:vista")
	for query, want := range map[string]string{
		"?cluster=tapis:stampede3": stampede.JobID, "?cluster=stampede3": stampede.JobID,
		"?cluster=vista": vista.JobID, "": vista.JobID,
	} {
		status, raw := f.do(t, alice, http.MethodGet, annexAccountPath+query, nil)
		if got := decodeAs[AnnexAccountLookup](t, raw); status != http.StatusOK || got.JobID != want {
			t.Errorf("GET %q: %d %s, want job %s", query, status, raw, want)
		}
	}
	if status, raw := f.do(t, alice, http.MethodGet, annexAccountPath+"?cluster=tapis:frontera", nil); status != http.StatusNotFound {
		t.Errorf("GET of a cluster with no lookup: %d %s", status, raw)
	}

	f.setJob(t, stampede.JobID, map[string]string{"JobStatus": "5", "HoldReasonCode": "16"})
	if l := f.tapisCluster(t, alice, "tapis:stampede3").Tapis.AccountLookup; l == nil || !l.Running || l.Failed {
		t.Errorf("held for its input: %+v", l)
	}
	status, raw := f.do(t, alice, http.MethodPost, annexAccountPath, AnnexAccountRequest{Cluster: "tapis:stampede3"})
	if got := decodeAs[AnnexAccountLookup](t, raw); status != http.StatusOK || !got.Existing || got.JobID != stampede.JobID {
		t.Errorf("a lookup while one is held for its input: %d %s", status, raw)
	}
}
