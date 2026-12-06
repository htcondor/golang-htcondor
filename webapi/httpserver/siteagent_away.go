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

// Holding the jobs of a cluster whose agent is away
// (design_notes/SITE_AGENT.md, "Agent away"). The server keeps each
// job's last reported state, so a running job stays Running while its
// agent is gone, until the agent has been silent for
// HTTP_API_SITE_AGENT_HOLD_AFTER. Then the job is held, saying when the
// agent was last seen and how to start it again. A job submitted to
// such a cluster waits at the server as long, then is held too.
//
// The hold remembers the state the job was in. An agent that comes
// back, or a release, puts the job back there: a job that never reached
// Slurm is submitted again, with the same generation, so an agent that
// did submit it answers with the batch job it made.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
)

// awayCluster is what a hold reason says of the cluster.
type awayCluster struct {
	Name, Host, Version, UpdateError string
	LastSeen                         *time.Time
}

// awayReason is the hold reason of a job whose agent is away. The job
// waited since waited (its last change); the agent was last seen as c
// says.
func awayReason(c awayCluster, minVersion string, waited time.Time, holdAfter time.Duration) string {
	restart := " Start it again on a login node of the cluster with: htcondor-site-agent start " +
		"(or htcondor-site-agent keepalive, to have cron do it). The job continues once the agent is back."
	when := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
	switch {
	case c.UpdateError != "":
		return fmt.Sprintf("The site agent of cluster %s is version %s, older than this server requires (%s), "+
			"and cannot update itself: %s. Install the agent again on the cluster's login node, "+
			"or ask this server's administrator.", c.Name, c.Version, minVersion, c.UpdateError)
	case c.LastSeen == nil:
		return fmt.Sprintf("The site agent of cluster %s has not connected since this job was submitted at %s, "+
			"more than %s ago.", c.Name, when(waited), holdAfter) + restart
	case waited.After(*c.LastSeen):
		return fmt.Sprintf("This job waited from %s for the site agent of cluster %s, which was last seen at %s "+
			"on %s, more than %s ago.", when(waited), c.Name, when(*c.LastSeen), c.Host, holdAfter) + restart
	}
	return fmt.Sprintf("The site agent of cluster %s was last seen at %s on %s, more than %s ago.",
		c.Name, when(*c.LastSeen), c.Host, holdAfter) + restart
}

// holdAwayJobs holds every job waiting on an agent that has been away
// for holdAfter, as of now: the agent was last seen, and the job last
// changed, that long ago. An agent that renews its session but cannot
// update itself to the server's minimum version counts as away. It
// returns the jobs it held.
func (s *siteAgentStore) holdAwayJobs(ctx context.Context, holdAfter time.Duration, minVersion string,
	now time.Time) ([]*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	cutoff := dbTime(now.Add(-holdAfter))
	args := []any{cutoff, cutoff, dbTime(now)}
	marks := make([]string, len(siteJobAwayStates))
	for i, st := range siteJobAwayStates {
		marks[i] = "?"
		args = append(args, st)
	}
	//nolint:gosec // G202: the concatenated text is "?" placeholders, one per state
	rows, err := s.db.QueryContext(ctx, `SELECT j.id FROM site_jobs j JOIN site_clusters c ON c.id = j.cluster_id
		 WHERE j.updated_at <= ?
		   AND (c.agent_update_error != ''
		        OR ((c.last_seen IS NULL OR c.last_seen <= ?) AND (c.lease_expires IS NULL OR c.lease_expires <= ?)))
		   AND j.state IN (`+strings.Join(marks, ",")+`)
		 ORDER BY j.id`, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	var held []*siteJobRow
	for _, id := range ids {
		moved := false
		j, err := s.jobTx(ctx, id, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
			if !slices.Contains(siteJobAwayStates, j.State) || j.UpdatedAt.After(cutoff) {
				return false, nil
			}
			c, err := awayClusterTx(ctx, tx, j.ClusterID)
			if err != nil {
				return false, err
			}
			seen := c.LastSeen != nil && c.LastSeen.After(cutoff)
			if seen && c.UpdateError == "" {
				return false, nil // back since the query
			}
			if c.UpdateError == "" && c.leaseHeld(now) {
				return false, nil
			}
			// The job's submit waits no longer: a returning agent must not
			// run a held job. Releasing it queues the submit again.
			if _, err := tx.ExecContext(ctx,
				`UPDATE site_agent_tasks SET state = 'failed', error = 'the job was held: its agent was away', finished_at = ?,
				        lease_expires = NULL
				  WHERE job_id = ? AND kind = ? AND state IN ('pending', 'leased')`,
				dbTime(now), j.ID, siteagent.TaskJobSubmit); err != nil {
				return false, err
			}
			j.HeldFrom, j.State, j.HoldKind, j.Error = j.State, siteagent.JobHeld, siteHoldAway, ""
			j.Ad.HoldReason = awayReason(c.awayCluster, minVersion, j.UpdatedAt, holdAfter)
			j.Ad.HoldReasonCode, j.Ad.HoldReasonSubCode = siteagent.HoldCodeAgentAway, 0
			moved = true
			return true, nil
		})
		if err != nil {
			return held, err
		}
		if moved {
			held = append(held, j)
		}
	}
	return held, nil
}

// awayRow is a cluster as the away checks read it.
type awayRow struct {
	awayCluster
	LeaseExpires *time.Time
}

func (c awayRow) leaseHeld(now time.Time) bool {
	return c.LeaseExpires != nil && now.Before(*c.LeaseExpires)
}

func awayClusterTx(ctx context.Context, tx *sql.Tx, clusterID int64) (awayRow, error) {
	var (
		c               awayRow
		lastSeen, lease sql.NullTime
	)
	err := tx.QueryRowContext(ctx,
		`SELECT name, agent_host, agent_version, agent_update_error, last_seen, lease_expires FROM site_clusters WHERE id = ?`,
		clusterID).Scan(&c.Name, &c.Host, &c.Version, &c.UpdateError, &lastSeen, &lease)
	c.LastSeen, c.LeaseExpires = nullTimePtr(lastSeen), nullTimePtr(lease)
	return c, err
}

// restoreAwayTx puts a job held while its agent was away back as it
// was. One that has no batch job may never have reached Slurm: its
// submit is queued again with the same generation, which an agent that
// did submit it answers with the batch job it recorded.
func restoreAwayTx(ctx context.Context, tx *sql.Tx, j *siteJobRow, maxPending int, now time.Time) error {
	from := j.HeldFrom
	j.HeldFrom, j.HoldKind, j.Error = "", "", ""
	j.Ad.HoldReason, j.Ad.HoldReasonCode, j.Ad.HoldReasonSubCode = "", 0, 0
	if j.BatchJobID == "" && from != siteagent.JobFinished {
		var d siteagent.JobDescription
		if err := json.Unmarshal([]byte(j.Description), &d); err != nil {
			return fmt.Errorf("reading the stored description: %w", err)
		}
		j.State = siteagent.JobCreated
		_, err := queueJobTask(ctx, tx, j, siteagent.TaskJobSubmit,
			siteagent.JobSubmitTask{Key: j.Key, Generation: j.Generation, Description: d}, maxPending, now)
		return err
	}
	if !slices.Contains(siteJobAwayStates, from) {
		from = siteagent.JobQueued
	}
	j.State = from
	return nil
}

// liftAwayHolds puts back the cluster's jobs held while its agent was
// away, now that it is back. It returns the jobs it moved.
func (s *siteAgentStore) liftAwayHolds(ctx context.Context, clusterID int64, maxPending int, now time.Time) ([]*siteJobRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM site_jobs WHERE cluster_id = ? AND state = ? AND hold_kind = ? ORDER BY id`,
		clusterID, siteagent.JobHeld, siteHoldAway)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	var out []*siteJobRow
	for _, id := range ids {
		j, err := s.jobTx(ctx, id, now, func(tx *sql.Tx, j *siteJobRow) (bool, error) {
			if j.State != siteagent.JobHeld || j.HoldKind != siteHoldAway {
				return false, nil
			}
			return true, restoreAwayTx(ctx, tx, j, maxPending, now)
		})
		if err != nil {
			return out, err
		}
		out = append(out, j)
	}
	return out, nil
}

// holdAwaySiteJobs is one sweep: it holds the jobs of agents away too
// long, and wakes whatever waits on them.
func (h *Handler) holdAwaySiteJobs(ctx context.Context, now time.Time) {
	held, err := h.siteAgents().holdAwayJobs(ctx, h.siteAgent.HoldAfter, h.siteAgent.MinVersion, now)
	if err != nil && ctx.Err() == nil {
		h.logger.Warn(logging.DestinationHTTP, "Holding the jobs of site agents that are away failed", "error", err)
	}
	for _, j := range held {
		h.siteJobWake.wake(j.ID)
		h.logger.Info(logging.DestinationSecurity, "Remote job held: its site agent is away",
			"owner", j.Owner, "cluster", j.Cluster, "job", j.Key, "was", j.HeldFrom, "batch_job_id", j.BatchJobID)
		h.auditSiteJob(ctx, nil, "", j.Owner, j.Cluster, j.Key, "hold", "agent_away", map[string]any{
			"Was": j.HeldFrom, "BatchJobId": j.BatchJobID,
		})
	}
}

// liftSiteAwayHolds is called when a cluster's agent opens or renews its
// session: the jobs held while it was away go back as they were.
func (h *Handler) liftSiteAwayHolds(ctx context.Context, c *siteClusterRow) {
	if !siteagent.VersionAtLeast(c.AgentVersion, h.siteAgent.MinVersion) {
		return // it can do no work until it updates
	}
	lifted, err := h.siteAgents().liftAwayHolds(ctx, c.ID, h.siteAgent.MaxPendingTasks, h.siteAgent.now())
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Putting back the jobs held while a site agent was away failed",
			"cluster", c.Name, "error", err)
	}
	for _, j := range lifted {
		h.siteJobWake.wake(j.ID)
	}
	if len(lifted) > 0 {
		h.siteAgentWake.wake(c.ID)
		h.logger.Info(logging.DestinationSecurity, "Site agent back; its held jobs put back as they were",
			"owner", c.Owner, "cluster", c.Name, "jobs", len(lifted))
		for _, j := range lifted {
			h.auditSiteJob(ctx, nil, "", c.Owner, c.Name, j.Key, "release", "agent_back", nil)
		}
	}
}

// siteAwaySweepEvery is how often the sweep runs: often enough that a
// hold comes within a small part of HoldAfter, rarely enough to cost
// nothing.
func siteAwaySweepEvery(holdAfter time.Duration) time.Duration {
	return min(max(holdAfter/48, 10*time.Second), 10*time.Minute)
}
