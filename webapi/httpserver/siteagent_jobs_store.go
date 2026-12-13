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

// The site_jobs table: remote jobs and the moves between their states
// (design_notes/SITE_AGENT.md, "Remote job states"). Each move happens
// in one transaction with the task it queues, so a job is never in a
// state whose task was lost.
//
// As for clusters, a user's request reaches only rows with its owner,
// and an agent's only rows of its cluster.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Task leases and attempts per job task kind. A submit fetches inputs
// and may wait out a pause of Slurm, so it gets the longest.
var siteJobTaskSettings = map[string]struct {
	lease    time.Duration
	attempts int
}{
	siteagent.TaskJobSubmit:     {30 * time.Minute, 3},
	siteagent.TaskJobCancel:     {5 * time.Minute, 5},
	siteagent.TaskJobHold:       {5 * time.Minute, 5},
	siteagent.TaskJobRelease:    {5 * time.Minute, 5},
	siteagent.TaskJobSendOutput: {10 * time.Minute, 1},
	siteagent.TaskJobCleanup:    {5 * time.Minute, 5},
}

// siteJobDone are the states a job no longer counts against its
// owner's active-job limit in; every other state may still hold work
// or files on the cluster.
var siteJobDone = []string{siteagent.JobCompleted, siteagent.JobCancelled, siteagent.JobRemoved,
	siteagent.JobCleaning, siteagent.JobCleaned}

// siteJobAgentStates are the states whose batch job the agent tracks.
var siteJobAgentStates = []string{siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning,
	siteagent.JobHeld, siteagent.JobCancelRequested}

// Hold kinds.
const (
	siteHoldBatch = "batch" // held in the batch system; released there
	siteHoldEnded = "ended" // the batch job ended; releasing submits again
	// siteHoldAway is held because the cluster's agent was away too
	// long (HTTP_API_SITE_AGENT_HOLD_AFTER). HeldFrom is the state to go
	// back to, when the job is released or the agent returns.
	siteHoldAway = "away"
)

// siteJobAwayStates are the states a job is held from when its agent
// is away: it waits on the agent in each. A job already held stays as
// it is, and one whose cancel is queued goes on being cancelled.
var siteJobAwayStates = []string{siteagent.JobCreated, siteagent.JobSubmitting, siteagent.JobQueued,
	siteagent.JobRunning, siteagent.JobFinished}

var (
	errSiteJobConflict = errors.New("a job with this key exists with another description")
	errSiteJobLimit    = errors.New("too many active remote jobs")
	// errSiteJobGone is a job found when its credential was decided and
	// gone when it was to be created: asked again, it is decided anew.
	errSiteJobGone  = errors.New("the job was removed while it was being created again")
	errSiteJobState = errors.New("the job is not in a state that allows this")
)

// siteJobRow is one remote job as stored.
type siteJobRow struct {
	ID          int64
	ClusterID   int64
	Cluster     string
	Owner       string
	Key         string
	State       string
	HoldKind    string
	HeldFrom    string
	Generation  int
	Description string
	Digest      string
	BatchJobID  string
	Ad          siteagent.StatusAd
	Outputs     []siteagent.OutputFile
	Error       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	ReportedAt  *time.Time
}

const siteJobColumns = `j.id, j.cluster_id, c.name, j.owner, j.job_key, j.state, j.hold_kind, j.held_from, j.generation,
	j.description, j.description_digest, j.batch_job_id, j.ad, j.outputs, j.error,
	j.created_at, j.updated_at, j.reported_at`

const siteJobFrom = ` FROM site_jobs j JOIN site_clusters c ON c.id = j.cluster_id `

func scanSiteJob(s rowScanner) (*siteJobRow, error) {
	var (
		j        siteJobRow
		ad, outs string
		reported sql.NullTime
	)
	if err := s.Scan(&j.ID, &j.ClusterID, &j.Cluster, &j.Owner, &j.Key, &j.State, &j.HoldKind, &j.HeldFrom, &j.Generation,
		&j.Description, &j.Digest, &j.BatchJobID, &ad, &outs, &j.Error,
		&j.CreatedAt, &j.UpdatedAt, &reported); err != nil {
		return nil, err
	}
	if ad != "" {
		_ = json.Unmarshal([]byte(ad), &j.Ad)
	}
	if outs != "" {
		_ = json.Unmarshal([]byte(outs), &j.Outputs)
	}
	j.ReportedAt = nullTimePtr(reported)
	j.CreatedAt, j.UpdatedAt = j.CreatedAt.UTC(), j.UpdatedAt.UTC()
	return &j, nil
}

// jobStatusFor is the JobStatus a state reports. A job being cleaned up
// keeps the status it ended with.
func jobStatusFor(state string, stored int) int {
	switch state {
	case siteagent.JobCreated, siteagent.JobSubmitting, siteagent.JobQueued:
		return siteagent.StatusIdle
	case siteagent.JobRunning, siteagent.JobFinished:
		// A finished job's outputs are not in place until they are
		// fetched; only then is it complete.
		return siteagent.StatusRunning
	case siteagent.JobHeld, siteagent.JobRefused:
		return siteagent.StatusHeld
	case siteagent.JobCompleted:
		return siteagent.StatusCompleted
	case siteagent.JobCancelRequested, siteagent.JobCancelled, siteagent.JobRemoved:
		return siteagent.StatusRemoved
	}
	if stored != 0 {
		return stored
	}
	return siteagent.StatusRemoved
}

// view is the owner's view of the job.
func (j *siteJobRow) view() siteagent.JobView {
	ad := j.Ad
	ad.JobStatus = jobStatusFor(j.State, j.Ad.JobStatus)
	ad.BatchJobID = j.BatchJobID
	if ad.JobStatus != siteagent.StatusHeld {
		ad.HoldReason, ad.HoldReasonCode, ad.HoldReasonSubCode = "", 0, 0
	}
	return siteagent.JobView{
		ID:         siteagent.JobID(j.Cluster, j.Key),
		Cluster:    j.Cluster,
		Key:        j.Key,
		State:      j.State,
		CreatedAt:  j.CreatedAt,
		UpdatedAt:  j.UpdatedAt,
		ReportedAt: j.ReportedAt,
		Error:      j.Error,
		Ad:         ad,
		Outputs:    j.Outputs,
	}
}

// agentView is the job as an agent resuming its tracking needs it.
func (j *siteJobRow) agentView() siteagent.AgentJob {
	out := siteagent.AgentJob{
		Key: j.Key, State: j.State, BatchJobID: j.BatchJobID, Generation: j.Generation,
		CancelRequested: j.State == siteagent.JobCancelRequested,
	}
	var d siteagent.JobDescription
	if json.Unmarshal([]byte(j.Description), &d) == nil {
		for _, in := range d.Inputs {
			out.Inputs = append(out.Inputs, in.Name)
		}
		out.Outputs = d.Outputs
		out.WalltimeMinutes = d.Batch.WalltimeMinutes
		out.MemoryMB = d.Batch.MemoryMB
		if d.Credential != nil {
			out.Credential = d.Credential.Name
		}
	}
	return out
}

func marshalString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// insertTaskTx queues a task inside tx, refusing past maxPending
// unfinished tasks for the cluster. jobID is 0 for a task of no job.
func insertTaskTx(ctx context.Context, tx *sql.Tx, clusterID, jobID int64, kind string, payload []byte,
	lease time.Duration, maxAttempts, maxPending int, now time.Time) (string, error) {
	id, err := newSiteTaskID()
	if err != nil {
		return "", err
	}
	var waiting int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM site_agent_tasks WHERE cluster_id = ? AND state IN ('pending', 'leased')`,
		clusterID).Scan(&waiting); err != nil {
		return "", err
	}
	if maxPending > 0 && waiting >= maxPending {
		return "", errSiteTaskQueueFull
	}
	var job any
	if jobID != 0 {
		job = jobID
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO site_agent_tasks (id, cluster_id, kind, payload, state, max_attempts, lease_seconds, created_at, job_id)
		 VALUES (?, ?, ?, ?, 'pending', ?, ?, ?, ?)`,
		id, clusterID, kind, string(payload), maxAttempts, int(lease.Seconds()), dbTime(now), job)
	return id, err
}

// queueJobTask queues a job task with its kind's lease and attempts.
func queueJobTask(ctx context.Context, tx *sql.Tx, j *siteJobRow, kind string, payload any, maxPending int, now time.Time) (string, error) {
	set := siteJobTaskSettings[kind]
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return insertTaskTx(ctx, tx, j.ClusterID, j.ID, kind, raw, set.lease, set.attempts, maxPending, now)
}

// jobTx runs fn on job id inside a transaction, with the row as it is
// in that transaction, and writes the row back when fn says it changed.
func (s *siteAgentStore) jobTx(ctx context.Context, id int64, now time.Time,
	fn func(tx *sql.Tx, j *siteJobRow) (changed bool, err error)) (*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	j, err := scanSiteJob(tx.QueryRowContext(ctx, `SELECT `+siteJobColumns+siteJobFrom+`WHERE j.id = ?`, id))
	if err != nil {
		return nil, err
	}
	changed, err := fn(tx, j)
	if err != nil {
		return nil, err
	}
	if changed {
		j.UpdatedAt = dbTime(now)
		if err := saveJobTx(ctx, tx, j); err != nil {
			return nil, err
		}
	}
	return j, tx.Commit()
}

func saveJobTx(ctx context.Context, tx *sql.Tx, j *siteJobRow) error {
	outs := ""
	if j.Outputs != nil {
		outs = marshalString(j.Outputs)
	}
	var reported any
	if j.ReportedAt != nil {
		reported = dbTime(*j.ReportedAt)
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE site_jobs SET state = ?, hold_kind = ?, held_from = ?, generation = ?, batch_job_id = ?, ad = ?, outputs = ?,
		        error = ?, updated_at = ?, reported_at = ?
		  WHERE id = ?`,
		j.State, j.HoldKind, j.HeldFrom, j.Generation, j.BatchJobID, marshalString(j.Ad), outs,
		j.Error, dbTime(j.UpdatedAt), reported, j.ID)
	if err != nil || !slices.Contains(siteJobDone, j.State) {
		return err
	}
	// A job done for good has no use for its transfer tokens.
	_, err = tx.ExecContext(ctx, `DELETE FROM site_job_transfer_tokens WHERE site_job_id = ?`, j.ID)
	return err
}

// siteJobCreate is a job to create: its description, its credential's
// grant (nil for none), and whether the job was found to exist when the
// credential would have been decided, so was not.
type siteJobCreate struct {
	desc     *siteagent.JobDescription
	grant    *siteJobGrant
	existing bool
}

// createJob creates job key on cluster c, with in.grant its credential
// when not nil, and queues its submit, or returns the job already there
// when its description is the same (created false). A different
// description is errSiteJobConflict.
func (s *siteAgentStore) createJob(ctx context.Context, c *siteClusterRow, key string, in *siteJobCreate,
	maxActive, maxPending int, now time.Time) (*siteJobRow, bool, error) {
	if err := s.ok(); err != nil {
		return nil, false, err
	}
	desc, grant := in.desc, in.grant
	digest := desc.Digest()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := scanSiteJob(tx.QueryRowContext(ctx,
		`SELECT `+siteJobColumns+siteJobFrom+`WHERE j.cluster_id = ? AND j.job_key = ?`, c.ID, key))
	switch {
	case err == nil:
		if existing.Digest != digest {
			return existing, false, errSiteJobConflict
		}
		return existing, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return nil, false, err
	case in.existing:
		return nil, false, errSiteJobGone
	}
	var active int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM site_jobs WHERE owner = ? AND state NOT IN (?, ?, ?, ?, ?)`,
		c.Owner, siteJobDone[0], siteJobDone[1], siteJobDone[2], siteJobDone[3], siteJobDone[4]).Scan(&active); err != nil {
		return nil, false, err
	}
	if active >= maxActive {
		return nil, false, errSiteJobLimit
	}
	if grant == nil && desc.Credential != nil {
		if !desc.Credential.Optional {
			return nil, false, errors.New("a job's credential was neither granted nor optional")
		}
		// An optional credential refused: the job is kept, and given to
		// the agent, without it. Its digest stays the description's, so
		// the GAHP asking again finds it.
		d := *desc
		d.Credential = nil
		desc = &d
	}
	res, err := tx.ExecContext(ctx,
		`INSERT INTO site_jobs (cluster_id, owner, job_key, state, generation, description, description_digest, ad,
		                        created_at, updated_at)
		 VALUES (?, ?, ?, ?, 1, ?, ?, '', ?, ?)`,
		c.ID, c.Owner, key, siteagent.JobCreated, marshalString(desc), digest, dbTime(now), dbTime(now))
	if err != nil {
		return nil, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, false, err
	}
	if grant != nil {
		if err := insertJobGrantTx(ctx, tx, id, grant, now); err != nil {
			return nil, false, err
		}
	}
	j := &siteJobRow{ID: id, ClusterID: c.ID, Cluster: c.Name, Owner: c.Owner, Key: key, State: siteagent.JobCreated,
		Generation: 1, Description: marshalString(desc), Digest: digest, CreatedAt: dbTime(now), UpdatedAt: dbTime(now)}
	if _, err := queueJobTask(ctx, tx, j, siteagent.TaskJobSubmit,
		siteagent.JobSubmitTask{Key: key, Generation: 1, Description: *desc}, maxPending, now); err != nil {
		return nil, false, err
	}
	return j, true, tx.Commit()
}

// getJob returns owner's job key on the cluster named cluster, or nil.
func (s *siteAgentStore) getJob(ctx context.Context, owner, cluster, key string) (*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	j, err := scanSiteJob(s.db.QueryRowContext(ctx,
		`SELECT `+siteJobColumns+siteJobFrom+`WHERE j.owner = ? AND c.owner = ? AND c.name = ? AND j.job_key = ?`,
		owner, owner, cluster, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

// clusterJob returns the job key of the agent's cluster, or nil.
func (s *siteAgentStore) clusterJob(ctx context.Context, clusterID int64, key string) (*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	j, err := scanSiteJob(s.db.QueryRowContext(ctx,
		`SELECT `+siteJobColumns+siteJobFrom+`WHERE j.cluster_id = ? AND j.job_key = ?`, clusterID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

// jobRef names a job by cluster and key.
type jobRef struct{ cluster, key string }

// jobsByRef returns those of owner's jobs that refs name.
func (s *siteAgentStore) jobsByRef(ctx context.Context, owner string, refs []jobRef) ([]*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	var out []*siteJobRow
	for chunk := range slices.Chunk(refs, 400) {
		args := []any{owner, owner}
		marks := make([]string, len(chunk))
		for i, r := range chunk {
			marks[i] = "(?, ?)"
			args = append(args, r.cluster, r.key)
		}
		//nolint:gosec // G202: the concatenated text is "(?, ?)" placeholders, one per id
		rows, err := s.db.QueryContext(ctx, `SELECT `+siteJobColumns+siteJobFrom+
			`WHERE j.owner = ? AND c.owner = ? AND (c.name, j.job_key) IN (VALUES `+strings.Join(marks, ",")+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			j, err := scanSiteJob(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			out = append(out, j)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// agentJobs returns a page of the cluster's jobs whose batch jobs the
// agent tracks, by key after after.
func (s *siteAgentStore) agentJobs(ctx context.Context, clusterID int64, after string, limit int) ([]*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	args := []any{clusterID, after}
	for _, st := range siteJobAgentStates {
		args = append(args, st)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, `SELECT `+siteJobColumns+siteJobFrom+
		`WHERE j.cluster_id = ? AND j.job_key > ? AND j.state IN (?, ?, ?, ?, ?)
		   AND NOT (j.state = 'held' AND j.hold_kind != 'batch')
		 ORDER BY j.job_key LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*siteJobRow
	for rows.Next() {
		j, err := scanSiteJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// activeJobs counts the cluster's jobs that are not done, for the
// refusal to forget a cluster that has some.
func (s *siteAgentStore) activeJobs(ctx context.Context, clusterID int64) (int, error) {
	if err := s.ok(); err != nil {
		return 0, err
	}
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM site_jobs WHERE cluster_id = ? AND state NOT IN (?, ?, ?, ?, ?)`,
		clusterID, siteJobDone[0], siteJobDone[1], siteJobDone[2], siteJobDone[3], siteJobDone[4]).Scan(&n)
	return n, err
}

// markSubmitting moves the jobs whose submit tasks were just claimed
// from created to submitting.
func (s *siteAgentStore) markSubmitting(ctx context.Context, taskIDs []string, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	for _, id := range taskIDs {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE site_jobs SET state = ?, updated_at = ?
			  WHERE state = ? AND id = (SELECT job_id FROM site_agent_tasks WHERE id = ? AND kind = ?)`,
			siteagent.JobSubmitting, dbTime(now), siteagent.JobCreated, id, siteagent.TaskJobSubmit); err != nil {
			return err
		}
	}
	return nil
}

// finishedTask is a job task that has its result: from the agent, or
// failed because its leases ran out.
type finishedTask struct {
	ID      string
	Kind    string
	JobID   int64
	Payload string
	OK      bool
	Error   string
	Data    []byte
}

// taskForResult reads what a task result needs: its kind, job and
// payload.
func (s *siteAgentStore) taskForResult(ctx context.Context, clusterID int64, taskID string) (*finishedTask, error) {
	var (
		t   finishedTask
		job sql.NullInt64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT id, kind, job_id, payload FROM site_agent_tasks WHERE id = ? AND cluster_id = ?`,
		taskID, clusterID).Scan(&t.ID, &t.Kind, &job, &t.Payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.JobID = job.Int64
	return &t, nil
}

// failExhausted fails the cluster's leased tasks whose last lease ran
// out with no attempts left, and returns the job tasks among them, so
// their jobs move on as if the agent had failed them.
func (s *siteAgentStore) failExhausted(ctx context.Context, clusterID int64, now time.Time) ([]finishedTask, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	nowUTC := dbTime(now)
	rows, err := s.db.QueryContext(ctx,
		`UPDATE site_agent_tasks
		    SET state = 'failed', finished_at = ?,
		        error = 'the agent took no result back ' || attempts || ' times'
		  WHERE cluster_id = ? AND state = 'leased' AND lease_expires <= ? AND attempts >= max_attempts
		  RETURNING id, kind, job_id, payload, error`,
		nowUTC, clusterID, nowUTC)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []finishedTask
	for rows.Next() {
		var (
			t   finishedTask
			job sql.NullInt64
		)
		if err := rows.Scan(&t.ID, &t.Kind, &job, &t.Payload, &t.Error); err != nil {
			return nil, err
		}
		if job.Valid {
			t.JobID = job.Int64
			out = append(out, t)
		}
	}
	return out, rows.Err()
}

// cancelPendingTask fails a task nobody has claimed yet, so an agent
// that comes back does not do what is no longer wanted. ok says it was
// still pending.
func cancelPendingTaskTx(ctx context.Context, tx *sql.Tx, jobID int64, kind, why string, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE site_agent_tasks SET state = 'failed', error = ?, finished_at = ?
		  WHERE job_id = ? AND kind = ? AND state = 'pending'`,
		why, dbTime(now), jobID, kind)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// failPendingTask fails one task if nobody has claimed it yet.
func (s *siteAgentStore) failPendingTask(ctx context.Context, taskID, why string, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE site_agent_tasks SET state = 'failed', error = ?, finished_at = ? WHERE id = ? AND state = 'pending'`,
		why, dbTime(now), taskID)
	return err
}

// applyTaskOutcome moves a job along by its task's result.
func (s *siteAgentStore) applyTaskOutcome(ctx context.Context, t finishedTask, maxPending int, now time.Time) (*siteJobRow, error) {
	if t.JobID == 0 {
		return nil, nil
	}
	return s.jobTx(ctx, t.JobID, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
		switch t.Kind {
		case siteagent.TaskJobSubmit:
			return submitOutcome(t, j), nil
		case siteagent.TaskJobCancel:
			if !t.OK {
				j.Error = "Cancelling the batch job failed: " + t.Error
				return true, nil
			}
			if j.State != siteagent.JobCancelRequested {
				return false, nil
			}
			return true, startCleanupTx(ctx, tx, j, siteagent.StatusRemoved, maxPending, now)
		case siteagent.TaskJobHold:
			if !t.OK {
				j.Error = "Holding the batch job failed: " + t.Error
				return true, nil
			}
			if j.State != siteagent.JobQueued && j.State != siteagent.JobRunning {
				return false, nil
			}
			j.State, j.HoldKind, j.Error = siteagent.JobHeld, siteHoldBatch, ""
			j.Ad.HoldReason, j.Ad.HoldReasonCode, j.Ad.HoldReasonSubCode = "Held at its owner's request (scontrol hold).", 0, 0
			return true, nil
		case siteagent.TaskJobRelease:
			if !t.OK {
				j.Error = "Releasing the batch job failed: " + t.Error
				return true, nil
			}
			if j.State != siteagent.JobHeld || j.HoldKind != siteHoldBatch {
				return false, nil
			}
			j.State, j.HoldKind, j.Error = siteagent.JobQueued, "", ""
			j.Ad.HoldReason, j.Ad.HoldReasonCode, j.Ad.HoldReasonSubCode = "", 0, 0
			return true, nil
		case siteagent.TaskJobCleanup:
			if !t.OK {
				j.Error = "Removing the job's directory failed: " + t.Error
				return true, nil
			}
			if j.State != siteagent.JobCleaning {
				return false, nil
			}
			j.State, j.Error = siteagent.JobCleaned, ""
			return true, nil
		}
		return false, nil
	})
}

// submitOutcome applies a submit's result to its job, if the job is
// still waiting for that submit.
func submitOutcome(t finishedTask, j *siteJobRow) bool {
	var p siteagent.JobSubmitTask
	_ = json.Unmarshal([]byte(t.Payload), &p)
	if p.Generation != j.Generation {
		return false // an earlier submission's
	}
	var res siteagent.JobSubmitResult
	if len(t.Data) > 0 {
		_ = json.Unmarshal(t.Data, &res)
	}
	if t.OK && res.BatchJobID != "" {
		j.BatchJobID = res.BatchJobID
	}
	if j.State != siteagent.JobCreated && j.State != siteagent.JobSubmitting {
		return t.OK && res.BatchJobID != ""
	}
	if t.OK {
		j.State, j.Error = siteagent.JobQueued, ""
		j.Ad = siteagent.StatusAd{}
		return true
	}
	j.State, j.Error = siteagent.JobRefused, t.Error
	j.Ad = siteagent.StatusAd{HoldReason: "The cluster's agent could not submit the job: " + t.Error, HoldReasonCode: res.HoldReasonCode}
	return true
}

// startCleanupTx moves a job to cleaning, keeping status as the one it
// reports, and queues the removal of its directory.
func startCleanupTx(ctx context.Context, tx *sql.Tx, j *siteJobRow, status int, maxPending int, now time.Time) error {
	j.State, j.Error = siteagent.JobCleaning, ""
	j.Ad.JobStatus = status
	_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobCleanup, siteagent.JobTask{Key: j.Key}, maxPending, now)
	return err
}

// clean truncates text from an agent to n bytes.
func clean(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// applyReport records an agent's status report. It returns how many
// updates moved a job, the keys the agent should stop tracking, and
// those whose end waits for their pod's output list.
func (s *siteAgentStore) applyReport(ctx context.Context, clusterID int64, updates []siteagent.AgentJobUpdate,
	now time.Time) (accepted int, forget, waiting []string, changed []int64, err error) {
	for _, u := range updates {
		if !siteagent.ValidJobKey(u.Key) {
			continue
		}
		j, err := s.clusterJob(ctx, clusterID, u.Key)
		if err != nil {
			return accepted, forget, waiting, changed, err
		}
		if j != nil && u.OutputsLost {
			moved, err := s.applyOutputsLost(ctx, j, u, now)
			if err != nil {
				return accepted, forget, waiting, changed, err
			}
			if moved {
				accepted++
				changed = append(changed, j.ID)
			} else {
				forget = append(forget, u.Key)
			}
			continue
		}
		if j == nil || !slices.Contains(siteJobAgentStates, j.State) ||
			(j.State == siteagent.JobHeld && j.HoldKind != siteHoldBatch) {
			forget = append(forget, u.Key)
			continue
		}
		if u.Generation != j.Generation {
			continue
		}
		if u.OutputsFromPod && u.State == siteagent.BatchFinished && j.State != siteagent.JobCancelRequested {
			p, err := s.podOf(ctx, j.ID)
			if err != nil {
				return accepted, forget, waiting, changed, err
			}
			var listed bool
			if u, listed = podEnd(u, p); !listed {
				waiting = append(waiting, u.Key)
				continue
			}
		}
		moved := false
		_, err = s.jobTx(ctx, j.ID, now, func(_ *sql.Tx, j *siteJobRow) (bool, error) {
			moved = applyUpdate(j, u, now)
			return moved, nil
		})
		if err != nil {
			return accepted, forget, waiting, changed, err
		}
		if moved {
			accepted++
			changed = append(changed, j.ID)
		}
	}
	return accepted, forget, waiting, changed, nil
}

// applyOutputsLost holds a finished job whose pod, holding its outputs,
// is gone before they were all fetched, with the agent's reason. A job
// in any other state, or of another generation, is left as it is.
func (s *siteAgentStore) applyOutputsLost(ctx context.Context, j *siteJobRow, u siteagent.AgentJobUpdate, now time.Time) (bool, error) {
	if u.State != siteagent.BatchStopped || u.Generation != j.Generation {
		return false, nil
	}
	moved := false
	_, err := s.jobTx(ctx, j.ID, now, func(_ *sql.Tx, j *siteJobRow) (bool, error) {
		if j.State != siteagent.JobFinished || j.Generation != u.Generation {
			return false, nil
		}
		reason := clean(u.Ad.HoldReason, 4096)
		if reason == "" {
			reason = "The job finished, but its pod and the outputs in it are gone before they were all fetched."
		}
		j.State, j.HoldKind, j.Outputs = siteagent.JobHeld, siteHoldEnded, nil
		j.Ad.JobStatus = siteagent.StatusHeld
		j.Ad.HoldReason, j.Ad.HoldReasonCode, j.Ad.HoldReasonSubCode = reason, siteagent.HoldCodeTransferOutputError, 0
		j.ReportedAt = &now
		moved = true
		return true, nil
	})
	return moved, err
}

// applyUpdate moves a job by one agent update. A job being cancelled
// takes only the batch job's end.
func applyUpdate(j *siteJobRow, u siteagent.AgentJobUpdate, now time.Time) bool {
	if !slices.Contains(siteJobAgentStates, j.State) {
		return false
	}
	ad := u.Ad
	ad.HoldReason = clean(ad.HoldReason, 4096)
	ad.ExitReason = clean(ad.ExitReason, 4096)
	ad.WorkerNode = clean(ad.WorkerNode, 1024)
	ad.BatchJobID = ""
	if b := u.Ad.BatchJobID; j.BatchJobID == "" && b != "" && len(b) <= 64 {
		j.BatchJobID = b
	}
	cancelling := j.State == siteagent.JobCancelRequested
	next, kind := "", ""
	switch u.State {
	case siteagent.BatchQueued:
		next = siteagent.JobQueued
	case siteagent.BatchRunning:
		next = siteagent.JobRunning
	case siteagent.BatchHeld:
		next, kind = siteagent.JobHeld, siteHoldBatch
	case siteagent.BatchStopped:
		next, kind = siteagent.JobHeld, siteHoldEnded
	case siteagent.BatchFinished:
		next = siteagent.JobFinished
		outs := make([]siteagent.OutputFile, 0, len(u.Outputs))
		for i, o := range u.Outputs {
			if i >= siteagent.MaxOutputFiles || siteagent.ValidJobPath(o.Name) != nil || o.Size < 0 {
				continue
			}
			outs = append(outs, siteagent.OutputFile{N: len(outs), Name: o.Name, Size: o.Size, SHA256: clean(o.SHA256, 64)})
		}
		j.Outputs = outs
		if len(outs) == 0 {
			next = siteagent.JobCompleted
		}
	case siteagent.BatchRemoved, siteagent.BatchCancelled:
		next = siteagent.JobRemoved
	default:
		return false
	}
	if cancelling {
		// The cancel's own result finishes the job; until then it is
		// being cancelled whatever the batch system says.
		next, kind = siteagent.JobCancelRequested, ""
	}
	j.State, j.HoldKind = next, kind
	j.Ad = ad
	j.ReportedAt = &now
	return true
}

// requestCancel cancels an active job or cleans up one that has ended
// (DELETE). It returns the job as left, or nil for one already cleaned.
func (s *siteAgentStore) requestCancel(ctx context.Context, id int64, maxPending int, now time.Time) (*siteJobRow, error) {
	return s.jobTx(ctx, id, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
		switch j.State {
		case siteagent.JobCreated:
			// Not yet taken by the agent: nothing is on the cluster.
			ok, err := cancelPendingTaskTx(ctx, tx, j.ID, siteagent.TaskJobSubmit, "the job was cancelled", now)
			if err != nil {
				return false, err
			}
			if ok {
				j.State, j.Ad.JobStatus, j.Error = siteagent.JobCleaned, siteagent.StatusRemoved, ""
				return true, nil
			}
			fallthrough
		case siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning:
			return true, queueCancelTx(ctx, tx, j, maxPending, now)
		case siteagent.JobHeld:
			// A job held while its agent was away may still have a batch
			// job, or a submit that reached Slurm without saying so: the
			// agent cancels it, or finds there is none, when it returns.
			if j.HoldKind == siteHoldBatch || (j.HoldKind == siteHoldAway && j.HeldFrom != siteagent.JobFinished) {
				return true, queueCancelTx(ctx, tx, j, maxPending, now)
			}
			return true, startCleanupTx(ctx, tx, j, siteagent.StatusRemoved, maxPending, now)
		case siteagent.JobRefused:
			return true, startCleanupTx(ctx, tx, j, siteagent.StatusRemoved, maxPending, now)
		case siteagent.JobFinished, siteagent.JobCompleted:
			return true, startCleanupTx(ctx, tx, j, siteagent.StatusCompleted, maxPending, now)
		case siteagent.JobCancelled, siteagent.JobRemoved:
			return true, startCleanupTx(ctx, tx, j, siteagent.StatusRemoved, maxPending, now)
		}
		// cancel_requested and cleaning are under way; cleaned is done.
		return false, nil
	})
}

func queueCancelTx(ctx context.Context, tx *sql.Tx, j *siteJobRow, maxPending int, now time.Time) error {
	j.State, j.HoldKind, j.HeldFrom, j.Error = siteagent.JobCancelRequested, "", "", ""
	_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobCancel, siteagent.JobTask{Key: j.Key, BatchJobID: j.BatchJobID}, maxPending, now)
	return err
}

// requestHold queues a hold of a queued or running job's batch job.
func (s *siteAgentStore) requestHold(ctx context.Context, id int64, maxPending int, now time.Time) (*siteJobRow, error) {
	return s.jobTx(ctx, id, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
		if j.State == siteagent.JobHeld {
			return false, nil
		}
		if (j.State != siteagent.JobQueued && j.State != siteagent.JobRunning) || j.BatchJobID == "" {
			return false, fmt.Errorf("%w: only a queued or running job can be held, and this one is %s", errSiteJobState, j.State)
		}
		j.Error = ""
		_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobHold, siteagent.JobTask{Key: j.Key, BatchJobID: j.BatchJobID}, maxPending, now)
		return true, err
	})
}

// requestRelease releases a held or refused job: in the batch system
// when the batch job is held there, by submitting it again otherwise.
func (s *siteAgentStore) requestRelease(ctx context.Context, id int64, maxPending int, now time.Time) (*siteJobRow, error) {
	return s.jobTx(ctx, id, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
		switch {
		case j.State == siteagent.JobHeld && j.HoldKind == siteHoldAway:
			return true, restoreAwayTx(ctx, tx, j, maxPending, now)
		case j.State == siteagent.JobHeld && j.HoldKind == siteHoldBatch:
			j.Error = ""
			_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobRelease, siteagent.JobTask{Key: j.Key, BatchJobID: j.BatchJobID}, maxPending, now)
			return true, err
		case j.State == siteagent.JobHeld, j.State == siteagent.JobRefused:
			var d siteagent.JobDescription
			if err := json.Unmarshal([]byte(j.Description), &d); err != nil {
				return false, fmt.Errorf("reading the stored description: %w", err)
			}
			j.Generation++
			j.State, j.HoldKind, j.BatchJobID, j.Error = siteagent.JobCreated, "", "", ""
			j.Ad, j.Outputs, j.ReportedAt = siteagent.StatusAd{}, nil, nil
			_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobSubmit,
				siteagent.JobSubmitTask{Key: j.Key, Generation: j.Generation, Description: d}, maxPending, now)
			return true, err
		}
		return false, fmt.Errorf("%w: only a held job can be released, and this one is %s", errSiteJobState, j.State)
	})
}

// queueSendOutput queues a send_output task for a transfer.
func (s *siteAgentStore) queueSendOutput(ctx context.Context, j *siteJobRow, task siteagent.JobSendOutputTask,
	maxPending int, now time.Time) (string, error) {
	if err := s.ok(); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	id, err := queueJobTask(ctx, tx, j, siteagent.TaskJobSendOutput, task, maxPending, now)
	if err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// markOutputFetched records that output n was read through, and
// completes a finished job once every output has been.
func (s *siteAgentStore) markOutputFetched(ctx context.Context, id int64, n int, now time.Time) (*siteJobRow, error) {
	return s.jobTx(ctx, id, now, func(_ *sql.Tx, j *siteJobRow) (bool, error) {
		if n < 0 || n >= len(j.Outputs) || j.Outputs[n].Fetched {
			return false, nil
		}
		j.Outputs[n].Fetched = true
		all := true
		for _, o := range j.Outputs {
			all = all && o.Fetched
		}
		if all && j.State == siteagent.JobFinished {
			j.State = siteagent.JobCompleted
		}
		return true, nil
	})
}

// pruneJobs drops jobs cleaned up longer ago than keep.
func (s *siteAgentStore) pruneJobs(ctx context.Context, keep time.Duration, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM site_jobs WHERE state = ? AND updated_at < ?`,
		siteagent.JobCleaned, dbTime(now.Add(-keep)))
	return err
}

// jobByID returns job id, or nil.
func (s *siteAgentStore) jobByID(ctx context.Context, id int64) (*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	j, err := scanSiteJob(s.db.QueryRowContext(ctx, `SELECT `+siteJobColumns+siteJobFrom+`WHERE j.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}
