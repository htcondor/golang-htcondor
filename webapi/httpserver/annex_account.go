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
// was read is kept in memory by job.

import (
	"bytes"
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
	// when it ended without what it looks up.
	Running     bool       `json:"running"`
	Failed      bool       `json:"failed,omitempty"`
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

// annexAccountCache is lookups' parsed output, by owner, job and QDate.
type annexAccountCache struct {
	mu sync.Mutex
	m  map[string]annex.Account
}

func (a *annexAccountCache) get(key string) (annex.Account, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, ok := a.m[key]
	return v, ok
}

func (a *annexAccountCache) put(key string, v annex.Account) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.m == nil || len(a.m) >= annexAccountCacheMax {
		a.m = map[string]annex.Account{}
	}
	a.m[key] = v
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
	ads, _, err := h.scheddFor(c.ctx).QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{
		Projection: annexAccountProjection, Limit: 50,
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

// accountLookupView is a lookup job's state, with what it found once it
// finished.
func (h *Handler) accountLookupView(c *annexCaller, ad *classad.ClassAd) AnnexAccountLookup {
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
	acct, err := h.readAccountLookup(c, ad)
	if err != nil {
		v.Failed, v.Message = true, fmt.Sprintf("The lookup finished, but its output could not be read: %v", err)
		return v
	}
	v.Scratch, v.Allocations, v.SlurmAccounts = acct.Scratch, acct.Allocations, acct.SlurmAccounts
	switch {
	case len(acct.Allocations) > 0:
		noun := "allocations"
		if len(acct.Allocations) == 1 {
			noun = "allocation"
		}
		v.Message = fmt.Sprintf("Found %d %s on %s", len(acct.Allocations), noun, title)
	case len(acct.SlurmAccounts) > 0:
		v.Message = fmt.Sprintf("TACC's list of your allocations on %s could not be read; Slurm lists %s. "+
			"Give the allocation as TACC spells it, such as TG-ABC123456", title, strings.Join(acct.SlurmAccounts, ", "))
	default:
		v.Message = "Found no allocations on " + title
	}
	return v
}

// readAccountLookup is a finished lookup's output, parsed.
func (h *Handler) readAccountLookup(c *annexCaller, ad *classad.ClassAd) (annex.Account, error) {
	key := c.owner + "/" + jobIDOf(ad) + "/" + strconv.FormatInt(adIntOf(ad, "QDate"), 10)
	if v, ok := h.annexAccounts.get(key); ok {
		return v, nil
	}
	out, _ := ad.EvaluateAttrString("Out")
	if out == "" {
		out = annex.AccountOutputFile
	}
	jc, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("ClusterId == %d && ProcId == %d",
		adIntOf(ad, "ClusterId"), adIntOf(ad, "ProcId")))
	if err != nil {
		return annex.Account{}, err
	}
	text, err := h.readSandboxFile(c.ctx, jc, out, annexReadMax)
	if err != nil {
		return annex.Account{}, err
	}
	v := annex.ParseAccount(text)
	h.annexAccounts.put(key, v)
	return v, nil
}

// attachAccountLookups puts each connected TACC cluster's newest lookup,
// and what the newest finished one found, on the listing.
func (h *Handler) attachAccountLookups(c *annexCaller, targets []*annexTarget) {
	want := false
	for _, t := range targets {
		want = want || (t.def != nil && t.view.Tapis != nil && t.view.Tapis.Connected)
	}
	if !want {
		return
	}
	jobs, err := h.annexAccountJobs(c)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Reading account lookups failed", "owner", c.owner, "error", err)
		return
	}
	for _, t := range targets {
		if t.def == nil || t.view.Tapis == nil || !t.view.Tapis.Connected {
			continue
		}
		var found *AnnexAccountLookup
		for _, ad := range jobs {
			if lookupClusterOf(ad) != t.view.ID {
				continue
			}
			if t.view.Tapis.AccountLookup == nil {
				v := h.accountLookupView(c, ad)
				t.view.Tapis.AccountLookup = &v
				if v.JobStatus == 4 && !v.Failed {
					found = &v
					break
				}
				continue
			}
			if adIntOf(ad, "JobStatus") == 4 {
				if v := h.accountLookupView(c, ad); !v.Failed {
					found = &v
					break
				}
			}
		}
		if found == nil {
			continue
		}
		applyAccount(&t.view, found)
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
			h.writeJSON(w, http.StatusOK, h.accountLookupView(c, ad))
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
			v := h.accountLookupView(c, ad)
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
	at := now.UTC().Truncate(time.Second)
	h.writeJSON(w, http.StatusCreated, AnnexAccountLookup{
		JobID: jobIDOf(procAds[0]), Cluster: target.view.ID, JobStatus: 1, Running: true, SubmittedAt: &at,
		Message: "Looking up your account on " + target.view.Title,
	})
}

// tapisOverrides checks a request's $SCRATCH and Tapis system: the
// $SCRATCH to give (empty for none) and the system to copy (from when
// none is named).
func tapisOverrides(scratch, system, from string) (string, string, *annexError) {
	scratch = strings.TrimSpace(scratch)
	if t := strings.TrimRight(scratch, "/"); t != "" {
		scratch = t
	}
	if scratch != "" && (!strings.HasPrefix(scratch, "/") || scratch == "/" || !annex.ValidScratch(scratch)) {
		return "", "", annexRefusal(http.StatusBadRequest,
			"The $SCRATCH directory %q is not valid: an absolute path of letters, digits, '.', '_', '-' and '/'", scratch)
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
