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

// Remote jobs through site agents: the endpoints the GAHP calls as the
// job's owner, and the ones the agent calls for its cluster's jobs. See
// design_notes/SITE_AGENT.md, "Endpoints" and "Files".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
)

// Fixed job limits; the knobs are in SiteAgentConfig.
const (
	siteJobCreateRate  = 20 // jobs created per second per user
	siteJobCreateBurst = 200
	siteJobKeep        = 7 * 24 * time.Hour
	// siteAgentJobsPage is the most jobs one GET /api/v1/agent/jobs
	// lists.
	siteAgentJobsPage = 500
	// siteAgentReportMax bounds an agent's status report: a thousand
	// updates, each possibly listing many outputs.
	siteAgentReportMax = 16 << 20
)

// parseSiteWait reads ?wait=: seconds, or a duration such as "60s", up
// to MaxWaitSeconds.
func parseSiteWait(r *http.Request) (time.Duration, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("wait"))
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		n, nerr := strconv.Atoi(raw)
		if nerr != nil {
			return 0, fmt.Errorf("wait %q is not a number of seconds or a duration", raw)
		}
		d = time.Duration(n) * time.Second
	}
	if d < 0 {
		d = 0
	}
	return min(d, siteagent.MaxWaitSeconds*time.Second), nil
}

// waitForSiteJob waits up to wait for done to hold of job id, and
// returns the job as it is then.
func (h *Handler) waitForSiteJob(ctx context.Context, w http.ResponseWriter, id int64, wait time.Duration,
	done func(*siteJobRow) bool) (*siteJobRow, error) {
	store := h.siteAgents()
	if wait > 0 {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 15*time.Second))
	}
	deadline := time.Now().Add(wait)
	for {
		woken, stop := h.siteJobWake.wait(id)
		j, err := store.jobByID(ctx, id)
		if err != nil || j == nil || done(j) || !time.Now().Before(deadline) {
			stop()
			return j, err
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-woken:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			stop()
			return j, ctx.Err()
		}
		timer.Stop()
		stop()
	}
}

func notSubmitting(j *siteJobRow) bool {
	return j.State != siteagent.JobCreated && j.State != siteagent.JobSubmitting
}

// siteJobPath is a request under /api/v1/clusters/<cluster>/jobs/<key>.
type siteJobPath struct {
	cluster, key string
	// rest is what follows the key: "", "hold", "release",
	// "inputs/<n>" or "outputs/<n>".
	rest []string
}

// handleSiteJobRequest serves everything under a job's path.
func (h *Handler) handleSiteJobRequest(w http.ResponseWriter, r *http.Request, p siteJobPath) {
	if !siteagent.ValidClusterName(p.cluster) || !siteagent.ValidJobKey(p.key) {
		h.writeError(w, http.StatusNotFound,
			"Not a job: a job key is 8 to 64 letters, digits, '-' or '_', after a cluster name")
		return
	}
	switch {
	case len(p.rest) == 0:
		h.handleSiteJob(w, r, p)
	case len(p.rest) == 1 && (p.rest[0] == "hold" || p.rest[0] == "release"):
		h.handleSiteJobAction(w, r, p, p.rest[0])
	case len(p.rest) == 2 && p.rest[0] == "inputs":
		h.handleSiteJobInput(w, r, p)
	case len(p.rest) == 2 && p.rest[0] == "outputs":
		h.handleSiteJobOutput(w, r, p)
	default:
		h.writeError(w, http.StatusNotFound, "Not found")
	}
}

// siteJobOwner authenticates the job's owner and finds the cluster.
func (h *Handler) siteJobOwner(w http.ResponseWriter, r *http.Request, cluster string) (context.Context, string, *siteClusterRow, bool) {
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return nil, "", nil, false
	}
	c, err := h.siteAgents().get(ctx, owner, cluster)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a cluster failed", "owner", owner, "cluster", cluster, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the cluster")
		return nil, "", nil, false
	}
	if c == nil {
		h.writeError(w, http.StatusNotFound, "You have no cluster named "+strconv.Quote(cluster))
		return nil, "", nil, false
	}
	return ctx, owner, c, true
}

// siteJobOf reads owner's job, answering 404 when there is none.
func (h *Handler) siteJobOf(ctx context.Context, w http.ResponseWriter, owner string, p siteJobPath) (*siteJobRow, bool) {
	j, err := h.siteAgents().getJob(ctx, owner, p.cluster, p.key)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a remote job failed", "owner", owner, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the job")
		return nil, false
	}
	if j == nil {
		h.writeError(w, http.StatusNotFound, "You have no job "+strconv.Quote(p.key)+" on cluster "+strconv.Quote(p.cluster))
		return nil, false
	}
	return j, true
}

// writeSiteJobErr answers a failed job operation.
func (h *Handler) writeSiteJobErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, errSiteTaskQueueFull):
		w.Header().Set("Retry-After", "30")
		h.writeError(w, http.StatusTooManyRequests,
			"Too many tasks are waiting for this cluster's agent; is it running? Try again later")
	case errors.Is(err, errSiteJobState):
		h.writeError(w, http.StatusConflict, err.Error())
	default:
		h.logger.Error(logging.DestinationHTTP, what+" failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not "+strings.ToLower(what[:1])+what[1:])
	}
}

// handleSiteJob serves PUT (create), GET and DELETE of one job.
func (h *Handler) handleSiteJob(w http.ResponseWriter, r *http.Request, p siteJobPath) {
	if r.Method != http.MethodPut && r.Method != http.MethodGet && r.Method != http.MethodDelete {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, c, ok := h.siteJobOwner(w, r, p.cluster)
	if !ok {
		return
	}
	wait, err := parseSiteWait(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	store := h.siteAgents()
	switch r.Method {
	case http.MethodGet:
		if j, ok := h.siteJobOf(ctx, w, owner, p); ok {
			h.writeJSON(w, http.StatusOK, j.view())
		}
		return
	case http.MethodDelete:
		j, ok := h.siteJobOf(ctx, w, owner, p)
		if !ok {
			return
		}
		before := j.State
		j, err := store.requestCancel(ctx, j.ID, h.siteAgent.MaxPendingTasks, time.Now())
		if err != nil {
			h.writeSiteJobErr(w, "Cancelling the job", err)
			return
		}
		if j.State != before {
			h.siteAgentWake.wake(c.ID)
			h.siteJobWake.wake(j.ID)
			if j.State == siteagent.JobCancelRequested || before == siteagent.JobCreated {
				h.logger.Info(logging.DestinationSecurity, "Remote job cancel requested",
					"owner", owner, "cluster", c.Name, "job", p.key, "batch_job_id", j.BatchJobID)
				h.auditSiteJob(r.Context(), r, owner, owner, c.Name, p.key, "cancel", "", map[string]any{"BatchJobId": j.BatchJobID})
			}
		}
		j, err = h.waitForSiteJob(ctx, w, j.ID, wait, func(j *siteJobRow) bool { return j.State != siteagent.JobCancelRequested })
		if err != nil || j == nil {
			return
		}
		status := http.StatusOK
		if j.State == siteagent.JobCancelRequested || j.State == siteagent.JobCleaning {
			status = http.StatusAccepted
		}
		h.writeJSON(w, status, j.view())
		return
	}

	if !h.siteJobCreateLimiter().Allow(owner) {
		w.Header().Set("Retry-After", "1")
		h.writeError(w, http.StatusTooManyRequests, "You are creating remote jobs faster than this server allows; slow down")
		return
	}
	in, ok := h.readSiteJobCreate(ctx, w, r, c, owner, p.key)
	if !ok {
		return
	}
	desc := in.desc
	j, created, err := store.createJob(ctx, c, p.key, in, h.siteAgent.MaxActiveJobs, h.siteAgent.MaxPendingTasks, time.Now())
	switch {
	case errors.Is(err, errSiteJobGone):
		w.Header().Set("Retry-After", "1")
		h.writeError(w, http.StatusServiceUnavailable, "Job "+strconv.Quote(p.key)+
			" was removed while it was being created again; try again")
		return
	case errors.Is(err, errSiteJobConflict):
		h.writeError(w, http.StatusConflict, "Job "+strconv.Quote(p.key)+
			" exists on this cluster with a different description; use another key")
		return
	case errors.Is(err, errSiteJobLimit):
		w.Header().Set("Retry-After", "60")
		h.writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
			"You have %d active remote jobs, the most this server allows (%s); remove some first",
			h.siteAgent.MaxActiveJobs, knobs.SiteAgentMaxActiveJobs.Name()))
		return
	case err != nil:
		h.writeSiteJobErr(w, "Creating the job", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		h.siteAgentWake.wake(c.ID)
		h.logger.Info(logging.DestinationSecurity, "Remote job submitted",
			"owner", owner, "cluster", c.Name, "job", p.key, "inputs", len(desc.Inputs),
			"queue", desc.Batch.Queue, "project", desc.Batch.Project)
		h.auditSiteJob(r.Context(), r, owner, owner, c.Name, p.key, "submit", "", map[string]any{
			"Inputs": len(desc.Inputs), "Queue": desc.Batch.Queue, "Project": desc.Batch.Project,
		})
	} else {
		// The GAHP asking again is the GAHP asking after the job.
		h.noteGAHPSaw(ctx, j)
	}
	j, err = h.waitForSiteJob(ctx, w, j.ID, wait, notSubmitting)
	if err != nil || j == nil {
		return
	}
	h.writeJSON(w, status, j.view())
}

// readSiteJobCreate reads the description a job is created with, and
// decides its credential, answering the request when either is refused.
// A job that exists already keeps the grant it was created with: the
// GAHP asking again, its first answer lost, is not decided again.
func (h *Handler) readSiteJobCreate(ctx context.Context, w http.ResponseWriter, r *http.Request,
	c *siteClusterRow, owner, key string) (*siteJobCreate, bool) {
	setBodyLimit(w, r, siteagent.MaxJobDescriptionBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("Could not read the job description; it may be over %d bytes", siteagent.MaxJobDescriptionBytes))
		return nil, false
	}
	desc, err := parseSiteJobDescription(raw, c.BatchSystem)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "The job description is not valid: "+err.Error())
		return nil, false
	}
	for _, in := range desc.Inputs {
		if in.URL == "" && in.Size > h.siteAgent.MaxInputBytes {
			h.writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
				"Input %q is %d bytes; this server relays at most %d bytes per file (%s)",
				in.Name, in.Size, h.siteAgent.MaxInputBytes, knobs.SiteAgentMaxInputBytes.Name()))
			return nil, false
		}
	}
	if desc.Credential == nil {
		return &siteJobCreate{desc: desc}, true
	}
	if j, err := h.siteAgents().getJob(ctx, owner, c.Name, key); err == nil && j != nil {
		return &siteJobCreate{desc: desc, existing: true}, true
	}
	grant, refusal := h.siteJobCredentialGrant(ctx, r, c, desc.Credential)
	if refusal != nil && desc.Credential.Optional {
		h.logger.Info(logging.DestinationSecurity, "Remote job created without its optional credential",
			"owner", owner, "cluster", c.Name, "job", key, "reason", refusal.msg)
		return &siteJobCreate{desc: desc}, true
	}
	if refusal != nil {
		h.writeError(w, refusal.status, "The job's credential is refused: "+refusal.msg)
		return nil, false
	}
	return &siteJobCreate{desc: desc, grant: grant}, true
}

// parseSiteJobDescription reads a job description for a cluster whose
// agent found batchSystem: its extra options must be that system's.
func parseSiteJobDescription(raw []byte, batchSystem string) (*siteagent.JobDescription, error) {
	desc, err := siteagent.ParseJobDescription(raw)
	if err != nil {
		return nil, err
	}
	if err := desc.Batch.CheckFor(batchSystem); err != nil {
		return nil, err
	}
	return desc, nil
}

// handleSiteJobAction serves POST .../hold and .../release.
func (h *Handler) handleSiteJobAction(w http.ResponseWriter, r *http.Request, p siteJobPath, action string) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, c, ok := h.siteJobOwner(w, r, p.cluster)
	if !ok {
		return
	}
	wait, err := parseSiteWait(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	j, ok := h.siteJobOf(ctx, w, owner, p)
	if !ok {
		return
	}
	store := h.siteAgents()
	resubmit := action == "release" && (j.State == siteagent.JobRefused ||
		(j.State == siteagent.JobHeld && j.HoldKind != siteHoldBatch && j.HoldKind != siteHoldAway) ||
		(j.State == siteagent.JobHeld && j.HoldKind == siteHoldAway && j.BatchJobID == "" && j.HeldFrom != siteagent.JobFinished))
	if action == "hold" {
		j, err = store.requestHold(ctx, j.ID, h.siteAgent.MaxPendingTasks, time.Now())
	} else {
		j, err = store.requestRelease(ctx, j.ID, h.siteAgent.MaxPendingTasks, time.Now())
	}
	if err != nil {
		h.writeSiteJobErr(w, "Queuing the "+action, err)
		return
	}
	h.siteAgentWake.wake(c.ID)
	h.logger.Info(logging.DestinationSecurity, "Remote job "+action+" requested",
		"owner", owner, "cluster", c.Name, "job", p.key, "batch_job_id", j.BatchJobID, "resubmit", resubmit)
	h.auditSiteJob(r.Context(), r, owner, owner, c.Name, p.key, action, "", map[string]any{
		"BatchJobId": j.BatchJobID, "Resubmit": resubmit,
	})
	done := func(j *siteJobRow) bool {
		switch {
		case j.Error != "":
			return true
		case action == "hold":
			return j.State == siteagent.JobHeld
		case resubmit:
			return notSubmitting(j)
		}
		return j.State != siteagent.JobHeld
	}
	j, err = h.waitForSiteJob(ctx, w, j.ID, wait, done)
	if err != nil || j == nil {
		return
	}
	status := http.StatusOK
	if !done(j) {
		status = http.StatusAccepted
	}
	h.writeJSON(w, status, j.view())
}

// handleSiteJobsStatus serves POST /api/v1/clusters/jobs/status.
func (h *Handler) handleSiteJobsStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	var req siteagent.JobsStatusRequest
	setBodyLimit(w, r, 256<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "Could not read the request body: "+err.Error())
		return
	}
	if len(req.IDs) > siteagent.MaxBulkStatus {
		h.writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
			"%d job ids in one call; at most %d", len(req.IDs), siteagent.MaxBulkStatus))
		return
	}
	resp := siteagent.JobsStatusResponse{Jobs: []siteagent.JobView{}}
	var refs []jobRef
	for _, id := range req.IDs {
		cluster, key, ok := siteagent.ParseJobID(id)
		if !ok {
			resp.Missing = append(resp.Missing, id)
			continue
		}
		refs = append(refs, jobRef{cluster, key})
	}
	rows, err := h.siteAgents().jobsByRef(ctx, owner, refs)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading remote jobs failed", "owner", owner, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the jobs")
		return
	}
	h.noteGAHPSaw(ctx, rows...)
	found := map[jobRef]bool{}
	for _, j := range rows {
		found[jobRef{j.Cluster, j.Key}] = true
		resp.Jobs = append(resp.Jobs, j.view())
	}
	for _, ref := range refs {
		if !found[ref] {
			resp.Missing = append(resp.Missing, siteagent.JobID(ref.cluster, ref.key))
		}
	}
	h.writeJSON(w, http.StatusOK, resp)
}

// handleSiteTransfersWanted serves POST /api/v1/clusters/transfers/wanted:
// the GAHP's long-poll for inputs that agents are waiting for.
func (h *Handler) handleSiteTransfersWanted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	var req siteagent.WantedRequest
	setBodyLimit(w, r, 16<<10)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		h.writeError(w, http.StatusBadRequest, "Could not read the request body: "+err.Error())
		return
	}
	wait := time.Duration(min(max(req.WaitSeconds, 0), siteagent.MaxWaitSeconds)) * time.Second
	woken, stop, err := h.siteRelay.waitWanted(owner)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		h.writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
			"You already have %d requests waiting for wanted inputs", siteWantedPolls))
		return
	}
	defer stop()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 15*time.Second))
	deadline := time.Now().Add(wait)
	for {
		if list := h.siteRelay.wantedFor(owner, time.Now()); len(list) > 0 || !time.Now().Before(deadline) {
			if list == nil {
				list = []siteagent.WantedInput{}
			}
			h.writeJSON(w, http.StatusOK, siteagent.WantedResponse{Transfers: list})
			return
		}
		// Woken for a new input; otherwise looked at again when an
		// offered one could be offered again.
		timer := time.NewTimer(min(time.Until(deadline), siteRelayReoffer))
		select {
		case <-woken:
			timer.Stop()
			stop()
			if woken, stop, err = h.siteRelay.waitWanted(owner); err != nil {
				h.writeJSON(w, http.StatusOK, siteagent.WantedResponse{Transfers: h.siteRelay.wantedFor(owner, time.Now())})
				return
			}
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// writeRelayErr answers a receiver whose transfer failed before a byte
// of the file went out.
func (h *Handler) writeRelayErr(w http.ResponseWriter, err error, who string) {
	switch {
	case errors.Is(err, errRelayPeerTimeout):
		w.Header().Set("Retry-After", "5")
		h.writeError(w, http.StatusGatewayTimeout, fmt.Sprintf(
			"The %s did not start sending within %s; ask again", who, h.siteAgent.TransferPeerWait))
	case errors.Is(err, context.Canceled):
	default:
		h.writeError(w, http.StatusBadGateway, "The transfer failed: "+err.Error()+"; ask again")
	}
}

// openRelay registers a receiver's transfer, answering 429 when the
// limits are full.
func (h *Handler) openRelay(w http.ResponseWriter, t *siteTransfer) bool {
	t.expires = time.Now().Add(h.siteAgent.TransferPeerWait)
	if err := h.siteRelay.open(t, h.siteAgent.MaxTransfersPerUser, h.siteAgent.MaxTransfers); err != nil {
		w.Header().Set("Retry-After", "10")
		h.writeError(w, http.StatusTooManyRequests, "Too many file transfers are under way; ask again shortly")
		return false
	}
	return true
}

// handleSiteJobInput serves PUT .../inputs/<n>?transfer=: the GAHP
// sends an input an agent is waiting for.
func (h *Handler) handleSiteJobInput(w http.ResponseWriter, r *http.Request, p siteJobPath) {
	if r.Method != http.MethodPut {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	n, err := strconv.Atoi(p.rest[1])
	if err != nil || n < 0 {
		h.writeError(w, http.StatusNotFound, "Not an input number")
		return
	}
	_, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	t, err := h.siteRelay.find(r.URL.Query().Get("transfer"), func(t *siteTransfer) bool {
		return t.input && t.owner == owner && t.cluster == p.cluster && t.key == p.key && t.n == n
	})
	if err != nil {
		h.writeError(w, http.StatusNotFound, "No agent is waiting for this input now. Send inputs when "+
			siteagent.PathTransfersWanted+" lists them, naming the transfer it gives.")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != t.size {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("The input is listed as %d bytes, and this request carries %d",
			t.size, r.ContentLength))
		return
	}
	setBodyLimit(w, r, t.size+1)
	if err := h.siteRelay.send(w, r, t); err != nil {
		h.writeSenderErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeSenderErr answers a sender whose transfer failed.
func (h *Handler) writeSenderErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errRelayNoTransfer):
		h.writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errRelayTaken):
		h.writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, context.Canceled):
	default:
		h.writeError(w, http.StatusBadGateway, "The transfer failed: "+err.Error())
	}
}

// handleSiteJobOutput serves GET .../outputs/<n>: the owner reads an
// output of a finished job, which the agent is asked to send.
func (h *Handler) handleSiteJobOutput(w http.ResponseWriter, r *http.Request, p siteJobPath) {
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	n, err := strconv.Atoi(p.rest[1])
	if err != nil || n < 0 {
		h.writeError(w, http.StatusNotFound, "Not an output number")
		return
	}
	ctx, owner, c, ok := h.siteJobOwner(w, r, p.cluster)
	if !ok {
		return
	}
	j, ok := h.siteJobOf(ctx, w, owner, p)
	if !ok {
		return
	}
	if j.State != siteagent.JobFinished && j.State != siteagent.JobCompleted {
		h.writeError(w, http.StatusConflict, "The job has not finished, or its directory was cleaned up (it is "+j.State+")")
		return
	}
	if n >= len(j.Outputs) {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("The job has %d outputs", len(j.Outputs)))
		return
	}
	o := j.Outputs[n]
	// A job whose pod moves its files sends its outputs from the pod,
	// which learns of this one through its long-poll; otherwise the
	// agent is given a task.
	pod, err := h.siteAgents().podOf(ctx, j.ID)
	if err != nil {
		h.writeSiteJobErr(w, "Reading the job", err)
		return
	}
	t := &siteTransfer{owner: owner, clusterID: c.ID, cluster: c.Name, jobID: j.ID, key: j.Key, n: n,
		name: o.Name, size: o.Size, sha256: o.SHA256, pod: pod != nil && pod.Generation == j.Generation}
	if !h.openRelay(w, t) {
		return
	}
	defer h.siteRelay.close(t)
	taskID, sender := "", "job's pod"
	if !t.pod {
		taskID, err = h.siteAgents().queueSendOutput(ctx, j, siteagent.JobSendOutputTask{
			Key: j.Key, Transfer: t.id, Output: siteagent.OutputFile{N: n, Name: o.Name, Size: o.Size, SHA256: o.SHA256},
		}, h.siteAgent.MaxPendingTasks, time.Now())
		if err != nil {
			h.writeSiteJobErr(w, "Asking the agent for the output", err)
			return
		}
		h.siteAgentWake.wake(c.ID)
		sender = "cluster's agent"
	}
	wrote, err := h.siteRelay.receive(ctx, w, t)
	if err != nil {
		if !wrote {
			if errors.Is(err, errRelayPeerTimeout) && taskID != "" {
				_ = h.siteAgents().failPendingTask(context.WithoutCancel(ctx), taskID,
					"the owner stopped waiting for the output", time.Now())
			}
			h.writeRelayErr(w, err, sender)
		}
		return
	}
	if j, err := h.siteAgents().markOutputFetched(context.WithoutCancel(ctx), j.ID, n, time.Now()); err == nil && j != nil {
		h.siteJobWake.wake(j.ID)
	}
}

// handleSiteAgentJobs serves GET /api/v1/agent/jobs: the agent's
// cluster's jobs whose batch jobs it tracks.
func (h *Handler) handleSiteAgentJobs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	after := r.URL.Query().Get("after")
	if after != "" && !siteagent.ValidJobKey(after) {
		h.writeError(w, http.StatusBadRequest, "after must be a job key")
		return
	}
	rows, err := h.siteAgents().agentJobs(r.Context(), c.ID, after, siteAgentJobsPage)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Listing a cluster's jobs failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not list the jobs")
		return
	}
	out := siteagent.AgentJobList{Jobs: make([]siteagent.AgentJob, 0, len(rows))}
	for _, j := range rows {
		out.Jobs = append(out.Jobs, j.agentView())
	}
	if len(rows) == siteAgentJobsPage {
		out.Next = rows[len(rows)-1].Key
	}
	h.writeJSON(w, http.StatusOK, out)
}

// handleSiteAgentJobsStatus serves POST /api/v1/agent/jobs/status: the
// agent's report of its jobs' changes.
func (h *Handler) handleSiteAgentJobsStatus(w http.ResponseWriter, r *http.Request) {
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	var rep siteagent.JobStatusReport
	if !h.readSiteAgentJSON(w, r, siteAgentReportMax, &rep) {
		return
	}
	if len(rep.Jobs) > siteagent.MaxBulkStatus {
		h.writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf(
			"%d updates in one report; at most %d", len(rep.Jobs), siteagent.MaxBulkStatus))
		return
	}
	if !h.siteAgentHoldsLease(w, r, c, rep.SessionID) {
		return
	}
	accepted, forget, waiting, changed, err := h.siteAgents().applyReport(r.Context(), c.ID, rep.Jobs, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Recording a job status report failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not record the report")
		return
	}
	for _, id := range changed {
		h.siteJobWake.wake(id)
	}
	h.writeJSON(w, http.StatusOK, siteagent.JobStatusReportResponse{Accepted: accepted, Forget: forget, Waiting: waiting})
}

// siteAgentHoldsLease answers 409 unless session holds the cluster's
// lease.
func (h *Handler) siteAgentHoldsLease(w http.ResponseWriter, r *http.Request, c *siteClusterRow, session string) bool {
	held, err := h.siteAgents().holdsLease(r.Context(), c.ID, session, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Checking an agent's lease failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not check the session")
		return false
	}
	if !held {
		h.writeSessionNotHeld(w)
		return false
	}
	return true
}

// writeSessionNotHeld refuses a caller whose session does not hold the
// cluster's lease, with the code agents tell a lapsed lease by.
func (h *Handler) writeSessionNotHeld(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(ErrorResponse{
		Error:   siteagent.ErrorSessionNotHeld,
		Message: siteagent.SessionNotHeldMessage,
		Code:    http.StatusConflict,
	})
}

// handleSiteAgentJobFile serves the agent's side of the relay:
//
//	GET /api/v1/agent/jobs/<key>/inputs/<n>?session=      receive an input
//	PUT /api/v1/agent/jobs/<key>/outputs/<n>?session=&transfer=  send an output
//
// A job's pod calls these with the job's transfer token instead, and
// also lists the job's outputs and long-polls for the ones wanted
// (handleSitePodFile).
func (h *Handler) handleSiteAgentJobFile(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, siteagent.PathAgentJobs+"/")
	parts := strings.Split(rest, "/")
	if len(parts) >= 2 && siteagent.ValidJobKey(parts[0]) && isTransferToken(r) {
		h.handleSitePodFile(w, r, parts)
		return
	}
	if len(parts) != 3 || !siteagent.ValidJobKey(parts[0]) || (parts[1] != "inputs" && parts[1] != "outputs") {
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n < 0 {
		h.writeError(w, http.StatusNotFound, "Not a file number")
		return
	}
	key, input := parts[0], parts[1] == "inputs"
	if (input && r.Method != http.MethodGet) || (!input && r.Method != http.MethodPut) {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	if !h.siteAgentHoldsLease(w, r, c, r.URL.Query().Get("session")) {
		return
	}
	if input {
		h.relayInputToAgent(w, r, c, key, n)
	} else {
		h.relayOutput(w, r, func(t *siteTransfer) bool {
			return !t.pod && !t.input && t.clusterID == c.ID && t.key == key && t.n == n
		})
	}
}

// relayOutput streams an output the agent, or the job's pod, sends to
// the owner waiting for it: the transfer named, which check accepts.
func (h *Handler) relayOutput(w http.ResponseWriter, r *http.Request, check func(*siteTransfer) bool) {
	t, err := h.siteRelay.find(r.URL.Query().Get("transfer"), check)
	if err != nil {
		h.writeError(w, http.StatusNotFound, "No one is waiting for this output now")
		return
	}
	if r.ContentLength >= 0 && r.ContentLength != t.size {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("The output is listed as %d bytes, and this request carries %d",
			t.size, r.ContentLength))
		return
	}
	setBodyLimit(w, r, t.size+1)
	if err := h.siteRelay.send(w, r, t); err != nil {
		h.writeSenderErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// relayInputToAgent asks the owner's GAHP for an input the agent is
// waiting for and streams it through.
func (h *Handler) relayInputToAgent(w http.ResponseWriter, r *http.Request, c *siteClusterRow, key string, n int) {
	ctx := r.Context()
	j, err := h.siteAgents().clusterJob(ctx, c.ID, key)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a remote job failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the job")
		return
	}
	if j == nil {
		h.writeError(w, http.StatusNotFound, "This cluster has no job "+strconv.Quote(key))
		return
	}
	h.relayInput(w, r, j, n, []string{siteagent.JobCreated, siteagent.JobSubmitting})
}

// relayInput asks the owner's GAHP for an input of job j, which must be
// in one of states, and streams it through.
func (h *Handler) relayInput(w http.ResponseWriter, r *http.Request, j *siteJobRow, n int, states []string) {
	ctx := r.Context()
	if !slices.Contains(states, j.State) {
		h.writeError(w, http.StatusConflict, "The job is not being submitted (it is "+j.State+")")
		return
	}
	var d siteagent.JobDescription
	if err := json.Unmarshal([]byte(j.Description), &d); err != nil || n >= len(d.Inputs) || d.Inputs[n].URL != "" {
		h.writeError(w, http.StatusNotFound, "The job has no such input to relay")
		return
	}
	in := d.Inputs[n]
	if in.Size > h.siteAgent.MaxInputBytes {
		h.writeError(w, http.StatusRequestEntityTooLarge, "The input is over this server's per-file limit")
		return
	}
	t := &siteTransfer{owner: j.Owner, clusterID: j.ClusterID, cluster: j.Cluster, jobID: j.ID, key: j.Key, n: n, input: true,
		name: in.Name, size: in.Size, sha256: in.SHA256}
	if !h.openRelay(w, t) {
		return
	}
	defer h.siteRelay.close(t)
	wrote, err := h.siteRelay.receive(ctx, w, t)
	if err != nil && !wrote {
		h.writeRelayErr(w, err, "access point")
	}
}

// auditSiteJob records an action on a remote job: one its owner asked for
// (actor is the owner), or one this server took (actor empty, with a
// reason).
func (h *Handler) auditSiteJob(ctx context.Context, r *http.Request, actor, owner, cluster, job, action, reason string, details map[string]any) {
	e := h.appEvent(r, audit.AppSiteAgentJob, actor, audit.OutcomeSuccess)
	e.Reason = reason
	e.Target = owner
	e.Subject = cluster + "/" + job
	d := map[string]any{"Action": action}
	for k, v := range details {
		d[k] = v
	}
	e.Details = d
	h.recordApp(ctx, e)
}
