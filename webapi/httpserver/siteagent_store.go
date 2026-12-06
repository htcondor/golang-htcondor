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
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// siteAgentStore is the site_clusters and site_agent_tasks tables.
//
// Every query that a user's request reaches filters on owner; every
// query an agent's request reaches filters on the cluster its grant is
// bound to. Those two filters are the whole authorization model here.
type siteAgentStore struct {
	db *sql.DB
}

var errNoSiteAgentStore = errors.New("this server has no application database, so it cannot keep site agents")

// siteClusterRow is one cluster as stored.
type siteClusterRow struct {
	ID               int64
	Owner            string
	Name             string
	Kind             string
	GrantID          string
	CreatedAt        time.Time
	EnrollmentReport string
	ProbeReport      string
	ProbedAt         *time.Time
	BatchSystem      string
	ProbeRequested   bool
	SessionID        string
	SessionSince     *time.Time
	LeaseExpires     *time.Time
	LastSeen         *time.Time
	AgentHost        string
	AgentUser        string
	AgentVersion     string
	// AgentUpdateError is why the agent could not update itself.
	AgentUpdateError string
}

const siteClusterColumns = `id, owner, name, kind, grant_id, created_at, enrollment_report,
	probe_report, probed_at, batch_system, probe_requested,
	session_id, session_since, lease_expires, last_seen, agent_host, agent_user, agent_version, agent_update_error`

type rowScanner interface{ Scan(...any) error }

func scanSiteCluster(s rowScanner) (*siteClusterRow, error) {
	var (
		c                                   siteClusterRow
		probed, since, leaseUntil, lastSeen sql.NullTime
	)
	if err := s.Scan(&c.ID, &c.Owner, &c.Name, &c.Kind, &c.GrantID, &c.CreatedAt, &c.EnrollmentReport,
		&c.ProbeReport, &probed, &c.BatchSystem, &c.ProbeRequested,
		&c.SessionID, &since, &leaseUntil, &lastSeen, &c.AgentHost, &c.AgentUser, &c.AgentVersion, &c.AgentUpdateError); err != nil {
		return nil, err
	}
	c.ProbedAt = nullTimePtr(probed)
	c.SessionSince = nullTimePtr(since)
	c.LeaseExpires = nullTimePtr(leaseUntil)
	c.LastSeen = nullTimePtr(lastSeen)
	return &c, nil
}

// dbTime is how this store writes and compares times: UTC, whole
// seconds. SQLite compares the stored text, so every value has to be
// spelled the same way for an ordering in SQL to be an ordering in time.
func dbTime(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

func nullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

// online reports whether an agent holds the cluster's lease at now.
func (c *siteClusterRow) online(now time.Time) bool {
	return c.SessionID != "" && c.LeaseExpires != nil && now.Before(*c.LeaseExpires)
}

// view is the user's view of the row. withProbe includes the full probe
// report, which is large; a listing leaves it out.
func (c *siteClusterRow) view(now time.Time, withProbe bool) siteagent.Cluster {
	out := siteagent.Cluster{
		Name:        c.Name,
		Kind:        c.Kind,
		Owner:       c.Owner,
		CreatedAt:   c.CreatedAt.UTC(),
		BatchSystem: c.BatchSystem,
		ProbedAt:    c.ProbedAt,
	}
	if c.LastSeen != nil || c.AgentHost != "" {
		st := &siteagent.AgentStatus{
			Online:      c.online(now),
			Host:        c.AgentHost,
			User:        c.AgentUser,
			Version:     c.AgentVersion,
			UpdateError: c.AgentUpdateError,
		}
		if c.LastSeen != nil {
			st.LastSeen = *c.LastSeen
		}
		out.Agent = st
	}
	if withProbe && c.ProbeReport != "" {
		var report siteagent.ProbeReport
		if json.Unmarshal([]byte(c.ProbeReport), &report) == nil {
			out.Probe = &report
		}
	}
	return out
}

func (s *siteAgentStore) ok() error {
	if s == nil || s.db == nil {
		return errNoSiteAgentStore
	}
	return nil
}

// counts returns how many clusters owner has, and how many there are in
// all, for the limits on both.
func (s *siteAgentStore) counts(ctx context.Context, owner string) (mine, all int, err error) {
	if err := s.ok(); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(CASE WHEN owner = ? THEN 1 ELSE 0 END), 0), COUNT(*) FROM site_clusters`,
		owner).Scan(&mine, &all)
	return mine, all, err
}

// bindGrant makes grantID the agent of owner's cluster name, creating the
// cluster when it is new. It reports whether an earlier agent of that
// cluster was replaced: that grant's tokens stop working here, and the
// caller revokes them.
func (s *siteAgentStore) bindGrant(ctx context.Context, owner, name, grantID, report string, now time.Time) (replacedGrant string, err error) {
	if err := s.ok(); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var old string
	err = tx.QueryRowContext(ctx, `SELECT grant_id FROM site_clusters WHERE owner = ? AND name = ?`, owner, name).Scan(&old)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO site_clusters (owner, name, kind, grant_id, created_at, enrollment_report)
			 VALUES (?, ?, 'agent', ?, ?, ?)`,
			owner, name, grantID, dbTime(now), report); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		// The cluster keeps its history (probe report, tasks); its agent
		// and that agent's session do not.
		if _, err := tx.ExecContext(ctx,
			`UPDATE site_clusters
			    SET grant_id = ?, enrollment_report = ?,
			        session_id = '', session_since = NULL, lease_expires = NULL
			  WHERE owner = ? AND name = ?`,
			grantID, report, owner, name); err != nil {
			return "", err
		}
	}
	return old, tx.Commit()
}

// byGrant finds the cluster a grant serves, or nil.
func (s *siteAgentStore) byGrant(ctx context.Context, grantID string) (*siteClusterRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	if grantID == "" {
		return nil, nil
	}
	c, err := scanSiteCluster(s.db.QueryRowContext(ctx,
		`SELECT `+siteClusterColumns+` FROM site_clusters WHERE grant_id = ?`, grantID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// get returns owner's cluster name, or nil.
func (s *siteAgentStore) get(ctx context.Context, owner, name string) (*siteClusterRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	c, err := scanSiteCluster(s.db.QueryRowContext(ctx,
		`SELECT `+siteClusterColumns+` FROM site_clusters WHERE owner = ? AND name = ?`, owner, name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// list returns owner's clusters by name.
func (s *siteAgentStore) list(ctx context.Context, owner string) ([]*siteClusterRow, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+siteClusterColumns+` FROM site_clusters WHERE owner = ? ORDER BY name`, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*siteClusterRow
	for rows.Next() {
		c, err := scanSiteCluster(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// remove deletes owner's cluster name and its tasks, returning its grant
// so the caller can revoke the agent's tokens. ok is false when there
// was no such cluster.
func (s *siteAgentStore) remove(ctx context.Context, owner, name string) (grantID string, ok bool, err error) {
	if err := s.ok(); err != nil {
		return "", false, err
	}
	err = s.db.QueryRowContext(ctx,
		`DELETE FROM site_clusters WHERE owner = ? AND name = ? RETURNING grant_id`, owner, name).Scan(&grantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return grantID, err == nil, err
}

// openSession takes or renews the cluster's lease for sessionID. When
// another session holds an unexpired lease, it returns that holder and
// changes nothing.
func (s *siteAgentStore) openSession(ctx context.Context, clusterID int64, sessionID string, p siteagent.Platform,
	updateError string, now time.Time, lease time.Duration) (*siteClusterRow, *siteClusterRow, error) {
	if err := s.ok(); err != nil {
		return nil, nil, err
	}
	until := dbTime(now.Add(lease))
	// One statement, so two agents racing for an expired lease cannot
	// both win it: the WHERE clause is re-evaluated under SQLite's write
	// lock, and only one UPDATE finds the lease still free.
	res, err := s.db.ExecContext(ctx,
		`UPDATE site_clusters
		    SET session_since = CASE WHEN session_id = ? THEN session_since ELSE ? END,
		        session_id = ?, lease_expires = ?, last_seen = ?,
		        agent_host = ?, agent_user = ?, agent_version = ?, agent_update_error = ?,
		        batch_system = CASE WHEN ? != '' THEN ? ELSE batch_system END
		  WHERE id = ?
		    AND (session_id = ? OR session_id = '' OR lease_expires IS NULL OR lease_expires <= ?)`,
		sessionID, dbTime(now), sessionID, until, dbTime(now),
		p.Host, p.User, p.AgentVersion, updateError, p.BatchSystem, p.BatchSystem,
		clusterID, sessionID, dbTime(now))
	if err != nil {
		return nil, nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, nil, err
	}
	c, err := scanSiteCluster(s.db.QueryRowContext(ctx,
		`SELECT `+siteClusterColumns+` FROM site_clusters WHERE id = ?`, clusterID))
	if err != nil {
		return nil, nil, err
	}
	if n == 0 {
		return nil, c, nil
	}
	return c, nil, nil
}

// holdsLease reports whether sessionID holds the cluster's lease now,
// and records that the agent was seen.
func (s *siteAgentStore) holdsLease(ctx context.Context, clusterID int64, sessionID string, now time.Time) (bool, error) {
	if err := s.ok(); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE site_clusters SET last_seen = ?
		  WHERE id = ? AND session_id = ? AND session_id != '' AND lease_expires > ?`,
		dbTime(now), clusterID, sessionID, dbTime(now))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// saveProbe stores a probe report and clears a pending request for one.
func (s *siteAgentStore) saveProbe(ctx context.Context, clusterID int64, report []byte, batchSystem string, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE site_clusters
		    SET probe_report = ?, probed_at = ?, probe_requested = FALSE,
		        batch_system = CASE WHEN ? != '' THEN ? ELSE batch_system END
		  WHERE id = ?`,
		string(report), dbTime(now), batchSystem, batchSystem, clusterID)
	return err
}

// Task states.
const (
	siteTaskPending = "pending"
	siteTaskLeased  = "leased"
	siteTaskDone    = "done"
	siteTaskFailed  = "failed"
)

// errSiteTaskQueueFull refuses a task past the per-cluster limit.
var errSiteTaskQueueFull = errors.New("too many tasks are waiting for this cluster's agent")

// enqueue adds a task for a cluster's agent, refusing past maxPending
// tasks that have not finished.
func (s *siteAgentStore) enqueue(ctx context.Context, clusterID int64, kind string, payload []byte,
	lease time.Duration, maxAttempts, maxPending int, now time.Time) (string, error) {
	if err := s.ok(); err != nil {
		return "", err
	}
	id, err := newSiteTaskID()
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var waiting int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM site_agent_tasks WHERE cluster_id = ? AND state IN ('pending', 'leased')`,
		clusterID).Scan(&waiting); err != nil {
		return "", err
	}
	if maxPending > 0 && waiting >= maxPending {
		return "", errSiteTaskQueueFull
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO site_agent_tasks (id, cluster_id, kind, payload, state, max_attempts, lease_seconds, created_at)
		 VALUES (?, ?, ?, ?, 'pending', ?, ?, ?)`,
		id, clusterID, kind, string(payload), maxAttempts, int(lease.Seconds()), dbTime(now)); err != nil {
		return "", err
	}
	return id, tx.Commit()
}

// claim leases up to limit pending tasks of the given kinds to sessionID,
// oldest first. It first returns expired leases to pending, or fails
// them when they have used up their attempts, so a task given to an
// agent that died is offered again.
func (s *siteAgentStore) claim(ctx context.Context, clusterID int64, sessionID string, kinds []string,
	limit int, now time.Time) ([]siteagent.Task, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	if limit <= 0 || len(kinds) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	nowUTC := dbTime(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE site_agent_tasks
		    SET state = 'failed', finished_at = ?,
		        error = 'the agent took no result back ' || attempts || ' times'
		  WHERE cluster_id = ? AND state = 'leased' AND lease_expires <= ? AND attempts >= max_attempts`,
		nowUTC, clusterID, nowUTC); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE site_agent_tasks
		    SET state = 'pending', lease_session = '', lease_expires = NULL
		  WHERE cluster_id = ? AND state = 'leased' AND lease_expires <= ?`,
		clusterID, nowUTC); err != nil {
		return nil, err
	}

	args := []any{clusterID}
	marks := make([]string, len(kinds))
	for i, k := range kinds {
		marks[i] = "?"
		args = append(args, k)
	}
	args = append(args, limit)
	//nolint:gosec // G202: the concatenated text is "?" placeholders, one per kind
	rows, err := tx.QueryContext(ctx,
		`SELECT id, kind, payload, attempts, lease_seconds FROM site_agent_tasks
		  WHERE cluster_id = ? AND state = 'pending' AND kind IN (`+strings.Join(marks, ",")+`)
		  ORDER BY created_at, id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	type pick struct {
		task  siteagent.Task
		lease int
	}
	var picks []pick
	for rows.Next() {
		var (
			p       pick
			payload string
		)
		if err := rows.Scan(&p.task.ID, &p.task.Kind, &payload, &p.task.Attempt, &p.lease); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if payload != "" {
			p.task.Payload = json.RawMessage(payload)
		}
		picks = append(picks, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	out := make([]siteagent.Task, 0, len(picks))
	for _, p := range picks {
		until := nowUTC.Add(time.Duration(p.lease) * time.Second)
		if _, err := tx.ExecContext(ctx,
			`UPDATE site_agent_tasks
			    SET state = 'leased', attempts = attempts + 1, lease_session = ?, lease_expires = ?
			  WHERE id = ? AND state = 'pending'`,
			sessionID, until, p.task.ID); err != nil {
			return nil, err
		}
		p.task.Attempt++
		p.task.LeaseExpires = until
		out = append(out, p.task)
	}
	return out, tx.Commit()
}

// finish records a task's result. Only the session the task is leased to
// may answer it, and only while it is leased: a late answer from an
// agent whose lease ran out is ignored (accepted false), since the task
// may already be running elsewhere.
func (s *siteAgentStore) finish(ctx context.Context, clusterID int64, taskID, sessionID string,
	ok bool, errText string, data []byte, now time.Time) (accepted bool, err error) {
	if err := s.ok(); err != nil {
		return false, err
	}
	state := siteTaskDone
	if !ok {
		state = siteTaskFailed
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE site_agent_tasks
		    SET state = ?, error = ?, result = ?, finished_at = ?, lease_expires = NULL
		  WHERE id = ? AND cluster_id = ? AND state = 'leased' AND lease_session = ?`,
		state, errText, string(data), dbTime(now), taskID, clusterID, sessionID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// prune drops finished tasks older than keep.
func (s *siteAgentStore) prune(ctx context.Context, keep time.Duration, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM site_agent_tasks WHERE state IN ('done', 'failed') AND finished_at < ?`,
		dbTime(now.Add(-keep)))
	return err
}

func newSiteTaskID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generating a task id: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// keyedWaker wakes the long-polls waiting on a key: an agent's claims on
// its cluster (siteAgentWake), requests waiting on a remote job
// (siteJobWake), and annex pages waiting on their owner's clusters
// (annexWake). The server is a single process, so this is in memory; a
// woken request still reads the database, which is the authority.
type keyedWaker[K comparable] struct {
	mu      sync.Mutex
	waiters map[K][]chan struct{}
}

// siteAgentWaker wakes the claim long-polls of a cluster when a task is
// queued for it, so an agent waiting for work does not wait out its
// poll; keyed by cluster id.
type siteAgentWaker = keyedWaker[int64]

// wait returns a channel closed at the next wake of key, and a function
// to stop waiting.
func (w *keyedWaker[K]) wait(key K) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	w.mu.Lock()
	if w.waiters == nil {
		w.waiters = map[K][]chan struct{}{}
	}
	w.waiters[key] = append(w.waiters[key], ch)
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		list := w.waiters[key]
		for i, c := range list {
			if c == ch {
				w.waiters[key] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(w.waiters[key]) == 0 {
			delete(w.waiters, key)
		}
	}
}

// wake releases everything waiting on key.
func (w *keyedWaker[K]) wake(key K) {
	w.mu.Lock()
	list := w.waiters[key]
	delete(w.waiters, key)
	w.mu.Unlock()
	for _, ch := range list {
		close(ch)
	}
}

// waiting reports how many wait on key.
func (w *keyedWaker[K]) waiting(key K) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.waiters[key])
}
