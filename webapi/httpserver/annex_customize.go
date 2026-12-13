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

// An annex's customization: job attributes on its glidein jobs, extra
// sbatch options, and execute-point configuration (annex.Customization),
// saved per (owner, cluster, annex name) in the annex_customizations
// table. A launch that brings one saves it; a launch that does not uses
// the saved one. GET and PUT /api/v1/annexes/customize read and replace
// it; a PUT also sets the job attributes on the annex's glideins that
// have not started, as the caller.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/annex"
)

const annexCustomizePath = annexPath + "/customize"

// annexJobIdle is JobStatus Idle.
const annexJobIdle = 1

// annexCustomizeMaxPerOwner is the most customizations one owner may
// have saved.
const annexCustomizeMaxPerOwner = 200

// annexCustomizeNote is what a PUT says of the nodes it does not change.
const annexCustomizeNote = "Glideins already running keep what they started with. The extra batch options and the " +
	"execute-point configuration apply to glideins launched from now on. An attribute taken out stays on queued glideins."

// AnnexCustomization is an annex's saved customization.
type AnnexCustomization struct {
	Cluster   string `json:"cluster"`
	AnnexName string `json:"annex_name"`
	// JobAttributes are ClassAd expressions by attribute name, set on
	// each glidein job as +Name = value.
	JobAttributes map[string]string `json:"job_attributes"`
	// BatchArgs are extra sbatch options, or on a cluster that runs
	// HTCondor extra submit lines, one per line (agent clusters only).
	BatchArgs string `json:"batch_args"`
	// ExecuteConfig is HTCondor configuration the glidein's execute
	// point reads after its own.
	ExecuteConfig string `json:"execute_config"`
	// UpdatedAt is when it was saved; absent when nothing is.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// AnnexCustomizeResult answers a PUT.
type AnnexCustomizeResult struct {
	AnnexCustomization
	// QueuedUpdated is how many of the annex's glideins that have not
	// started were given the job attributes.
	QueuedUpdated int      `json:"queued_updated"`
	Note          string   `json:"note"`
	Warnings      []string `json:"warnings,omitempty"`
}

// annexFieldError is a refusal of one field of a customization.
type annexFieldError struct {
	ErrorResponse
	Field string `json:"field,omitempty"`
}

func (h *Handler) writeCustomizeError(w http.ResponseWriter, err error, prefix string) {
	var ce *annex.CustomizeError
	if !errors.As(err, &ce) {
		h.writeError(w, http.StatusBadRequest, prefix+err.Error())
		return
	}
	h.writeJSON(w, http.StatusBadRequest, annexFieldError{
		ErrorResponse: ErrorResponse{Error: http.StatusText(http.StatusBadRequest), Message: prefix + ce.Msg, Code: http.StatusBadRequest},
		Field:         ce.Field,
	})
}

// annexCustomizeStore is the annex_customizations table. Every query
// filters on owner. max is the most rows one owner may have.
type annexCustomizeStore struct {
	db  *sql.DB
	max int
}

var errNoCustomizeStore = errors.New("this server has no application database, so it cannot save annex customizations")

// errTooManyCustomizations refuses a new row past the owner's limit.
var errTooManyCustomizations = fmt.Errorf("you have %d annex customizations saved, the most this server keeps; "+
	"clear one (save it empty) first", annexCustomizeMaxPerOwner)

func (h *Handler) annexCustomizations() *annexCustomizeStore {
	return &annexCustomizeStore{db: h.db, max: annexCustomizeMaxPerOwner}
}

func (s *annexCustomizeStore) ok() error {
	if s == nil || s.db == nil {
		return errNoCustomizeStore
	}
	return nil
}

// get is owner's customization of the annex, or nil when none is saved.
func (s *annexCustomizeStore) get(ctx context.Context, owner, cluster, annexName string) (*annex.Customization, *time.Time, error) {
	if err := s.ok(); err != nil {
		return nil, nil, err
	}
	var (
		attrs string
		c     annex.Customization
		at    time.Time
	)
	err := s.db.QueryRowContext(ctx, `SELECT job_attributes, batch_args, execute_config, updated_at
		FROM annex_customizations WHERE owner = ? AND cluster = ? AND annex_name = ?`, owner, cluster, annexName).
		Scan(&attrs, &c.BatchArgs, &c.ExecuteConfig, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if attrs != "" {
		if err := json.Unmarshal([]byte(attrs), &c.JobAttributes); err != nil {
			return nil, nil, fmt.Errorf("the saved job attributes: %w", err)
		}
	}
	at = at.UTC()
	return &c, &at, nil
}

// put replaces owner's customization of the annex. A new row past the
// owner's limit is refused with errTooManyCustomizations; an empty
// customization deletes the row, so clearing one frees its place.
func (s *annexCustomizeStore) put(ctx context.Context, owner, cluster, annexName string, c annex.Customization, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	if c.Empty() {
		_, err := s.db.ExecContext(ctx, `DELETE FROM annex_customizations WHERE owner = ? AND cluster = ? AND annex_name = ?`,
			owner, cluster, annexName)
		return err
	}
	attrs := c.JobAttributes
	if attrs == nil {
		attrs = map[string]string{}
	}
	raw, err := json.Marshal(attrs)
	if err != nil {
		return err
	}
	// The count and the insert are one statement, so two saves at once
	// cannot both take the last place.
	res, err := s.db.ExecContext(ctx, `INSERT INTO annex_customizations
		(owner, cluster, annex_name, job_attributes, batch_args, execute_config, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (SELECT 1 FROM annex_customizations WHERE owner = ? AND cluster = ? AND annex_name = ?)
			OR (SELECT COUNT(*) FROM annex_customizations WHERE owner = ?) < ?
		ON CONFLICT(owner, cluster, annex_name) DO UPDATE SET
			job_attributes = excluded.job_attributes, batch_args = excluded.batch_args,
			execute_config = excluded.execute_config, updated_at = excluded.updated_at`,
		owner, cluster, annexName, string(raw), c.BatchArgs, c.ExecuteConfig, dbTime(now),
		owner, cluster, annexName, owner, s.max)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return errTooManyCustomizations
	}
	return nil
}

// customizeTarget reads ?cluster= and ?annex= : a cluster id with its
// kind, and an annex name, the cluster's default for the caller when
// none is given.
func customizeTarget(r *http.Request, owner string) (kind, cluster, annexName string, refusal *annexError) {
	q := r.URL.Query()
	cluster = strings.TrimSpace(q.Get("cluster"))
	kind, name := annex.ParseClusterID(cluster)
	if (kind != annex.KindAgent && kind != annex.KindTapis && kind != annex.KindCE) || !annex.ValidClusterName(name) {
		return "", "", "", annexRefusal(http.StatusBadRequest,
			"Name the cluster by its id (cluster=agent:<name>, tapis:<name> or ce:<name>), as GET %s lists them", annexClustersPath)
	}
	annexName = strings.TrimSpace(q.Get("annex"))
	if annexName == "" {
		annexName = annex.DefaultAnnexName(name, owner)
	}
	if !annex.ValidAnnexName(annexName) {
		return "", "", "", annexRefusal(http.StatusBadRequest,
			"The annex name %q is not valid: 1 to 64 letters, digits, '.', '_' or '-'", annexName)
	}
	return kind, cluster, annexName, nil
}

// handleAnnexCustomize serves GET and PUT /api/v1/annexes/customize.
func (h *Handler) handleAnnexCustomize(w http.ResponseWriter, r *http.Request, c *annexCaller) {
	kind, cluster, annexName, refusal := customizeTarget(r, c.owner)
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	store := h.annexCustomizations()
	if store.ok() != nil {
		h.writeError(w, http.StatusServiceUnavailable, "This server has no application database, so it cannot save annex customizations")
		return
	}
	// Only a cluster the caller is offered, as GET /annexes/clusters
	// lists them.
	target, refusal := h.findAnnexTarget(c, cluster, "")
	if refusal != nil {
		h.writeError(w, refusal.status, refusal.msg)
		return
	}
	batchSystem := ""
	if target.view.Agent != nil {
		batchSystem = target.view.Agent.BatchSystem
	}
	if r.Method == http.MethodGet {
		saved, at, err := store.get(c.ctx, c.owner, cluster, annexName)
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Reading an annex customization failed", "owner", c.owner, "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not read the annex's customization")
			return
		}
		h.writeJSON(w, http.StatusOK, customizationView(cluster, annexName, saved, at))
		return
	}

	var req annex.Customization
	if !h.readAnnexJSON(w, r, &req) {
		return
	}
	checked, err := req.CheckFor(kind, batchSystem)
	if err != nil {
		h.writeCustomizeError(w, err, "")
		return
	}
	now := time.Now()
	if err := store.put(c.ctx, c.owner, cluster, annexName, checked, now); err != nil {
		if errors.Is(err, errTooManyCustomizations) {
			h.writeError(w, http.StatusConflict, "Could not save: "+err.Error())
			return
		}
		h.logger.Error(logging.DestinationHTTP, "Saving an annex customization failed", "owner", c.owner, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not save the annex's customization")
		return
	}
	at := dbTime(now)
	out := AnnexCustomizeResult{AnnexCustomization: customizationView(cluster, annexName, &checked, &at), Note: annexCustomizeNote}
	if len(checked.JobAttributes) > 0 {
		n, err := h.editQueuedGlideins(c, cluster, annexName, checked.JobAttributes)
		out.QueuedUpdated = n
		if err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Setting a customization on queued glideins failed",
				"owner", c.owner, "cluster", cluster, "annex", annexName, "error", err)
			out.Warnings = append(out.Warnings, fmt.Sprintf("Saved, but the queued glideins could not be given the job attributes: %v", err))
		}
	}
	h.logger.Info(logging.DestinationHTTP, "Annex customization saved", "owner", c.owner, "cluster", cluster,
		"annex", annexName, "attributes", len(checked.JobAttributes), "queued_updated", out.QueuedUpdated)
	h.writeJSON(w, http.StatusOK, out)
}

func customizationView(cluster, annexName string, c *annex.Customization, at *time.Time) AnnexCustomization {
	v := AnnexCustomization{Cluster: cluster, AnnexName: annexName, JobAttributes: map[string]string{}, UpdatedAt: at}
	if c != nil {
		if c.JobAttributes != nil {
			v.JobAttributes = c.JobAttributes
		}
		v.BatchArgs, v.ExecuteConfig = c.BatchArgs, c.ExecuteConfig
	}
	return v
}

// editQueuedGlideins sets attrs on the caller's glideins of the annex
// that have not started, as the caller, and says how many. It edits one
// launch (job cluster) at a time: EditJobs reads at most a query's
// default limit of jobs, and a launch has fewer (annex.MaxNodes).
func (h *Handler) editQueuedGlideins(c *annexCaller, cluster, annexName string, attrs map[string]string) (int, error) {
	constraint, err := scopeToActor(c.ctx, c.actor, fmt.Sprintf("%s =?= true && %s =?= %s && %s =?= %s && JobStatus == %d",
		annex.Marker, annex.MarkerName, classadString(annexName), annex.MarkerCluster, classadString(cluster), annexJobIdle))
	if err != nil {
		return 0, err
	}
	schedd := h.scheddFor(c.ctx)
	ads, _, err := schedd.QueryWithOptions(c.ctx, constraint, &htcondor.QueryOptions{
		Projection: []string{"ClusterId", "ProcId"}, Limit: -1,
	})
	if err != nil {
		return 0, err
	}
	var clusters []int64
	for _, ad := range ads {
		if id := adIntOf(ad, "ClusterId"); !slices.Contains(clusters, id) {
			clusters = append(clusters, id)
		}
	}
	slices.Sort(clusters)
	edited := 0
	for _, id := range clusters {
		n, err := schedd.EditJobs(c.ctx, fmt.Sprintf("(%s) && ClusterId == %d", constraint, id), attrs, &htcondor.EditJobOptions{})
		if err != nil {
			// EditJobs counts what it set before a failed commit; none
			// of that is in the queue.
			return edited, err
		}
		edited += n
	}
	return edited, nil
}

// launchCustomization is what a launch of l is customized with: the
// request's, checked, or the one saved for the annex. save says the
// request brought it, so it is to be saved once the launch succeeds.
func (h *Handler) launchCustomization(c *annexCaller, req AnnexLaunchRequest, l *annex.Launch) (custom annex.Customization, save bool, err error) {
	if req.Customize != nil {
		checked, err := req.Customize.CheckFor(l.Kind, l.BatchSystem)
		return checked, true, err
	}
	store := h.annexCustomizations()
	if store.ok() != nil {
		return annex.Customization{}, false, nil
	}
	saved, _, err := store.get(c.ctx, c.owner, l.ClusterID, l.AnnexName)
	if err != nil || saved == nil {
		return annex.Customization{}, false, err
	}
	checked, err := saved.CheckFor(l.Kind, l.BatchSystem)
	return checked, false, err
}
