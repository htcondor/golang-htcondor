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

// The account lookup on TACC's clusters: POST /api/v1/annexes/account
// submits, as the caller, a short Tapis FORK job that prints the
// caller's $SCRATCH and allocations (annex.AccountScript), and the
// cluster listing reads what it found.
//
// The job is the record. A finished lookup stays in the caller's queue
// (leave_in_queue) until the next one replaces it, so nothing is stored
// on this server: the listing finds the newest lookup of each cluster
// with a query as the caller and reads its output from the sandbox,
// also as the caller. A finished job's output does not change, so what
// was read is kept in memory by job; a read that failed is not tried
// again for a while. The listing waits a short time for reads, and a
// read still going then finishes in the background for the next one.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

const (
	annexAccountPath = annexPath + "/account"
	// annexAccountStale is how long a lookup may wait or run before a
	// new one replaces it.
	annexAccountStale = 15 * time.Minute
	// annexAccountCacheMax is the most lookups' output kept in memory.
	annexAccountCacheMax = 4096
	// annexAccountRetry is how long a failed read of a lookup's output
	// stands before it is tried again.
	annexAccountRetry = 5 * time.Minute
	// annexAccountReadBudget is how long a request waits for lookups'
	// output to be read.
	annexAccountReadBudget = 3 * time.Second
	// annexAccountMessageNames is the most Slurm account names a message
	// spells out.
	annexAccountMessageNames = 8
)

// AnnexAccountRequest is POST /api/v1/annexes/account.
type AnnexAccountRequest struct {
	// Cluster is one of TACC's clusters, as the listing names it.
	Cluster   string `json:"cluster"`
	Connector string `json:"connector,omitempty"`
	// Scratch is the $SCRATCH directory to make the caller's Tapis
	// system with, when Tapis cannot find it.
	Scratch string `json:"scratch,omitempty"`
	// TapisSystem is the public Tapis system to copy, in place of the
	// cluster's.
	TapisSystem string `json:"tapis_system,omitempty"`
}

// AnnexAccountLookup is an account lookup on one of TACC's clusters.
type AnnexAccountLookup struct {
	JobID     string `json:"job_id"`
	Cluster   string `json:"cluster"`
	JobStatus int64  `json:"job_status"`
	// Running is set until it finished, was held or was removed; Failed
	// when it ended without what it looks up. Pending is a finished
	// lookup whose output is still being read: ask again shortly.
	Running     bool       `json:"running"`
	Failed      bool       `json:"failed,omitempty"`
	Pending     bool       `json:"pending,omitempty"`
	Message     string     `json:"message"`
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	// What it found, once it finished.
	Scratch     string             `json:"scratch,omitempty"`
	Allocations []annex.Allocation `json:"allocations,omitempty"`
	// SlurmAccounts are the names Slurm lists, when TACC's own list could
	// not be read. Slurm spells them in lowercase, which TACC's batch
	// system refuses as an allocation.
	SlurmAccounts []string `json:"slurm_accounts,omitempty"`
	// Existing is set when a request found a lookup already running
	// rather than submitting another.
	Existing bool `json:"existing,omitempty"`
}

// annexAccountRead is one read of a lookup's output, by owner, job and
// QDate. done is closed once acct or err is set.
type annexAccountRead struct {
	done chan struct{}
	acct annex.Account
	err  error
	at   time.Time
}

// annexAccountCache is lookups' output: read once per job, a failure
// kept for annexAccountRetry, and one read at a time per job.
type annexAccountCache struct {
	mu    sync.Mutex
	reads map[string]*annexAccountRead
	// budget, when set, replaces annexAccountReadBudget.
	budget time.Duration
	// locks serialize the lookups one owner submits on one cluster.
	locks map[string]*annexAccountLock
}

type annexAccountLock struct {
	mu    sync.Mutex
	users int
}

// read is the read of key: the one kept or going, or a new one that read
// starts in the background, calling done, when not nil, once it is.
func (a *annexAccountCache) read(key string, read func() (annex.Account, error), done func()) *annexAccountRead {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r := a.reads[key]; r != nil {
		select {
		case <-r.done:
			if r.err == nil || time.Since(r.at) < annexAccountRetry {
				return r
			}
		default:
			return r
		}
	}
	if a.reads == nil || len(a.reads) >= annexAccountCacheMax {
		a.reads = map[string]*annexAccountRead{}
	}
	r := &annexAccountRead{done: make(chan struct{})}
	a.reads[key] = r
	go func() {
		acct, err := read()
		a.mu.Lock()
		r.acct, r.err, r.at = acct, err, time.Now()
		a.mu.Unlock()
		close(r.done)
		if done != nil {
			done()
		}
	}()
	return r
}

func (a *annexAccountCache) readBudget() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.budget > 0 {
		return a.budget
	}
	return annexAccountReadBudget
}

// lock holds key's lock; the function it returns lets it go.
func (a *annexAccountCache) lock(key string) func() {
	a.mu.Lock()
	if a.locks == nil {
		a.locks = map[string]*annexAccountLock{}
	}
	l := a.locks[key]
	if l == nil {
		l = &annexAccountLock{}
		a.locks[key] = l
	}
	l.users++
	a.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		a.mu.Lock()
		if l.users--; l.users == 0 {
			delete(a.locks, key)
		}
		a.mu.Unlock()
	}
}

var annexAccountProjection = []string{
	"ClusterId", "ProcId", "JobStatus", "HoldReason", "HoldReasonCode", "QDate", "CompletionDate",
	"EnteredCurrentStatus", annex.MarkerCluster, "Out",
}

// annexAccountJobs are the caller's lookup jobs, newest first.
func (h *Handler) annexAccountJobs(c *annexCaller) ([]*classad.ClassAd, error) {
	constraint, err := scopeToActor(c.ctx, c.actor, annex.AccountConstraint)
	if err != nil {
		return nil, err
	}
	// All of them: the newest is found by sorting.
	ads, _, err := h.scheddFor(c.ctx).QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{
		Projection: annexAccountProjection, Limit: -1,
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(ads, func(a, b *classad.ClassAd) int {
		if d := adIntOf(b, "QDate") - adIntOf(a, "QDate"); d != 0 {
			return int(d)
		}
		return int(adIntOf(b, "ClusterId") - adIntOf(a, "ClusterId"))
	})
	return ads, nil
}

func lookupClusterOf(ad *classad.ClassAd) string {
	v, _ := ad.EvaluateAttrString(annex.MarkerCluster)
	return v
}

func tapisTitleOf(clusterID string) string {
	_, name := annex.ParseClusterID(clusterID)
	if tc := annex.TapisClusterByName(name); tc != nil {
		return tc.Title
	}
	return name
}

// lookupRunning reports whether a lookup job has yet to end: not
// finished, removed, or held for anything but its input.
func lookupRunning(ad *classad.ClassAd) bool {
	switch adIntOf(ad, "JobStatus") {
	case 3, 4:
		return false
	case 5:
		return adIntOf(ad, "HoldReasonCode") == 16
	}
	return true
}

func adTimeOf(ad *classad.ClassAd, name string) *time.Time {
	if v := adIntOf(ad, name); v > 0 {
		t := time.Unix(v, 0).UTC()
		return &t
	}
	return nil
}

// readLookups reads the output of the finished lookups among ads, at
// once, and waits for them at most the read budget. A read not done by
// then is left out, and goes on for the next request.
func (h *Handler) readLookups(c *annexCaller, ads []*classad.ClassAd) map[string]*annexAccountRead {
	out := map[string]*annexAccountRead{}
	for _, ad := range ads {
		if adIntOf(ad, "JobStatus") != 4 {
			continue
		}
		key := c.owner + "/" + jobIDOf(ad) + "/" + strconv.FormatInt(adIntOf(ad, "QDate"), 10)
		out[jobIDOf(ad)] = h.annexAccounts.read(key, func() (annex.Account, error) { return h.readAccountLookup(c, ad) },
			func() { h.notifyAnnexClusters(c.owner) })
	}
	deadline := time.NewTimer(h.annexAccounts.readBudget())
	defer deadline.Stop()
wait:
	for _, r := range out {
		select {
		case <-r.done:
		case <-deadline.C:
			break wait
		}
	}
	for id, r := range out {
		select {
		case <-r.done:
		default:
			delete(out, id)
		}
	}
	return out
}

// accountLookupView is a lookup job's state, with what it found once it
// finished: read is its output, nil when it is still being read.
func accountLookupView(ad *classad.ClassAd, read *annexAccountRead) AnnexAccountLookup {
	id := jobIDOf(ad)
	cluster := lookupClusterOf(ad)
	title := tapisTitleOf(cluster)
	v := AnnexAccountLookup{
		JobID: id, Cluster: cluster, JobStatus: adIntOf(ad, "JobStatus"), Running: lookupRunning(ad),
		SubmittedAt: adTimeOf(ad, "QDate"),
	}
	if v.Running {
		v.Message = "Looking up your account on " + title
		return v
	}
	v.FinishedAt = adTimeOf(ad, "CompletionDate")
	if v.FinishedAt == nil {
		v.FinishedAt = adTimeOf(ad, "EnteredCurrentStatus")
	}
	switch v.JobStatus {
	case 3:
		v.Failed, v.Message = true, "The lookup was removed"
		return v
	case 5:
		reason, _ := ad.EvaluateAttrString("HoldReason")
		v.Failed, v.Message = true, annex.AccountHoldMessage(title, reason)
		return v
	}
	if read == nil {
		v.Pending, v.Message = true, "The lookup finished; its result is still being read"
		return v
	}
	if read.err != nil {
		v.Failed, v.Message = true, fmt.Sprintf("The lookup finished, but its output could not be read: %v", read.err)
		return v
	}
	acct := read.acct
	v.Scratch, v.Allocations, v.SlurmAccounts = acct.Scratch, acct.Allocations, acct.SlurmAccounts
	switch {
	case len(acct.Allocations) > 0:
		noun := "allocations"
		if len(acct.Allocations) == 1 {
			noun = "allocation"
		}
		v.Message = fmt.Sprintf("Found %d %s on %s", len(acct.Allocations), noun, title)
	case len(acct.SlurmAccounts) > 0:
		names := acct.SlurmAccounts
		listed := strings.Join(names[:min(len(names), annexAccountMessageNames)], ", ")
		if more := len(names) - annexAccountMessageNames; more > 0 {
			listed += fmt.Sprintf(" and %d more", more)
		}
		v.Message = fmt.Sprintf("TACC's list of your allocations on %s could not be read; Slurm lists %s. "+
			"Give the allocation as TACC spells it, such as TG-ABC123456", title, listed)
	default:
		v.Message = "Found no allocations on " + title
	}
	return v
}

// readAccountLookup reads and parses a finished lookup's output.
func (h *Handler) readAccountLookup(c *annexCaller, ad *classad.ClassAd) (annex.Account, error) {
	out, _ := ad.EvaluateAttrString("Out")
	if out == "" {
		out = annex.AccountOutputFile
	}
	jc, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("ClusterId == %d && ProcId == %d",
		adIntOf(ad, "ClusterId"), adIntOf(ad, "ProcId")))
	if err != nil {
		return annex.Account{}, err
	}
	// It may outlive the request that started it.
	text, err := h.readSandboxFile(context.WithoutCancel(c.ctx), jc, out, annexReadMax)
	if err != nil {
		return annex.Account{}, err
	}
	return annex.ParseAccount(text), nil
}

// newestLookups are a cluster's newest lookup and the newest finished
// one before it, either nil.
func newestLookups(jobs []*classad.ClassAd, cluster string) (latest, prevDone *classad.ClassAd) {
	for _, ad := range jobs {
		if lookupClusterOf(ad) != cluster {
			continue
		}
		if latest == nil {
			latest = ad
			continue
		}
		if adIntOf(ad, "JobStatus") == 4 {
			return latest, ad
		}
	}
	return latest, nil
}

// attachAccountLookups puts each connected TACC cluster's newest lookup,
// and what the newest finished one found, on the listing.
func (h *Handler) attachAccountLookups(c *annexCaller, targets []*annexTarget) {
	var mine []*annexTarget
	for _, t := range targets {
		if t.def != nil && t.view.Tapis != nil && t.view.Tapis.Connected {
			mine = append(mine, t)
		}
	}
	if len(mine) == 0 {
		return
	}
	jobs, err := h.annexAccountJobs(c)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Reading account lookups failed", "owner", c.owner, "error", err)
		return
	}
	type pair struct{ latest, prevDone *classad.ClassAd }
	pairs := make([]pair, len(mine))
	var ads []*classad.ClassAd
	for i, t := range mine {
		latest, prevDone := newestLookups(jobs, t.view.ID)
		pairs[i] = pair{latest, prevDone}
		for _, ad := range []*classad.ClassAd{latest, prevDone} {
			if ad != nil {
				ads = append(ads, ad)
			}
		}
	}
	reads := h.readLookups(c, ads)
	for i, t := range mine {
		p := pairs[i]
		if p.latest == nil {
			continue
		}
		v := accountLookupView(p.latest, reads[jobIDOf(p.latest)])
		t.view.Tapis.AccountLookup = &v
		found := &v
		if v.JobStatus != 4 || v.Failed || v.Pending {
			found = nil
			if p.prevDone != nil {
				if prev := accountLookupView(p.prevDone, reads[jobIDOf(p.prevDone)]); !prev.Failed && !prev.Pending {
					found = &prev
				}
			}
		}
		if found != nil {
			applyAccount(&t.view, found)
		}
	}
}

// applyAccount puts what a lookup found on a TACC cluster.
func applyAccount(v *AnnexCluster, found *AnnexAccountLookup) {
	v.Tapis.Scratch = found.Scratch
	v.Tapis.AccountCheckedAt = found.FinishedAt
	v.Allocations = found.Allocations
	v.Accounts = nil
	for _, a := range found.Allocations {
		v.Accounts = append(v.Accounts, a.Name)
	}
	if len(v.Accounts) == 1 {
		v.DefaultAccount = v.Accounts[0]
	}
}

// handleAnnexAccount serves /api/v1/annexes/account: POST looks up the
// caller's account on one of TACC's clusters, GET follows the newest
// lookup.
func (h *Handler) handleAnnexAccount(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	if r.Method == http.MethodPost {
		h.submitAccountLookup(w, r, c)
		return
	}
	want := r.URL.Query().Get("cluster")
	jobs, err := h.annexAccountJobs(c)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not list your account lookups: "+err.Error())
		return
	}
	for _, ad := range jobs {
		if cl := lookupClusterOf(ad); want == "" || cl == want || cl == annex.ClusterID(annex.KindTapis, want) {
			reads := h.readLookups(c, []*classad.ClassAd{ad})
			h.writeJSON(w, http.StatusOK, accountLookupView(ad, reads[jobIDOf(ad)]))
			return
		}
	}
	h.writeError(w, http.StatusNotFound, "You have no account lookup")
}

func (h *Handler) submitAccountLookup(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	var req AnnexAccountRequest
	if !h.readAnnexJSON(w, r, &req) {
		return
	}
	target, refusal := h.findAnnexTarget(c, req.Cluster, req.Connector)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	if target.def == nil {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf(
			"Only TACC's clusters are looked up this way; the agent on %s reports your allocations there", target.view.Title))
		return
	}
	if !target.view.Ready {
		h.writeError(w, http.StatusConflict, target.view.NotReady)
		return
	}
	lookup := annex.AccountLookup{
		ClusterID: target.view.ID, Title: target.view.Title, TapisTenant: target.view.Tapis.Tenant,
		CreddService: target.def.Service, TapisFrom: target.view.Tapis.System,
	}
	var bad *annexError
	lookup.TapisSetupRoot, lookup.TapisFrom, bad = tapisOverrides(req.Scratch, req.TapisSystem, lookup.TapisFrom)
	if bad != nil {
		h.writeError(w, bad.status, bad.msg)
		return
	}
	submitFile, err := lookup.SubmitFile()
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// One at a time per cluster: a second request finds the first's job.
	unlock := h.annexAccounts.lock(c.owner + "/" + target.view.ID)
	defer unlock()
	jobs, err := h.annexAccountJobs(c)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not list your account lookups: "+err.Error())
		return
	}
	now := time.Now()
	var replaced []int
	keptFinished := false
	for _, ad := range jobs {
		if lookupClusterOf(ad) != target.view.ID {
			continue
		}
		switch {
		case lookupRunning(ad) && now.Sub(time.Unix(adIntOf(ad, "QDate"), 0)) < annexAccountStale:
			v := accountLookupView(ad, nil)
			v.Existing = true
			h.writeJSON(w, http.StatusOK, v)
			return
		case adIntOf(ad, "JobStatus") == 4 && !keptFinished:
			// The newest finished lookup stays until this one finishes.
			keptFinished = true
		default:
			replaced = append(replaced, int(adIntOf(ad, "ClusterId")))
		}
	}

	if refusal := h.storeTapisToken(c, *target.def); refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	clusterID, procAds, err := h.submitJob(c.ctx, submitFile)
	if err != nil {
		h.writeSubmitFailure(c.ctx, w, err)
		return
	}
	if len(procAds) != 1 {
		h.removeAnnexCluster(c.ctx, c, clusterID, "the account lookup was not submitted as one job")
		h.writeError(w, http.StatusInternalServerError, "The account lookup was not submitted as one job")
		return
	}
	data, err := tarOf(spoolTarEntry{Name: annex.AccountExecutableName, Mode: 0o755, Content: annex.AccountScript})
	if err == nil {
		err = h.scheddFor(c.ctx).SpoolJobFilesFromTar(c.ctx, procAds, bytes.NewReader(data))
	}
	if err != nil {
		h.removeAnnexCluster(c.ctx, c, clusterID, "its executable could not be sent")
		h.writeError(w, http.StatusBadGateway, "Could not send the account lookup its executable ("+err.Error()+"); it was removed")
		return
	}
	for _, id := range replaced {
		h.removeAnnexCluster(c.ctx, c, id, "a new account lookup replaces it")
	}
	h.logger.Info(logging.DestinationHTTP, "Account lookup submitted", "owner", c.owner, "cluster", target.view.ID,
		"job_cluster", clusterID)
	h.notifyAnnexClusters(c.owner)
	at := now.UTC().Truncate(time.Second)
	h.writeJSON(w, http.StatusCreated, AnnexAccountLookup{
		JobID: jobIDOf(procAds[0]), Cluster: target.view.ID, JobStatus: 1, Running: true, SubmittedAt: &at,
		Message: "Looking up your account on " + target.view.Title,
	})
}

// launchTapisOverrides is a launch's $SCRATCH and Tapis system
// overrides, which only a TACC cluster takes.
func launchTapisOverrides(v AnnexCluster, req AnnexLaunchRequest) (string, string, *annexError) {
	if v.Kind == annex.KindTapis {
		return tapisOverrides(req.Scratch, req.TapisSystem, v.Tapis.System)
	}
	if strings.TrimSpace(req.Scratch) != "" || strings.TrimSpace(req.TapisSystem) != "" {
		return "", "", annexRefusal(http.StatusBadRequest, "A $SCRATCH directory and a Tapis system are for TACC's clusters only")
	}
	return "", "", nil
}

// tapisOverrides checks a request's $SCRATCH and Tapis system: the
// $SCRATCH to give (empty for none) and the system to copy (from when
// none is named).
func tapisOverrides(scratch, system, from string) (string, string, *annexError) {
	scratch = strings.TrimSpace(scratch)
	if t := strings.TrimRight(scratch, "/"); t != "" {
		scratch = t
	}
	if scratch != "" && !annex.ValidScratch(scratch) {
		return "", "", annexRefusal(http.StatusBadRequest,
			"The $SCRATCH directory %q is not valid: an absolute path of letters, digits, '.', '_', '-' and '/', "+
				"with no empty, '.' or '..' part", scratch)
	}
	system = strings.TrimSpace(system)
	if !annex.ValidTapisSystem(system) {
		return "", "", annexRefusal(http.StatusBadRequest, "The Tapis system %q is not a Tapis system id", system)
	}
	if system == "" {
		system = from
	}
	return scratch, system, nil
}
