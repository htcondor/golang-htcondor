package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Join requests: somebody with an account on the records asks to join a
// project, and a lead of the project or an administrator approves (adding
// the account to the project's members) or denies.
//
//	GET|POST|DELETE /api/v1/projects/{p}/join                 the caller's own
//	POST /api/v1/projects/{p}/requests/{id}/approve {expires_at, comment, revision}
//	POST /api/v1/projects/{p}/requests/{id}/deny    {reason}
//	POST /api/v1/placement/admin/requests/{id}/approve|deny  as above, administrators
//
// A join request is a row of placement_access_requests with kind "join":
// it shares the access requests' ids, lists, retention and decisions, and
// is listed with them, marked by its kind and carrying its account. It
// names one project. Approving it changes the project's member list and
// nothing else: no account is created and no OS account is chosen.

// Request kinds.
const (
	// accessRequestKindAccess is a request for an account, from a sign-in
	// that maps to none.
	accessRequestKindAccess = "access"
	// accessRequestKindJoin is a request to join a project, from an
	// account.
	accessRequestKindJoin = "join"
)

// errJoinRequestPending: the account already has an open request to join
// the project.
var errJoinRequestPending = errors.New("a request to join this project is already pending")

// joinProjectsJSON is a join request's requested_projects: its one
// project.
func joinProjectsJSON(project string) (string, error) {
	b, err := json.Marshal([]string{project})
	return string(b), err
}

// createJoin stores a new pending join request: req's Account asking to
// join req.Projects[0]. It returns errJoinRequestPending when the account
// has one open for the project already.
func (st *placementAccessRequestStore) createJoin(ctx context.Context, req placementAccessRequest) (*placementAccessRequest, error) {
	if len(req.Projects) != 1 || req.Account == "" {
		return nil, errors.New("a join request names one account and one project")
	}
	projects, err := joinProjectsJSON(req.Projects[0])
	if err != nil {
		return nil, err
	}
	now := st.now().Unix()
	res, err := st.db.ExecContext(ctx,
		`INSERT INTO placement_access_requests
		   (kind, account, identity, idp_subject, display_name, email, requested_projects, note, status,
		    created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		accessRequestKindJoin, req.Account, req.Identity, req.IDPSubject, req.DisplayName, req.Email, projects,
		req.Note, accessRequestPending, now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, errJoinRequestPending
		}
		return nil, fmt.Errorf("storing the join request: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("storing the join request: %w", err)
	}
	return st.get(ctx, id)
}

// latestJoin returns account's most recent request to join project, or
// nil.
func (st *placementAccessRequestStore) latestJoin(ctx context.Context, account, project string) (*placementAccessRequest, error) {
	projects, err := joinProjectsJSON(project)
	if err != nil {
		return nil, err
	}
	req, err := scanAccessRequest(st.db.QueryRowContext(ctx,
		accessRequestSelect+` WHERE r.kind = ? AND r.account = ? AND lower(r.requested_projects) = lower(?)
		 ORDER BY r.id DESC LIMIT 1`, accessRequestKindJoin, account, projects))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return req, err
}

// withdrawJoin marks account's pending request to join project withdrawn
// and returns it, or nil when there is none pending.
func (st *placementAccessRequestStore) withdrawJoin(ctx context.Context, account, project string) (*placementAccessRequest, error) {
	req, err := st.latestJoin(ctx, account, project)
	if err != nil || req == nil || req.Status != accessRequestPending {
		return nil, err
	}
	res, err := st.db.ExecContext(ctx,
		`UPDATE placement_access_requests SET status = ?, updated_at = ? WHERE id = ? AND kind = ? AND status = ?`,
		accessRequestWithdrawn, st.now().Unix(), req.ID, accessRequestKindJoin, accessRequestPending)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		// Decided between the read and the write.
		return nil, nil
	}
	return st.get(ctx, req.ID)
}

// joinProject is the project join request req names.
func joinProject(req *placementAccessRequest) string {
	if len(req.Projects) == 0 {
		return ""
	}
	return req.Projects[0]
}

// projectJoinState is GET|POST|DELETE /api/v1/projects/{p}/join: the
// project as its record names it, whether the caller is in it already (a
// member or a lead), and the caller's latest request to join it.
type projectJoinState struct {
	Project string                  `json:"project"`
	Member  bool                    `json:"member"`
	Request *placementMeRequestJSON `json:"request"`
}

// handleProjectJoin serves /api/v1/projects/{p}/join, for any signed-in
// account: rec is the project's record.
func (h *Handler) handleProjectJoin(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord) {
	store := h.placementOnboard.requests
	if store == nil {
		h.writeError(w, http.StatusServiceUnavailable, "Join requests are not available on this server.")
		return
	}
	project := recordString(*rec, "Name")
	c := h.projectCallerFor(r, project, rec)
	if c.session == nil || c.session.Username == "" {
		h.writeError(w, http.StatusForbidden, "Only an account on this access point asks to join a project.")
		return
	}
	account := h.accessAccount(c.session.Username)
	ctx := r.Context()
	// A member whose membership has expired may ask again before the
	// sweeper removes them.
	member := c.lead || (c.member && !h.expiredProjectMember(ctx, project, account))
	reply := func(status int, req *placementAccessRequest) {
		w.Header().Set("Cache-Control", "no-store")
		h.writeJSON(w, status, projectJoinState{Project: project, Member: member, Request: meRequestJSON(req)})
	}
	switch r.Method {
	case http.MethodGet:
		req, err := store.latestJoin(ctx, account, project)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "Could not read your request.")
			return
		}
		reply(http.StatusOK, req)
	case http.MethodPost:
		if req, ok := h.fileJoinRequest(w, r, rec, c.session, account, member); ok {
			reply(http.StatusCreated, req)
		}
	case http.MethodDelete:
		req, err := store.withdrawJoin(ctx, account, project)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "Could not withdraw your request.")
			return
		}
		if req == nil {
			if cur, err := store.latestJoin(ctx, account, project); err == nil && cur != nil && cur.Status == accessRequestApproving {
				h.writeError(w, http.StatusConflict, "Your request is being approved.")
				return
			}
			h.writeError(w, http.StatusNotFound, fmt.Sprintf("You have no pending request to join %s.", project))
			return
		}
		h.logger.Info(logging.DestinationHTTP, "Join request withdrawn", "account", account, "project", project, "request", req.ID)
		reply(http.StatusOK, req)
	default:
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

// fileJoinRequest files account's request to join the project of rec,
// writing the refusal when it is refused.
func (h *Handler) fileJoinRequest(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, sd *SessionData, account string, member bool) (*placementAccessRequest, bool) {
	ctx := r.Context()
	project := recordString(*rec, "Name")
	// Charged per project, refusals included, so that asking to join
	// several at once is not held up.
	if l := h.placementOnboard.requestIdentityLimiter; l != nil && !l.Allow("join:"+account+"/"+strings.ToLower(project)) {
		w.Header().Set("Retry-After", "600")
		h.writeError(w, http.StatusTooManyRequests, "Too many requests. Try again later.")
		return nil, false
	}
	var body struct {
		Note string `json:"note"`
	}
	if !decodeProjectBody(w, r, h, &body) {
		return nil, false
	}
	note, err := cleanAccessRequestText("note", body.Note)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return nil, false
	}
	if member {
		h.writeError(w, http.StatusConflict, fmt.Sprintf("You are already a member of %s.", project))
		return nil, false
	}
	if rec.IsDisabled() {
		h.writeError(w, http.StatusConflict, fmt.Sprintf("Project %s is disabled.", project))
		return nil, false
	}
	own, err := h.ownerRecord(ctx, account)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the account records: %v", err))
		return nil, false
	}
	if own == nil || own.IsDisabled() {
		h.writeError(w, http.StatusForbidden, "Your account cannot join projects on this access point.")
		return nil, false
	}
	req, err := h.placementOnboard.requests.createJoin(ctx, placementAccessRequest{
		Account:     account,
		Identity:    sd.PlacementIdentity,
		IDPSubject:  sd.IDPSubject,
		DisplayName: sd.DisplayName,
		Email:       sd.Email,
		Projects:    []string{project},
		Note:        note,
	})
	if errors.Is(err, errJoinRequestPending) {
		h.writeError(w, http.StatusConflict, fmt.Sprintf("You already asked to join %s.", project))
		return nil, false
	}
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to store a join request", "account", account, "project", project, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not store your request.")
		return nil, false
	}
	h.logger.Info(logging.DestinationHTTP, "Join request filed", "account", account, "project", project, "request", req.ID)
	return req, true
}

// pendingJoinRequest is request id when it is a join request, or nil
// (with nothing written) when there is none or it is an access request.
func (h *Handler) pendingJoinRequest(ctx context.Context, id int64) *placementAccessRequest {
	store := h.placementOnboard.requests
	if store == nil {
		return nil
	}
	req, err := store.get(ctx, id)
	if err != nil || req == nil || req.Kind != accessRequestKindJoin {
		return nil
	}
	return req
}

// approveIfJoinRequest approves request id for leadApprove when it is a
// join request, reporting whether it was one. The caller is an
// administrator or a lead of project.
func (h *Handler) approveIfJoinRequest(w http.ResponseWriter, r *http.Request, project string, id int64, c projectCaller) bool {
	req := h.pendingJoinRequest(r.Context(), id)
	if req == nil {
		return false
	}
	if !containsFold(req.Projects, project) {
		h.refuseProject(w, r, c, project, req.Account, "approve", fmt.Sprintf("Request #%d does not name %s.", id, project))
		return true
	}
	h.approveJoinRequest(w, r, id, c.actor(project), c.admin)
	return true
}

// projectDenyRequest is POST /api/v1/projects/{p}/requests/{id}/deny: a
// lead of the project or an administrator denies a join request naming
// it.
func (h *Handler) projectDenyRequest(w http.ResponseWriter, r *http.Request, project, idText string, c projectCaller) {
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead denies requests.")
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	store := h.placementOnboard.requests
	if store == nil {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("No request #%d.", id))
		return
	}
	req := h.pendingJoinRequest(r.Context(), id)
	if req == nil {
		if cur, err := store.get(r.Context(), id); err == nil && cur != nil {
			h.writeError(w, http.StatusConflict, "An administrator denies access requests.")
			return
		}
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("No request #%d.", id))
		return
	}
	if !containsFold(req.Projects, project) {
		h.refuseProject(w, r, c, project, req.Account, "deny", fmt.Sprintf("Request #%d does not name %s.", id, project))
		return
	}
	h.denyJoinRequest(w, r, id, c.actor(project), c.admin)
}

// joinRequestAdmin serves an administrator's action on request id under
// /api/v1/placement/admin/requests when it is a join request, reporting
// whether it was one. Reading it is left to the access request handler.
func (h *Handler) joinRequestAdmin(w http.ResponseWriter, r *http.Request, id int64, parts []string) bool {
	if len(parts) < 2 {
		return false
	}
	if h.pendingJoinRequest(r.Context(), id) == nil {
		return false
	}
	by := accessActor{Name: h.sessionAdmin(r), Role: "admin"}
	switch parts[1] {
	case "approve":
		if placementMethod(h, w, r, http.MethodPost) {
			h.approveJoinRequest(w, r, id, by, true)
		}
	case "deny":
		if placementMethod(h, w, r, http.MethodPost) {
			h.denyJoinRequest(w, r, id, by, true)
		}
	default:
		h.writeError(w, http.StatusConflict, fmt.Sprintf("Request #%d asks to join a project: approve or deny it.", id))
	}
	return true
}

// approveJoinRequest approves join request id for by, an administrator
// when admin: adds its account to its project, with the expiry asked
// for, else joinDefaultExpiry's. A lead's is at most
// HTTP_API_PROJECT_MEMBER_MAX_DURATION ahead.
func (h *Handler) approveJoinRequest(w http.ResponseWriter, r *http.Request, id int64, by accessActor, admin bool) {
	ctx := r.Context()
	var body struct {
		ExpiresAt *time.Time `json:"expires_at"`
		Comment   string     `json:"comment"`
		Revision  *int64     `json:"revision"`
	}
	if !decodeProjectBody(w, r, h, &body) {
		return
	}
	req, ok := h.pendingAccessRequest(w, r, id)
	if !ok || !h.checkRevision(w, req, body.Revision) {
		return
	}
	refused := func(status int, why string) {
		h.auditJoinRequest(r, by, req, "approve", audit.OutcomeDenied, why)
		h.writeError(w, status, why)
	}
	comment, err := cleanAccessRequestText("comment", body.Comment)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	expires := h.joinDefaultExpiry(!admin)
	if body.ExpiresAt != nil {
		expires = *body.ExpiresAt
	}
	if err := h.projectMemberExpiryOK(expires, !admin); err != nil {
		refused(http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	project, account := joinProject(req), req.Account
	rec, err := h.projectRecord(ctx, project)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the project record: %v", err))
		return
	}
	if rec == nil {
		refused(http.StatusConflict, fmt.Sprintf("There is no project %s any more.", project))
		return
	}
	project = recordString(*rec, "Name")
	if own, err := h.ownerRecord(ctx, account); err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the account records: %v", err))
		return
	} else if own == nil {
		refused(http.StatusConflict, fmt.Sprintf("%s is not a user of this access point.", account))
		return
	}

	store := h.placementOnboard.requests
	if _, err := store.beginApproval(ctx, id, by.Name, revisionOf(body.Revision)); !h.writeDecisionError(w, id, err) {
		return
	}
	// Already listed: nothing to change. A lead appointed here and not
	// listed keeps the appointment; anybody else is added as a member.
	added := false
	if !slices.Contains(recattrs.MembersOf(rec.Ad), account) || h.expiredProjectMember(ctx, project, account) {
		creator := creatorStamp(by.Role, by.Name)
		if row, _ := h.projectMeta(ctx, `project = ? AND account = ?`, project, account); len(row) > 0 && row[0].Role == projectRoleLead {
			err = h.addProjectMember(ctx, project, account, creator)
		} else {
			err = h.addMember(ctx, project, account, projectRoleMember, expires, by.Name, creator)
		}
		if err != nil {
			if aerr := store.abandonApproval(context.WithoutCancel(ctx), id); aerr != nil {
				h.logger.Error(logging.DestinationHTTP, "Could not return a join request to pending", "request", id, "error", aerr)
			}
			refused(http.StatusBadGateway, fmt.Sprintf("Could not add %s to %s: %v", account, project, err))
			return
		}
		added = true
	}
	decided, err := store.finishApproval(context.WithoutCancel(ctx), id, placementAccessDecision{By: by.Name, Note: comment, Account: account})
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Approved a join request the project now reflects, but could not record it",
			"request", id, "error", err)
	}
	if added {
		h.auditProject(ctx, by, audit.AppProjectMember, project, account, "member_add",
			map[string]any{"MemberRole": projectRoleMember, "NewExpires": epochOrZero(expires), "AccessRequest": id},
			audit.OutcomeSuccess, "")
	}
	h.auditJoinRequest(r, by, req, "approve", audit.OutcomeSuccess, "")
	h.logger.Info(logging.DestinationSecurity, "Join request approved",
		"by", by.Name, "role", by.Role, "request", id, "account", account, "project", project, "added", added)
	j := h.accessRequestJSON(decided, nil)
	if !admin {
		j = j.forLead()
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"committed": true, "account": account, "project": project, "request": j})
}

// joinDefaultExpiry is a join approval's expiry when none is asked for:
// HTTP_API_PROVISIONAL_DEFAULT_DURATION ahead, as for an access approval,
// and for a lead no later than HTTP_API_PROJECT_MEMBER_MAX_DURATION.
func (h *Handler) joinDefaultExpiry(lead bool) time.Time {
	d := h.access.defaultDuration
	if lead && h.projectMemberMax < d {
		d = h.projectMemberMax
	}
	return h.access.clock().Add(d).Truncate(time.Second)
}

// denyJoinRequest denies join request id for by, with the reason the
// requester sees.
func (h *Handler) denyJoinRequest(w http.ResponseWriter, r *http.Request, id int64, by accessActor, admin bool) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeProjectBody(w, r, h, &body) {
		return
	}
	reason, err := cleanAccessRequestText("reason", body.Reason)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	if reason == "" {
		h.writeError(w, http.StatusBadRequest, "A reason is required.")
		return
	}
	req, ok := h.pendingAccessRequest(w, r, id)
	if !ok {
		return
	}
	decided, err := h.placementOnboard.requests.decide(r.Context(), id, placementAccessDecision{
		Status: accessRequestDenied, By: by.Name, Note: reason, Account: req.Account,
	})
	if !h.writeDecisionError(w, id, err) {
		return
	}
	h.auditJoinRequest(r, by, req, "deny", audit.OutcomeSuccess, "")
	h.logger.Info(logging.DestinationSecurity, "Join request denied",
		"by", by.Name, "role", by.Role, "request", id, "account", req.Account, "project", joinProject(req))
	j := h.accessRequestJSON(decided, nil)
	if !admin {
		j = j.forLead()
	}
	h.writeJSON(w, http.StatusOK, j)
}

// auditJoinRequest records a decision on join request req, or, with
// OutcomeDenied, a decision refused and why.
func (h *Handler) auditJoinRequest(r *http.Request, by accessActor, req *placementAccessRequest, decision, outcome, why string) {
	ev := h.appEvent(r, audit.AppPlacementAccessRequest, by.Name, outcome)
	ev.Target = req.Account
	ev.Subject = joinProject(req)
	ev.Reason = decision
	if why != "" {
		ev.Reason = why
	}
	ev.Details = map[string]any{
		"AccessRequest": req.ID,
		"Kind":          accessRequestKindJoin,
		"Decision":      decision,
		"Project":       joinProject(req),
		"Role":          by.Role,
		"Directory":     AccountDirectoryRecords,
	}
	h.recordApp(r.Context(), ev)
}
