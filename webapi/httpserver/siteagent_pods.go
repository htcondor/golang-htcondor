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

// Remote jobs whose pods move their own files. On a cluster that runs
// jobs as Kubernetes pods, the agent asks, by token exchange, for each
// job's transfer token (siteagent.SiteJobTransferTokenType), and the
// job's pod uses it on the job's file endpoints in place of the agent's
// token and session: its stage-in container receives the inputs, its
// stage-out container lists the outputs and sends each one someone asks
// for, through its own long-poll.
//
// A transfer token is opaque and random, stored only as its SHA-256,
// and good for one hour, for one generation of one job, on that job's
// file endpoints and nowhere else. It stops working when the job's
// generation changes or the job ends for good.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
)

const (
	// One job's transfer tokens are issued at most siteJobTransferBurst
	// at once and one per siteJobTransferEvery after; the agent renews
	// each at half its life.
	siteJobTransferEvery = 5 * time.Minute
	siteJobTransferBurst = 3
	// siteJobPodOutputsMax bounds a pod's output list.
	siteJobPodOutputsMax = 4 << 20
)

// siteJobTransferStates are the states a job's transfer token is issued
// and works in: being submitted (its pod fetching inputs), queued,
// running, and finished with outputs still to fetch.
var siteJobTransferStates = []string{siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning,
	siteagent.JobFinished}

// siteJobPodInputStates are the states a pod receives inputs in.
var siteJobPodInputStates = []string{siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning}

// sitePodRow is a job whose pod moves its files.
type sitePodRow struct {
	Generation int
	// Listing is the pod's output list for Generation; nil until it
	// sends one.
	Listing *siteagent.PodOutputs
}

func newTransferToken() (token, hash string) {
	var b [32]byte
	_, _ = rand.Read(b[:])
	token = siteagent.TransferTokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return token, transferTokenHash(token)
}

func transferTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// siteJobTransferRefusal says why generation gen of job j, on cluster
// c, gets no transfer token now; "" when it may.
func siteJobTransferRefusal(c *siteClusterRow, j *siteJobRow, gen int) string {
	switch {
	case j == nil || j.Owner != c.Owner:
		return "there is no such job on this cluster"
	case j.Generation != gen:
		return "generation " + strconv.Itoa(gen) + " is not the job's current one"
	case !slices.Contains(siteJobTransferStates, j.State):
		return "the job is " + j.State + ", not being submitted, queued, running or finished with outputs to fetch"
	}
	return ""
}

func (h *Handler) siteJobTransferLimiter() *LoginRateLimiter {
	h.siteJobTransferLimitOnce.Do(func() {
		h.siteJobTransferLimit = NewLoginRateLimiter(rate.Every(siteJobTransferEvery), siteJobTransferBurst)
		h.siteJobPodLimit = NewLoginRateLimiter(rate.Limit(siteAgentRequestRate), siteAgentRequestBurst)
	})
	return h.siteJobTransferLimit
}

func (h *Handler) siteJobPodLimiter() *LoginRateLimiter {
	h.siteJobTransferLimiter()
	return h.siteJobPodLimit
}

// issueSiteJobTransferToken answers the token exchange for job j's
// transfer token. The caller has checked the agent and its lease.
func (h *Handler) issueSiteJobTransferToken(w http.ResponseWriter, r *http.Request, c *siteClusterRow, j *siteJobRow,
	gen int, now time.Time) {
	key := ""
	if j != nil {
		key = j.Key
	}
	why := siteJobTransferRefusal(c, j, gen)
	if why == "" {
		// As for the job's credential: the access point must be asking
		// after the job.
		seen, err := h.siteAgents().gahpSeen(r.Context(), j.ID)
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Reading a remote job failed", "job", j.Key, "error", err)
			h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not read the job")
			return
		}
		if now.Sub(seen) > siteJobGAHPLease {
			why = "the access point has not asked after this job since " + seen.UTC().Format(time.RFC3339)
		}
	}
	if why != "" {
		h.logger.Info(logging.DestinationSecurity, "Refused a remote job's transfer token", "cluster", c.Name, "job", key,
			"generation", gen, "reason", why)
		h.writeOAuthError(w, http.StatusBadRequest, "invalid_grant", why)
		return
	}
	if !h.siteJobTransferLimiter().Allow(strconv.FormatInt(j.ID, 10)) {
		w.Header().Set("Retry-After", strconv.Itoa(int(siteJobTransferEvery/time.Second)))
		h.writeOAuthError(w, http.StatusTooManyRequests, "slow_down", "this job's transfer token was issued a moment ago")
		return
	}
	tok, hash := newTransferToken()
	expires := now.Add(siteagent.TransferTokenLifetime)
	if err := h.siteAgents().addTransferToken(r.Context(), j.ID, gen, hash, now, expires); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Recording a remote job's transfer token failed", "cluster", c.Name,
			"job", j.Key, "error", err)
		h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue the token")
		return
	}
	h.logger.Info(logging.DestinationSecurity, "Issued a remote job's transfer token", "cluster", c.Name, "job", j.Key,
		"generation", gen)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	h.writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      tok,
		"issued_token_type": siteagent.SiteJobTransferTokenType,
		"token_type":        "Bearer",
		"expires_in":        int64(siteagent.TransferTokenLifetime / time.Second),
	})
}

// gahpSeen is when the access point last asked after job id: its
// creation, unless it has asked since.
func (s *siteAgentStore) gahpSeen(ctx context.Context, id int64) (time.Time, error) {
	if err := s.ok(); err != nil {
		return time.Time{}, err
	}
	var seen sql.NullTime
	var created time.Time
	err := s.db.QueryRowContext(ctx, `SELECT gahp_seen_at, created_at FROM site_jobs WHERE id = ?`, id).Scan(&seen, &created)
	if err != nil {
		return time.Time{}, err
	}
	if seen.Valid && seen.Time.After(created) {
		return seen.Time, nil
	}
	return created, nil
}

// addTransferToken records a token issued for generation gen of job id,
// marks the job as one whose pod moves its files, and forgets the job's
// tokens that expired or are for another generation.
func (s *siteAgentStore) addTransferToken(ctx context.Context, id int64, gen int, hash string, now, expires time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// A new generation's pod lists its outputs anew.
	if _, err := tx.ExecContext(ctx, `INSERT INTO site_job_pods (site_job_id, generation) VALUES (?, ?)
		ON CONFLICT (site_job_id) DO UPDATE SET generation = excluded.generation, listing = NULL, listed_at = NULL
		WHERE site_job_pods.generation <> excluded.generation`, id, gen); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM site_job_transfer_tokens WHERE site_job_id = ? AND (generation <> ? OR expires_at < ?)`,
		id, gen, dbTime(now)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO site_job_transfer_tokens (token_hash, site_job_id, generation, issued_at, expires_at)
		VALUES (?, ?, ?, ?, ?)`, hash, id, gen, dbTime(now), dbTime(expires)); err != nil {
		return err
	}
	return tx.Commit()
}

// transferToken finds a transfer token by its hash: its job and
// generation, and when it expires. found is false for none.
func (s *siteAgentStore) transferToken(ctx context.Context, hash string) (jobID int64, gen int, expires time.Time, found bool, err error) {
	if err := s.ok(); err != nil {
		return 0, 0, time.Time{}, false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT site_job_id, generation, expires_at FROM site_job_transfer_tokens WHERE token_hash = ?`,
		hash).Scan(&jobID, &gen, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, time.Time{}, false, nil
	}
	return jobID, gen, expires, err == nil, err
}

// podOf returns job id's pod record, or nil when its files go through
// the agent.
func (s *siteAgentStore) podOf(ctx context.Context, id int64) (*sitePodRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	var (
		p       sitePodRow
		listing sql.NullString
		listed  sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, `SELECT generation, listing, listed_at FROM site_job_pods WHERE site_job_id = ?`, id).
		Scan(&p.Generation, &listing, &listed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if listed.Valid {
		l := &siteagent.PodOutputs{}
		if err := json.Unmarshal([]byte(listing.String), l); err != nil {
			return nil, fmt.Errorf("reading a pod's output list: %w", err)
		}
		l.Generation = p.Generation
		p.Listing = l
	}
	return &p, nil
}

// savePodOutputs records job id's pod's output list, for the generation
// it names. A list already recorded stays: the first one counts.
func (s *siteAgentStore) savePodOutputs(ctx context.Context, id int64, l siteagent.PodOutputs, now time.Time) (bool, error) {
	if err := s.ok(); err != nil {
		return false, err
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE site_job_pods SET listing = ?, listed_at = ?
		WHERE site_job_id = ? AND generation = ? AND listed_at IS NULL`, string(raw), dbTime(now), id, l.Generation)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// isTransferToken reports whether r carries a transfer token rather
// than an agent's access token.
func isTransferToken(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && strings.HasPrefix(strings.TrimSpace(tok), siteagent.TransferTokenPrefix)
}

// siteJobTransferCaller authenticates a request made with a transfer
// token on the file endpoints of job key, answering for itself when it
// fails. It returns the job the token is for.
func (h *Handler) siteJobTransferCaller(w http.ResponseWriter, r *http.Request, key string) (*siteJobRow, bool) {
	if !h.requireSiteAgents(w) {
		return nil, false
	}
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ctx := r.Context()
	store := h.siteAgents()
	id, gen, expires, found, err := store.transferToken(ctx, transferTokenHash(strings.TrimSpace(tok)))
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a transfer token failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not check the token")
		return nil, false
	}
	now := time.Now()
	if !found || !now.Before(expires) {
		h.writeOAuthError(w, http.StatusUnauthorized, "invalid_token", "The transfer token is not valid, or has expired")
		return nil, false
	}
	j, err := store.jobByID(ctx, id)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a remote job failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read the job")
		return nil, false
	}
	refuse := func(why string) (*siteJobRow, bool) {
		h.logger.Info(logging.DestinationSecurity, "Refused a request with a transfer token", "job_id", id, "path_job", key,
			"reason", why)
		h.writeError(w, http.StatusForbidden, why)
		return nil, false
	}
	switch {
	case j == nil:
		return refuse("The transfer token's job is gone")
	case j.Key != key:
		return refuse("The transfer token is for another job")
	case j.Generation != gen:
		return refuse("The transfer token is for an earlier submission of this job")
	case !slices.Contains(siteJobTransferStates, j.State):
		return refuse("The job is " + j.State + "; its transfer token no longer works")
	}
	if !h.siteJobPodLimiter().Allow(strconv.FormatInt(j.ID, 10)) {
		w.Header().Set("Retry-After", "1")
		h.writeError(w, http.StatusTooManyRequests, "Too many requests for this job")
		return nil, false
	}
	return j, true
}

// handleSitePodFile serves a job's file endpoints for its pod, which
// presents the job's transfer token: parts are the path after
// PathAgentJobs, split.
func (h *Handler) handleSitePodFile(w http.ResponseWriter, r *http.Request, parts []string) {
	key := parts[0]
	switch {
	case len(parts) == 2 && parts[1] == "outputs":
		if r.Method != http.MethodPost {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if j, ok := h.siteJobTransferCaller(w, r, key); ok {
			h.handleSitePodOutputs(w, r, j)
		}
		return
	case len(parts) == 3 && parts[1] == "outputs" && parts[2] == "wanted":
		if r.Method != http.MethodGet {
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
			return
		}
		if j, ok := h.siteJobTransferCaller(w, r, key); ok {
			h.handleSitePodWanted(w, r, j)
		}
		return
	case len(parts) != 3 || (parts[1] != "inputs" && parts[1] != "outputs"):
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	n, err := strconv.Atoi(parts[2])
	if err != nil || n < 0 {
		h.writeError(w, http.StatusNotFound, "Not a file number")
		return
	}
	input := parts[1] == "inputs"
	if (input && r.Method != http.MethodGet) || (!input && r.Method != http.MethodPut) {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	j, ok := h.siteJobTransferCaller(w, r, key)
	if !ok {
		return
	}
	if input {
		h.relayInput(w, r, j, n, siteJobPodInputStates)
		return
	}
	h.relayOutput(w, r, func(t *siteTransfer) bool {
		return t.pod && !t.input && t.jobID == j.ID && t.n == n
	})
}

// handleSitePodOutputs serves POST .../outputs: a finished job's pod
// lists its outputs. The agent's report of the job's end waits for it.
func (h *Handler) handleSitePodOutputs(w http.ResponseWriter, r *http.Request, j *siteJobRow) {
	var l siteagent.PodOutputs
	if !h.readSiteAgentJSON(w, r, siteJobPodOutputsMax, &l) {
		return
	}
	if err := l.Validate(); err != nil {
		h.writeError(w, http.StatusBadRequest, "The output list is not valid: "+err.Error())
		return
	}
	if l.Generation != j.Generation {
		h.writeError(w, http.StatusConflict, "The output list is for another submission of the job")
		return
	}
	if j.State != siteagent.JobQueued && j.State != siteagent.JobRunning && j.State != siteagent.JobFinished {
		h.writeError(w, http.StatusConflict, "The job is "+j.State+"; it takes no output list")
		return
	}
	saved, err := h.siteAgents().savePodOutputs(r.Context(), j.ID, l, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Recording a pod's output list failed", "job", j.Key, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not record the output list")
		return
	}
	if saved {
		h.logger.Info(logging.DestinationHTTP, "A pod listed its job's outputs", "cluster", j.Cluster, "job", j.Key,
			"outputs", len(l.Outputs), "missing", len(l.Missing), "unreadable", len(l.Unreadable))
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleSitePodWanted serves GET .../outputs/wanted?wait=: the pod's
// long-poll for the outputs someone waits for.
func (h *Handler) handleSitePodWanted(w http.ResponseWriter, r *http.Request, j *siteJobRow) {
	wait, err := parseSiteWait(r)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	woken, stop, err := h.siteRelay.waitPodWanted(j.ID)
	if err != nil {
		w.Header().Set("Retry-After", "5")
		h.writeError(w, http.StatusTooManyRequests, fmt.Sprintf(
			"This job already has %d requests waiting for wanted outputs", siteWantedPolls))
		return
	}
	defer func() { stop() }()
	ctx := r.Context()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 15*time.Second))
	deadline := time.Now().Add(wait)
	for {
		if list := h.siteRelay.wantedOutputsFor(j.ID, time.Now()); len(list) > 0 || !time.Now().Before(deadline) {
			if list == nil {
				list = []siteagent.WantedOutput{}
			}
			h.writeJSON(w, http.StatusOK, siteagent.WantedOutputsResponse{Outputs: list})
			return
		}
		timer := time.NewTimer(min(time.Until(deadline), siteRelayReoffer))
		select {
		case <-woken:
			timer.Stop()
			stop()
			if woken, stop, err = h.siteRelay.waitPodWanted(j.ID); err != nil {
				h.writeJSON(w, http.StatusOK, siteagent.WantedOutputsResponse{Outputs: h.siteRelay.wantedOutputsFor(j.ID, time.Now())})
				return
			}
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// podEnd turns an agent's report of a job's end, for a job whose pod
// lists its outputs, into the update to apply: with the pod's list, or
// held when the job left declared outputs missing. ok is false while
// the pod has not sent its list.
func podEnd(u siteagent.AgentJobUpdate, p *sitePodRow) (siteagent.AgentJobUpdate, bool) {
	if p == nil || p.Generation != u.Generation || p.Listing == nil {
		return u, false
	}
	u.OutputsFromPod = false
	if len(p.Listing.Missing) > 0 || len(p.Listing.Unreadable) > 0 {
		var parts []string
		if len(p.Listing.Missing) > 0 {
			parts = append(parts, "these output files are missing in its pod: "+strings.Join(p.Listing.Missing, ", "))
		}
		if len(p.Listing.Unreadable) > 0 {
			parts = append(parts, "these outputs could not be read in its pod: "+strings.Join(p.Listing.Unreadable, ", "))
		}
		u.State = siteagent.BatchStopped
		u.Ad.JobStatus = siteagent.StatusHeld
		u.Ad.HoldReason = clean("The job finished, but "+strings.Join(parts, "; and ")+".", 4096)
		u.Ad.HoldReasonCode = siteagent.HoldCodeTransferOutputError
		u.Outputs = nil
		return u, true
	}
	u.Outputs = p.Listing.Outputs
	return u, true
}
