package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Access requests: somebody who signs in with a placement identity the
// placementd does not map can ask for access, and an administrator approves
// (onboarding them in the directory) or denies. The requests live in this
// server's database; the placementd records only who has access.
//
// A request never grants anything. Approval is one PLACEMENT_EDIT batch,
// made for the approving admin, so every limit the placementd puts on its
// directory applies to it; the request is marked approved only once that
// batch committed. While the batch runs the request is "approving": it is
// neither pending (so it cannot be withdrawn or denied under the admin)
// nor approved.

// Request states.
const (
	accessRequestPending   = "pending"
	accessRequestApproving = "approving"
	accessRequestApproved  = "approved"
	accessRequestDenied    = "denied"
	accessRequestWithdrawn = "withdrawn"
)

// accessRequestApprovalLease is how long an approval may hold its request.
// One still "approving" after this was interrupted (the server stopped
// mid-way) and goes back to pending.
const accessRequestApprovalLease = 5 * time.Minute

// defaultAccessRequestRetention is how long a decided or withdrawn request
// is kept when HTTP_API_PLACEMENT_REQUEST_RETENTION is not set.
const defaultAccessRequestRetention = 90 * 24 * time.Hour

// Limits on what a requester may write.
const (
	// accessRequestMaxNote is the longest note, and the longest reason or
	// comment an administrator gives, in bytes.
	accessRequestMaxNote = 2048
	// accessRequestMaxProjects is the most projects one request names.
	accessRequestMaxProjects = 10
	// accessRequestMaxProjectLen is the longest project name, in
	// characters.
	accessRequestMaxProjectLen = 64
	// accessRequestListLimit is the most requests one listing returns.
	accessRequestListLimit = 500
)

var (
	// errAccessRequestPending: the identity already has a pending request.
	errAccessRequestPending = errors.New("a request is already pending")
	// errAccessRequestNotPending: the request was decided or withdrawn.
	errAccessRequestNotPending = errors.New("the request is no longer pending")
	// errAccessRequestStale: the request was edited since the revision
	// an edit or approval was made from.
	errAccessRequestStale = errors.New("the request was changed meanwhile")
)

// placementAccessRequest is one row of placement_access_requests.
type placementAccessRequest struct {
	ID          int64
	Identity    string
	IDPSubject  string
	DisplayName string
	Email       string
	// Projects are the projects in force: an administrator's edit's, else
	// RequestedProjects.
	Projects []string
	// RequestedProjects are the projects the requester named. Never
	// changed.
	RequestedProjects []string
	Note              string
	Status            string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	DecidedBy         string
	DecidedAt         time.Time
	DecisionNote      string
	Account           string
	ChangesetID       int64
	// SignInClaims are the sign-in's identity claims (signInClaimNames),
	// copied from the session when the request is filed.
	SignInClaims map[string]string
	// Revision counts the administrators' edits.
	Revision int64
	// Edited is the latest edit's values, nil when there was none.
	Edited *accessRequestValues
	// Kind is accessRequestKindAccess, or accessRequestKindJoin for a
	// request to join a project (project_join_requests.go).
	Kind string
}

// accessRequestValues are what an administrator may edit on a pending
// request: the values its approval starts from. An empty field is no
// choice: the approval proposes one as it would for an unedited request.
type accessRequestValues struct {
	Projects       []string `json:"projects"`
	DefaultProject string   `json:"default_project,omitempty"`
	// Account is the access point account the approval should use.
	Account string `json:"account,omitempty"`
	// OsUser is the OS account, as an approval's os_user: a name, or
	// "pool" for a generic account.
	OsUser string `json:"os_user,omitempty"`
	// OsUserVerified is the editing administrator's confirmation that
	// OsUser, a name other than the site account, is the person's own.
	OsUserVerified bool   `json:"os_user_verified,omitempty"`
	Comment        string `json:"comment,omitempty"`
}

// values is the request's values in force.
func (req *placementAccessRequest) values() accessRequestValues {
	if req.Edited != nil {
		v := *req.Edited
		v.Projects = nonNilStrings(slices.Clone(v.Projects))
		return v
	}
	return accessRequestValues{Projects: nonNilStrings(slices.Clone(req.RequestedProjects))}
}

// changedFields names, as the JSON does, the fields a and b differ in.
func (a accessRequestValues) changedFields(b accessRequestValues) []string {
	var out []string
	if !slices.Equal(nonNilStrings(a.Projects), nonNilStrings(b.Projects)) {
		out = append(out, "projects")
	}
	if a.DefaultProject != b.DefaultProject {
		out = append(out, "default_project")
	}
	if a.Account != b.Account {
		out = append(out, "account")
	}
	if a.OsUser != b.OsUser {
		out = append(out, "os_user")
	}
	if a.OsUserVerified != b.OsUserVerified {
		out = append(out, "os_user_verified")
	}
	if a.Comment != b.Comment {
		out = append(out, "comment")
	}
	return out
}

// field is the value of a field changedFields names.
func (a accessRequestValues) field(name string) any {
	switch name {
	case "projects":
		return nonNilStrings(a.Projects)
	case "default_project":
		return a.DefaultProject
	case "account":
		return a.Account
	case "os_user":
		return a.OsUser
	case "os_user_verified":
		return a.OsUserVerified
	case "comment":
		return a.Comment
	}
	return nil
}

// accessRequestEdit is one row of placement_access_request_edits.
type accessRequestEdit struct {
	Revision int64
	By       string
	At       time.Time
	Before   accessRequestValues
	After    accessRequestValues
}

// placementAccessRequestStore reads and writes placement_access_requests.
type placementAccessRequestStore struct {
	db  *sql.DB
	now func() time.Time
}

// accessRequestSelect reads requests with their latest edit's values.
const accessRequestSelect = `SELECT r.id, r.identity, r.idp_subject, r.display_name, r.email, r.requested_projects,
	r.note, r.status, r.created_at, r.updated_at, r.decided_by, r.decided_at, r.decision_note, r.account,
	r.changeset_id, r.sign_in_claims, r.revision, COALESCE(e.after_values, ''), r.kind
	FROM placement_access_requests r
	LEFT JOIN placement_access_request_edits e ON e.request_id = r.id AND e.revision = r.revision`

func scanAccessRequest(row interface{ Scan(...any) error }) (*placementAccessRequest, error) {
	var (
		req                         placementAccessRequest
		projects, claims, edited    string
		created, updated, decidedAt int64
	)
	if err := row.Scan(&req.ID, &req.Identity, &req.IDPSubject, &req.DisplayName, &req.Email, &projects,
		&req.Note, &req.Status, &created, &updated, &req.DecidedBy, &decidedAt, &req.DecisionNote,
		&req.Account, &req.ChangesetID, &claims, &req.Revision, &edited, &req.Kind); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(projects), &req.RequestedProjects); err != nil {
		req.RequestedProjects = nil
	}
	req.Projects = req.RequestedProjects
	if req.Revision > 0 && edited != "" {
		var v accessRequestValues
		if err := json.Unmarshal([]byte(edited), &v); err != nil {
			return nil, fmt.Errorf("access request %d: reading edit %d: %w", req.ID, req.Revision, err)
		}
		req.Edited = &v
		req.Projects = v.Projects
	}
	if err := json.Unmarshal([]byte(claims), &req.SignInClaims); err != nil || len(req.SignInClaims) == 0 {
		req.SignInClaims = nil
	}
	req.CreatedAt = time.Unix(created, 0).UTC()
	req.UpdatedAt = time.Unix(updated, 0).UTC()
	if decidedAt > 0 {
		req.DecidedAt = time.Unix(decidedAt, 0).UTC()
	}
	return &req, nil
}

// create stores a new pending request. It returns errAccessRequestPending
// when the identity already has one pending or being approved: the partial
// unique index decides, so two concurrent requests cannot both succeed.
func (st *placementAccessRequestStore) create(ctx context.Context, req placementAccessRequest) (*placementAccessRequest, error) {
	projects, err := json.Marshal(nonNilStrings(req.Projects))
	if err != nil {
		return nil, err
	}
	claims := []byte("{}")
	if len(req.SignInClaims) > 0 {
		if claims, err = json.Marshal(req.SignInClaims); err != nil {
			return nil, err
		}
	}
	now := st.now().Unix()
	res, err := st.db.ExecContext(ctx,
		`INSERT INTO placement_access_requests
		   (identity, idp_subject, display_name, email, requested_projects, note, status, created_at, updated_at,
		    sign_in_claims)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.Identity, req.IDPSubject, req.DisplayName, req.Email, string(projects), req.Note,
		accessRequestPending, now, now, string(claims))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, errAccessRequestPending
		}
		return nil, fmt.Errorf("storing the access request: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("storing the access request: %w", err)
	}
	return st.get(ctx, id)
}

// get returns one request, or nil when there is none with that id.
func (st *placementAccessRequestStore) get(ctx context.Context, id int64) (*placementAccessRequest, error) {
	req, err := scanAccessRequest(st.db.QueryRowContext(ctx,
		accessRequestSelect+` WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return req, err
}

// latest returns identity's most recent access request, or nil.
func (st *placementAccessRequestStore) latest(ctx context.Context, identity string) (*placementAccessRequest, error) {
	req, err := scanAccessRequest(st.db.QueryRowContext(ctx,
		accessRequestSelect+` WHERE r.identity = ? AND r.kind = ? ORDER BY r.id DESC LIMIT 1`, identity, accessRequestKindAccess))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return req, err
}

// list returns requests newest first: those in status, or every one when
// status is "".
func (st *placementAccessRequestStore) list(ctx context.Context, status string) ([]placementAccessRequest, error) {
	query := accessRequestSelect
	var args []any
	if status != "" {
		query += ` WHERE r.status = ?`
		args = append(args, status)
	}
	query += ` ORDER BY r.id DESC LIMIT ?`
	args = append(args, accessRequestListLimit)
	rows, err := st.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []placementAccessRequest{}
	for rows.Next() {
		req, err := scanAccessRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

// countPending is the number of pending requests.
func (st *placementAccessRequestStore) countPending(ctx context.Context) (int, error) {
	var n int
	err := st.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM placement_access_requests WHERE status = ?`, accessRequestPending).Scan(&n)
	return n, err
}

// withdraw marks identity's pending access request withdrawn and returns it, or
// nil when it has none.
func (st *placementAccessRequestStore) withdraw(ctx context.Context, identity string) (*placementAccessRequest, error) {
	var id int64
	err := st.db.QueryRowContext(ctx,
		`SELECT id FROM placement_access_requests WHERE identity = ? AND status = ? AND kind = ?`,
		identity, accessRequestPending, accessRequestKindAccess).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := st.db.ExecContext(ctx,
		`UPDATE placement_access_requests SET status = ?, updated_at = ?
		 WHERE id = ? AND identity = ? AND status = ?`,
		accessRequestWithdrawn, st.now().Unix(), id, identity, accessRequestPending)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		// Decided between the read and the write.
		return nil, nil
	}
	return st.get(ctx, id)
}

// placementAccessDecision is what an administrator decided.
type placementAccessDecision struct {
	Status      string
	By          string
	Note        string
	Account     string
	ChangesetID int64
}

// decide records a decision on a pending request. It returns
// errAccessRequestNotPending when the request is no longer pending, and
// sql.ErrNoRows when there is no such request.
func (st *placementAccessRequestStore) decide(ctx context.Context, id int64, d placementAccessDecision) (*placementAccessRequest, error) {
	if d.Status != accessRequestApproved && d.Status != accessRequestDenied {
		return nil, fmt.Errorf("unknown decision %q", d.Status)
	}
	return st.transition(ctx, id, accessRequestPending, anyRevision, d)
}

// anyRevision is a revision that matches every request.
const anyRevision = -1

// beginApproval moves a pending request to approving, held by admin by.
// It fails like decide when the request is not pending, and with
// errAccessRequestStale when revision is not anyRevision and the request
// was edited since it.
func (st *placementAccessRequestStore) beginApproval(ctx context.Context, id int64, by string, revision int64) (*placementAccessRequest, error) {
	return st.transition(ctx, id, accessRequestPending, revision, placementAccessDecision{Status: accessRequestApproving, By: by})
}

// finishApproval records the approval of a request this server is
// approving.
func (st *placementAccessRequestStore) finishApproval(ctx context.Context, id int64, d placementAccessDecision) (*placementAccessRequest, error) {
	d.Status = accessRequestApproved
	return st.transition(ctx, id, accessRequestApproving, anyRevision, d)
}

// abandonApproval puts a request whose approval failed back to pending.
func (st *placementAccessRequestStore) abandonApproval(ctx context.Context, id int64) error {
	_, err := st.db.ExecContext(ctx,
		`UPDATE placement_access_requests SET status = ?, decided_by = '', updated_at = ?
		 WHERE id = ? AND status = ?`,
		accessRequestPending, st.now().Unix(), id, accessRequestApproving)
	return err
}

// releaseStaleApprovals puts back to pending every request held for
// approval longer than accessRequestApprovalLease.
func (st *placementAccessRequestStore) releaseStaleApprovals(ctx context.Context) (int64, error) {
	res, err := st.db.ExecContext(ctx,
		`UPDATE placement_access_requests SET status = ?, decided_by = '', updated_at = ?
		 WHERE status = ? AND updated_at < ?`,
		accessRequestPending, st.now().Unix(), accessRequestApproving,
		st.now().Add(-accessRequestApprovalLease).Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// deleteClosedBefore deletes the approved, denied and withdrawn requests
// last changed before t, with their edits.
func (st *placementAccessRequestStore) deleteClosedBefore(ctx context.Context, t time.Time) (int64, error) {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	const closed = `SELECT id FROM placement_access_requests WHERE status IN (?, ?, ?) AND updated_at < ?`
	args := []any{accessRequestApproved, accessRequestDenied, accessRequestWithdrawn, t.Unix()}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM placement_access_request_edits WHERE request_id IN (`+closed+`)`, args...); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM placement_access_requests WHERE id IN (`+closed+`)`, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// transition moves request id from status from, at revision (or any
// revision), to d.Status, recording d. A join request's account is the
// requester's and stays.
func (st *placementAccessRequestStore) transition(ctx context.Context, id int64, from string, revision int64, d placementAccessDecision) (*placementAccessRequest, error) {
	now := st.now().Unix()
	decidedAt := now
	if d.Status == accessRequestApproving {
		decidedAt = 0
	}
	res, err := st.db.ExecContext(ctx,
		`UPDATE placement_access_requests
		 SET status = ?, updated_at = ?, decided_by = ?, decided_at = ?, decision_note = ?,
		     account = CASE kind WHEN 'join' THEN account ELSE ? END, changeset_id = ?
		 WHERE id = ? AND status = ? AND (? < 0 OR revision = ?)`,
		d.Status, now, d.By, decidedAt, d.Note, d.Account, d.ChangesetID, id, from, revision, revision)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 1 {
		return st.get(ctx, id)
	}
	cur, err := st.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, sql.ErrNoRows
	}
	if cur.Status == from && revision >= 0 && cur.Revision != revision {
		return cur, errAccessRequestStale
	}
	return cur, errAccessRequestNotPending
}

// edit records an administrator's edit of pending request id, made from
// revision: after becomes the request's values in force. It returns the
// request as edited and the edit, or a nil edit when after changes
// nothing. It fails with errAccessRequestNotPending when the request is
// not pending, errAccessRequestStale when it was edited since revision,
// and sql.ErrNoRows when there is no such request.
func (st *placementAccessRequestStore) edit(ctx context.Context, id, revision int64, by string, after accessRequestValues) (*placementAccessRequest, *accessRequestEdit, error) {
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := scanAccessRequest(tx.QueryRowContext(ctx, accessRequestSelect+` WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, sql.ErrNoRows
	}
	if err != nil {
		return nil, nil, err
	}
	switch {
	case cur.Status != accessRequestPending:
		return cur, nil, errAccessRequestNotPending
	case cur.Revision != revision:
		return cur, nil, errAccessRequestStale
	}
	after.Projects = nonNilStrings(after.Projects)
	e := accessRequestEdit{Revision: revision + 1, By: by, At: st.now().UTC().Truncate(time.Second), Before: cur.values(), After: after}
	if len(e.Before.changedFields(e.After)) == 0 {
		return cur, nil, nil
	}
	before, err := json.Marshal(e.Before)
	if err != nil {
		return nil, nil, err
	}
	afterJSON, err := json.Marshal(e.After)
	if err != nil {
		return nil, nil, err
	}
	// The status and revision are checked again by the write: only one
	// of two edits, or of an edit and a decision, made from the same
	// revision changes the row.
	res, err := tx.ExecContext(ctx,
		`UPDATE placement_access_requests SET revision = ?, updated_at = ?
		 WHERE id = ? AND status = ? AND revision = ?`,
		e.Revision, e.At.Unix(), id, accessRequestPending, revision)
	if err != nil {
		return nil, nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, nil, err
	}
	if n != 1 {
		return cur, nil, errAccessRequestStale
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO placement_access_request_edits
		   (request_id, revision, edited_by, edited_at, before_values, after_values)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, e.Revision, by, e.At.Unix(), string(before), string(afterJSON)); err != nil {
		return nil, nil, fmt.Errorf("storing the edit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	edited, err := st.get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	return edited, &e, nil
}

// edits returns the edits of the requests ids, oldest first, by request.
func (st *placementAccessRequestStore) edits(ctx context.Context, ids []int64) (map[int64][]accessRequestEdit, error) {
	out := map[int64][]accessRequestEdit{}
	if len(ids) == 0 {
		return out, nil
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := st.db.QueryContext(ctx,
		`SELECT request_id, revision, edited_by, edited_at, before_values, after_values
		 FROM placement_access_request_edits
		 WHERE request_id IN (SELECT value FROM json_each(?))
		 ORDER BY request_id, revision`, string(list))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id, at        int64
			e             accessRequestEdit
			before, after string
		)
		if err := rows.Scan(&id, &e.Revision, &e.By, &at, &before, &after); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0).UTC()
		if err := json.Unmarshal([]byte(before), &e.Before); err != nil {
			return nil, fmt.Errorf("access request %d: reading edit %d: %w", id, e.Revision, err)
		}
		if err := json.Unmarshal([]byte(after), &e.After); err != nil {
			return nil, fmt.Errorf("access request %d: reading edit %d: %w", id, e.Revision, err)
		}
		out[id] = append(out[id], e)
	}
	return out, rows.Err()
}

// cleanAccessRequestProjects checks and normalizes requested project names:
// trimmed, none empty, no control or format characters, at most
// accessRequestMaxProjectLen characters each and accessRequestMaxProjects
// in all, duplicates (ignoring case) dropped.
func cleanAccessRequestProjects(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !utf8.ValidString(p) || strings.IndexFunc(p, isControlOrFormat) >= 0 {
			return nil, fmt.Errorf("a project name contains a character that is not allowed")
		}
		if utf8.RuneCountInString(p) > accessRequestMaxProjectLen {
			return nil, fmt.Errorf("a project name is longer than %d characters", accessRequestMaxProjectLen)
		}
		key := strings.ToLower(p)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, p)
	}
	if len(out) > accessRequestMaxProjects {
		return nil, fmt.Errorf("a request can name at most %d projects", accessRequestMaxProjects)
	}
	return out, nil
}

// cleanAccessRequestText checks free text from a requester or an
// administrator: valid UTF-8, at most accessRequestMaxNote bytes, no control
// or format characters other than newline and tab. It returns the text
// trimmed.
func cleanAccessRequestText(what, s string) (string, error) {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if len(s) > accessRequestMaxNote {
		return "", fmt.Errorf("the %s is longer than %d bytes", what, accessRequestMaxNote)
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("the %s is not valid text", what)
	}
	if strings.IndexFunc(s, func(r rune) bool { return isControlOrFormat(r) && r != '\n' && r != '\t' }) >= 0 {
		return "", fmt.Errorf("the %s contains a character that is not allowed", what)
	}
	return s, nil
}

// isControlOrFormat reports a control character (Cc) or an invisible
// format character (Cf): bidirectional overrides and isolates, zero-width
// joiners and spaces, the byte order mark. Text with them can display as
// something other than what it says.
func isControlOrFormat(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}
