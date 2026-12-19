package httpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The projects API, on the schedd's project records:
//
//	GET    /api/v1/projects                                  admins: every project; leads and members: theirs
//	POST   /api/v1/projects                  {name, description}  create (admin)
//	GET    /api/v1/projects/{p}                              the project and its members
//	PATCH  /api/v1/projects/{p}              {description, enabled, disable_reason}
//	DELETE /api/v1/projects/{p}                              delete; disable one jobs still name (admin)
//	POST   /api/v1/projects/{p}/members      {account, expires_at, role}
//	PUT    /api/v1/projects/{p}/members/{a}  {expires_at, role}
//	DELETE /api/v1/projects/{p}/members/{a}
//	POST   /api/v1/projects/{p}/members/{a}/access {expires_at|days}  extend provisional access
//	POST   /api/v1/projects/{p}/leads        {account}            appoint (admin)
//	DELETE /api/v1/projects/{p}/leads/{a}                         remove an appointed lead (admin)
//	GET    /api/v1/projects/{p}/requests                          pending requests naming it: access and join
//	POST   /api/v1/projects/{p}/requests/{id}/approve {expires_at} approve one for this project
//	POST   /api/v1/projects/{p}/requests/{id}/deny   {reason}     deny a join request
//	GET|POST|DELETE /api/v1/projects/{p}/join                     any account: its request to join
//
// The pending requests across projects, and how many each project has, are
// in handlers_project_requests.go.
//
// Who may do what:
//
//	                                  admin   lead (own project)            member
//	create, delete, disable/enable    yes     -                             -
//	edit description                  yes     yes                           -
//	add/remove members                yes     yes (not leads)               -
//	set or extend member expiry       yes     yes, within the maximum       -
//	appoint/remove leads              yes     -                             -
//	approve requests naming it        yes     yes (account auto-assigned)   -
//	approve or deny join requests     yes     yes, expiry within the maximum -
//	ask to join                       yes     yes                           yes (any account)
//	extend members' provisional access yes    yes, within the maximum       -
//	read members                      yes     yes                           list only
//
// Leadership is re-checked at every action, from every lead source.

const projectsPath = "/api/v1/projects"

// projectCaller is who is acting on a project, and as what.
type projectCaller struct {
	session *SessionData
	admin   bool
	lead    bool
	member  bool
}

func (c projectCaller) actor(project string) accessActor {
	role := "member"
	switch {
	case c.admin:
		role = "admin"
	case c.lead:
		role = "lead:" + project
	}
	return accessActor{Name: c.session.Username, Role: role}
}

func (h *Handler) projectCallerFor(r *http.Request, project string, rec *htcondor.UserRecord) projectCaller {
	sd, _ := h.getSessionFromRequest(r)
	c := projectCaller{session: sd}
	if sd == nil {
		return c
	}
	c.admin = h.webuiAdminGroups.configured() && h.webuiAdminGroups.allows(sd.Groups)
	if project != "" {
		c.lead = containsFold(h.projectLeads.LedProjects(sd.Username, sd.Groups), project)
		if rec != nil {
			for _, m := range recattrs.MembersOf(rec.Ad) {
				if m == h.accessAccount(sd.Username) {
					c.member = true
				}
			}
		}
	}
	return c
}

func (h *Handler) handleProjects(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.getSessionFromRequest(r); !ok {
		h.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !h.projectsDirectoryOn() {
		h.writeError(w, http.StatusServiceUnavailable, "Projects are managed on the records (HTTP_API_ACCOUNT_DIRECTORY = records).")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, projectsPath), "/")
	var parts []string
	if rest != "" {
		for _, p := range strings.Split(rest, "/") {
			u, err := url.PathUnescape(p)
			if err != nil || u == "" {
				h.writeError(w, http.StatusNotFound, "Not found")
				return
			}
			parts = append(parts, u)
		}
	}
	if len(parts) == 0 {
		switch r.Method {
		case http.MethodGet:
			h.listProjects(w, r)
		case http.MethodPost:
			h.createProject(w, r)
		default:
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
		return
	}
	project := parts[0]
	rec, err := h.projectRecord(r.Context(), project)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the project record: %v", err))
		return
	}
	if rec == nil {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("No project %q.", project))
		return
	}
	if len(parts) == 2 && parts[1] == "join" {
		// Anybody with an account may ask to join.
		h.handleProjectJoin(w, r, rec)
		return
	}
	c := h.projectCallerFor(r, project, rec)
	if !c.admin && !c.lead && !c.member {
		h.writeError(w, http.StatusForbidden, "You are not an administrator, a lead or a member of this project.")
		return
	}
	h.routeProject(w, r, rec, parts, c)
}

// routeProject dispatches /api/v1/projects/{p}/... once the caller is
// known to hold some role on the project.
func (h *Handler) routeProject(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, parts []string, c projectCaller) {
	project := parts[0]
	sub, n := "", len(parts)
	if n > 1 {
		sub = parts[1]
	}
	switch {
	case n == 1:
		switch r.Method {
		case http.MethodGet:
			h.getProject(w, r, rec, c)
		case http.MethodPatch:
			h.patchProject(w, r, rec, c)
		case http.MethodDelete:
			h.deleteProject(w, r, rec, c)
		default:
			h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		}
	case sub == "members":
		h.routeProjectMembers(w, r, rec, parts, c)
	case sub == "leads" && n == 2 && r.Method == http.MethodPost:
		h.appointLead(w, r, project, c)
	case sub == "leads" && n == 3 && r.Method == http.MethodDelete:
		h.removeLead(w, r, project, parts[2], c)
	case sub == "requests" && n == 2 && r.Method == http.MethodGet:
		h.projectRequests(w, r, project, c)
	case sub == "requests" && n == 4 && parts[3] == "approve" && r.Method == http.MethodPost:
		h.leadApprove(w, r, project, parts[2], c)
	case sub == "requests" && n == 4 && parts[3] == "deny" && r.Method == http.MethodPost:
		h.projectDenyRequest(w, r, project, parts[2], c)
	default:
		h.writeError(w, http.StatusNotFound, "Not found")
	}
}

func (h *Handler) routeProjectMembers(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, parts []string, c projectCaller) {
	switch {
	case len(parts) == 2 && r.Method == http.MethodPost:
		h.addProjectMemberHTTP(w, r, parts[0], c)
	case len(parts) == 3 && r.Method == http.MethodPut:
		h.putProjectMember(w, r, rec, parts[2], c)
	case len(parts) == 3 && r.Method == http.MethodDelete:
		h.deleteProjectMember(w, r, rec, parts[2], c)
	case len(parts) == 4 && parts[3] == "access" && r.Method == http.MethodPost:
		h.extendMemberAccess(w, r, rec, parts[2], c)
	default:
		h.writeError(w, http.StatusNotFound, "Not found")
	}
}

// refuseProject answers 403 for an action the caller's role does not
// allow, auditing a lead's refused attempt.
func (h *Handler) refuseProject(w http.ResponseWriter, r *http.Request, c projectCaller, project, target, op, why string) {
	if c.lead {
		h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, target, op, nil, audit.OutcomeDenied, why)
	}
	h.writeError(w, http.StatusForbidden, why)
}

func decodeProjectBody(w http.ResponseWriter, r *http.Request, h *Handler, v any) bool {
	setBodyLimit(w, r, 1<<14)
	if r.ContentLength == 0 {
		return true
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return false
	}
	return true
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	c := h.projectCallerFor(r, "", nil)
	recs, err := h.placementRecords().QueryProjectRecords(htcondor.WithDaemonCredential(ctx, "projects: list"),
		&htcondor.UserRecordQueryOptions{Constraint: "true"})
	if err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the project records: %v", err))
		return
	}
	led := map[string]bool{}
	for _, p := range h.projectLeads.LedProjects(c.session.Username, c.session.Groups) {
		led[strings.ToLower(p)] = true
	}
	me := h.accessAccount(c.session.Username)
	now := h.access.clock()
	var pending map[string]int
	if c.admin || len(led) > 0 {
		pending = h.pendingRequestCounts(ctx, c)
	}
	out := []projectView{}
	for i := range recs {
		v := projectViewOf(&recs[i])
		switch {
		case c.admin:
			v.Role = "admin"
		case led[strings.ToLower(v.Name)]:
			v.Role = "lead"
		case containsFold(recattrs.MembersOf(recs[i].Ad), me):
			v.Role = "member"
		default:
			continue
		}
		v.Leads = h.projectDBLeads(ctx, v.Name)
		if v.Role != "member" {
			meta, _ := h.projectMeta(ctx, `project = ? AND expires_at > ? AND expires_at <= ?`, v.Name, now.Unix(),
				now.Add(accessExpiringWindow).Unix())
			v.Expiring = len(meta)
			v.PendingRequests = pending[strings.ToLower(v.Name)]
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	h.writeJSON(w, http.StatusOK, map[string]any{"projects": out, "admin": c.admin})
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	c := h.projectCallerFor(r, "", nil)
	if !c.admin {
		h.writeError(w, http.StatusForbidden, "Only an administrator creates projects.")
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if !validNewProjectName(req.Name) {
		h.writeError(w, http.StatusBadRequest, errBadProjectName.Error())
		return
	}
	desc, err := cleanAccessRequestText("description", req.Description)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	ctx := r.Context()
	if rec, err := h.projectRecord(ctx, req.Name); err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the project records: %v", err))
		return
	} else if rec != nil {
		h.writeError(w, http.StatusConflict, fmt.Sprintf("Project %q exists.", req.Name))
		return
	}
	attrs := htcondor.UserRecordAttrs{recattrs.Members: []string{}, recattrs.MembersVersion: 1}
	if desc != "" {
		attrs[recattrs.Description] = desc
	}
	creator := c.actor(req.Name)
	err = createRecordOnce(htcondor.WithDaemonCredential(ctx, "projects: create"), h.placementRecords(),
		htcondor.UserRecordProject, req.Name, true, attrs, creatorStamp(creator.Role, creator.Name))
	switch {
	case errors.Is(err, errRecordExists):
		h.writeError(w, http.StatusConflict, fmt.Sprintf("Project %q exists.", req.Name))
		return
	case errors.Is(err, errRecordNotKept):
		h.writeError(w, http.StatusInternalServerError,
			"The schedd did not keep the project record; it keeps project records only with PERSISTENT_PROJECT_RECORDS = true.")
		return
	case err != nil:
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the project: %v", err))
		return
	}
	h.auditProject(ctx, c.actor(req.Name), audit.AppProject, req.Name, req.Name, "create", nil, audit.OutcomeSuccess, "")
	rec, _ := h.projectRecord(ctx, req.Name)
	if rec == nil {
		h.writeJSON(w, http.StatusCreated, projectView{Name: req.Name, Description: desc, Enabled: true, Leads: []string{}, Role: "admin"})
		return
	}
	v := projectViewOf(rec)
	v.Role = "admin"
	h.writeJSON(w, http.StatusCreated, v)
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, c projectCaller) {
	ctx := r.Context()
	v := projectViewOf(rec)
	v.Leads = h.projectDBLeads(ctx, v.Name)
	v.MemberList = h.memberList(ctx, rec)
	switch {
	case c.admin:
		v.Role = "admin"
	case c.lead:
		v.Role = "lead"
	default:
		// A member reads the member list only.
		v.Role = "member"
		for i := range v.MemberList {
			m := v.MemberList[i]
			v.MemberList[i] = projectMember{Account: m.Account, Role: m.Role, Listed: m.Listed}
		}
	}
	h.writeJSON(w, http.StatusOK, v)
}

func (h *Handler) patchProject(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, c projectCaller) {
	project := recordString(*rec, "Name")
	var req struct {
		Description   *string `json:"description"`
		Enabled       *bool   `json:"enabled"`
		DisableReason string  `json:"disable_reason"`
	}
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead edits a project.")
		return
	}
	if req.Enabled != nil && !c.admin {
		h.refuseProject(w, r, c, project, project, "enable", "Only an administrator disables or enables a project.")
		return
	}
	ctx := r.Context()
	rctx := htcondor.WithDaemonCredential(ctx, "projects: edit")
	if req.Description != nil {
		desc, err := cleanAccessRequestText("description", *req.Description)
		if err != nil {
			h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
			return
		}
		var v any = desc
		if desc == "" {
			v = nil
		}
		if _, err := h.placementRecords().EditUserRecord(rctx, htcondor.UserRecordProject, project,
			htcondor.UserRecordAttrs{recattrs.Description: v}); err != nil {
			h.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the change: %v", err))
			return
		}
		h.auditProject(ctx, c.actor(project), audit.AppProject, project, project, "describe", nil, audit.OutcomeSuccess, "")
	}
	if req.Enabled != nil {
		attrs := htcondor.UserRecordAttrs{}
		if !*req.Enabled {
			reason := strings.TrimSpace(req.DisableReason)
			if reason == "" {
				reason = "Disabled by " + c.session.Username + " via web UI"
			}
			attrs["DisableReason"] = reason
		}
		if _, err := h.placementRecords().UpdateUserRecord(rctx, htcondor.UserRecordProject, project, req.Enabled, attrs); err != nil {
			h.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the change: %v", err))
			return
		}
		op := "enable"
		if !*req.Enabled {
			op = "disable"
		}
		h.auditProject(ctx, c.actor(project), audit.AppProject, project, project, op, nil, audit.OutcomeSuccess, "")
	}
	fresh, err := h.projectRecord(ctx, project)
	if err != nil || fresh == nil {
		h.writeError(w, http.StatusBadGateway, "Could not read the project back.")
		return
	}
	h.getProject(w, r, fresh, c)
}

func (h *Handler) deleteProject(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, c projectCaller) {
	project := recordString(*rec, "Name")
	if !c.admin {
		h.refuseProject(w, r, c, project, project, "delete", "Only an administrator deletes a project.")
		return
	}
	ctx := r.Context()
	rctx := htcondor.WithDaemonCredential(ctx, "projects: delete")
	records := h.placementRecords()
	_, err := records.DeleteUserRecord(rctx, htcondor.UserRecordProject, project, "Deleted via web UI")
	var uerr *htcondor.UserRecordError
	inUse := errors.As(err, &uerr)
	if err != nil && !inUse {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused the delete: %v", err))
		return
	}
	still, _ := h.projectRecord(ctx, project)
	if still != nil {
		// Jobs still name it: the schedd keeps it, so it is disabled.
		off := false
		if _, err := records.UpdateUserRecord(rctx, htcondor.UserRecordProject, project, &off,
			htcondor.UserRecordAttrs{"DisableReason": "Deleted via web UI; jobs still name it"}); err != nil {
			h.writeError(w, http.StatusBadGateway, fmt.Sprintf("The schedd refused to disable the project: %v", err))
			return
		}
		h.auditProject(ctx, c.actor(project), audit.AppProject, project, project, "disable", map[string]any{"InUse": true}, audit.OutcomeSuccess, "")
		h.writeJSON(w, http.StatusOK, map[string]any{"deleted": false, "disabled": true,
			"message": "Jobs still name this project, so it is disabled instead."})
		return
	}
	_, _ = h.db.ExecContext(ctx, `DELETE FROM project_members WHERE project = ?`, project)
	h.auditProject(ctx, c.actor(project), audit.AppProject, project, project, "delete", nil, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

// memberBody is a member add or change.
type memberBody struct {
	Account   string     `json:"account"`
	ExpiresAt *time.Time `json:"expires_at"`
	Role      string     `json:"role"`
}

func (h *Handler) addProjectMemberHTTP(w http.ResponseWriter, r *http.Request, project string, c projectCaller) {
	var req memberBody
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	account := h.accessAccount(strings.TrimSpace(req.Account))
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead adds members.")
		return
	}
	role := req.Role
	if role == "" {
		role = projectRoleMember
	}
	if role != projectRoleMember && role != projectRoleLead {
		h.writeError(w, http.StatusBadRequest, "role is member or lead.")
		return
	}
	if role == projectRoleLead && !c.admin {
		h.refuseProject(w, r, c, project, account, "member_add", "Only an administrator appoints leads.")
		return
	}
	var expires time.Time
	if req.ExpiresAt != nil {
		expires = *req.ExpiresAt
	}
	if err := h.projectMemberExpiryOK(expires, !c.admin); err != nil {
		if c.lead && !c.admin {
			h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "member_add", nil, audit.OutcomeDenied, err.Error())
		}
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	if why := h.accountProtected(r.Context(), account); why != "" {
		h.writeError(w, http.StatusBadRequest, capitalize(why)+".")
		return
	}
	actor := c.actor(project)
	if err := h.addMember(r.Context(), project, account, role, expires, c.session.Username, creatorStamp(actor.Role, actor.Name)); err != nil {
		if errors.Is(err, errNotProjectUser) {
			h.writeError(w, http.StatusBadRequest, fmt.Sprintf("%s is not a user of this access point.", account))
			return
		}
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not add the member: %v", err))
		return
	}
	h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "member_add",
		map[string]any{"MemberRole": role, "NewExpires": epochOrZero(expires)}, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

// memberRow is account's metadata row in project, or nil.
func (h *Handler) memberRow(r *http.Request, project, account string) *projectMeta {
	ms, _ := h.projectMeta(r.Context(), `project = ? AND account = ?`, project, account)
	if len(ms) == 0 {
		return nil
	}
	return &ms[0]
}

func (h *Handler) putProjectMember(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, account string, c projectCaller) {
	project := recordString(*rec, "Name")
	account = h.accessAccount(account)
	var req memberBody
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead changes members.")
		return
	}
	row := h.memberRow(r, project, account)
	if row == nil && !containsFold(recattrs.MembersOf(rec.Ad), account) {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("%s is not a member of %s.", account, project))
		return
	}
	role := projectRoleMember
	if row != nil {
		role = row.Role
	}
	if !c.admin {
		if req.Role != "" && req.Role != role {
			h.refuseProject(w, r, c, project, account, "member_change", "Only an administrator appoints or removes leads.")
			return
		}
		if role == projectRoleLead {
			h.refuseProject(w, r, c, project, account, "member_change", "A lead changes members, not other leads.")
			return
		}
	} else if req.Role != "" {
		if req.Role != projectRoleMember && req.Role != projectRoleLead {
			h.writeError(w, http.StatusBadRequest, "role is member or lead.")
			return
		}
		role = req.Role
	}
	var expires time.Time
	if req.ExpiresAt != nil {
		expires = *req.ExpiresAt
	}
	if err := h.projectMemberExpiryOK(expires, !c.admin); err != nil {
		if !c.admin {
			h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "member_change", nil, audit.OutcomeDenied, err.Error())
		}
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	by := c.session.Username
	if row != nil {
		by = row.AddedBy
	}
	if err := h.setMemberMeta(r.Context(), project, account, role, expires, by); err != nil {
		h.writeError(w, http.StatusInternalServerError, "Could not store the change.")
		return
	}
	details := map[string]any{"MemberRole": role, "NewExpires": epochOrZero(expires)}
	if row != nil {
		details["OldExpires"] = epochOrZero(row.ExpiresAt)
	}
	h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "member_change", details, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) deleteProjectMember(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, account string, c projectCaller) {
	project := recordString(*rec, "Name")
	account = h.accessAccount(account)
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead removes members.")
		return
	}
	if row := h.memberRow(r, project, account); row != nil && row.Role == projectRoleLead && !c.admin {
		h.refuseProject(w, r, c, project, account, "member_remove", "A lead removes members, not other leads.")
		return
	}
	if err := h.removeMember(r.Context(), project, account); err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not remove the member: %v", err))
		return
	}
	h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "member_remove", nil, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

// extendMemberAccess extends the provisional access of a member of the
// project: a lead may, for their project's members, within the maximum.
// It renews provisional access an account holds or held; it never grants
// it to an account that never had it.
func (h *Handler) extendMemberAccess(w http.ResponseWriter, r *http.Request, rec *htcondor.UserRecord, account string, c projectCaller) {
	project := recordString(*rec, "Name")
	account = h.accessAccount(account)
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead extends access.")
		return
	}
	if !containsFold(recattrs.MembersOf(rec.Ad), account) {
		h.refuseProject(w, r, c, project, account, "access_extend", fmt.Sprintf("%s is not a member of %s.", account, project))
		return
	}
	var req accessMemberRequest
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	prev, err := h.accessMembership(r.Context(), h.access.provisionalGroup, account)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Could not read the membership.")
		return
	}
	switch {
	case prev == nil:
		h.refuseProject(w, r, c, project, account, "access_extend", fmt.Sprintf("%s has never held provisional access.", account))
		return
	case c.admin:
	case prev.State != accessActive && prev.State != accessExpired:
		// Revoked, or promoted: only an administrator grants it again.
		h.refuseProject(w, r, c, project, account, "access_extend",
			fmt.Sprintf("The provisional access of %s was ended by an administrator; an administrator renews it.", account))
		return
	case !containsFold(prev.GrantedProjects, project):
		h.refuseProject(w, r, c, project, account, "access_extend",
			fmt.Sprintf("The provisional access of %s was not granted for %s; an administrator renews it.", account, project))
		return
	}
	var expires time.Time
	switch {
	case req.ExpiresAt != nil:
		expires = *req.ExpiresAt
	case req.Days > 0:
		expires = h.access.clock().Add(time.Duration(req.Days) * 24 * time.Hour)
	default:
		h.writeError(w, http.StatusBadRequest, "Give expires_at or days.")
		return
	}
	m, err := h.grantAccess(r.Context(), c.actor(project), h.access.provisionalGroup, account, expires, "")
	if err != nil {
		h.writeAccessError(w, err)
		return
	}
	h.writeJSON(w, http.StatusOK, m)
}

func (h *Handler) appointLead(w http.ResponseWriter, r *http.Request, project string, c projectCaller) {
	if !c.admin {
		h.refuseProject(w, r, c, project, "", "lead_add", "Only an administrator appoints leads.")
		return
	}
	var req memberBody
	if !decodeProjectBody(w, r, h, &req) {
		return
	}
	account := h.accessAccount(strings.TrimSpace(req.Account))
	if why := h.accountProtected(r.Context(), account); why != "" {
		h.writeError(w, http.StatusBadRequest, capitalize(why)+".")
		return
	}
	if rec, err := h.ownerRecord(r.Context(), account); err != nil || rec == nil {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("%s is not a user of this access point.", account))
		return
	}
	var expires time.Time
	if req.ExpiresAt != nil {
		expires = *req.ExpiresAt
	}
	if err := h.setMemberMeta(r.Context(), project, account, projectRoleLead, expires, c.session.Username); err != nil {
		h.writeError(w, http.StatusInternalServerError, "Could not appoint the lead.")
		return
	}
	h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "lead_add", nil, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) removeLead(w http.ResponseWriter, r *http.Request, project, account string, c projectCaller) {
	if !c.admin {
		h.refuseProject(w, r, c, project, account, "lead_remove", "Only an administrator removes leads.")
		return
	}
	account = h.accessAccount(account)
	res, err := h.db.ExecContext(r.Context(), `UPDATE project_members SET role = ? WHERE project = ? AND account = ? AND role = ?`,
		projectRoleMember, project, account, projectRoleLead)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Could not remove the lead.")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		h.writeError(w, http.StatusNotFound, fmt.Sprintf("%s is not a lead appointed here; leads from the leads file or a group are changed there.", account))
		return
	}
	h.auditProject(r.Context(), c.actor(project), audit.AppProjectMember, project, account, "lead_remove", nil, audit.OutcomeSuccess, "")
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) projectRequests(w http.ResponseWriter, r *http.Request, project string, c projectCaller) {
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead sees requests.")
		return
	}
	reqs, err := h.pendingProjectRequests(r.Context(), true)
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Could not list the requests.")
		return
	}
	out := []placementAccessRequestJSON{}
	for i := range reqs {
		if containsFold(reqs[i].Projects, project) {
			out = append(out, reqs[i])
		}
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"requests": out})
}

// leadApprove approves a request naming the project. A lead's approval adds
// the person to this project only, with the account the proposal makes (an
// administrator's choice in an edit of the request, else the person's own,
// else the suggested name with a generic account assigned): a lead chooses
// neither the account name nor the OS account, and attaches to no existing
// account. The request's projects are those in force: an administrator's
// edit that took the project off it takes it out of the lead's hands.
func (h *Handler) leadApprove(w http.ResponseWriter, r *http.Request, project, idText string, c projectCaller) {
	if !c.admin && !c.lead {
		h.writeError(w, http.StatusForbidden, "Only an administrator or a lead approves requests.")
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 {
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if !h.recordsOnboardingEnabled() {
		h.writeError(w, http.StatusServiceUnavailable, "Access requests are not approved on the records here.")
		return
	}
	if h.approveIfJoinRequest(w, r, project, id, c) {
		return
	}
	if !c.admin && !h.access.enabled {
		// A lead's approval grants provisional access, nothing longer.
		h.refuseProject(w, r, c, project, "", "approve",
			"Leads approve requests only with provisional access (HTTP_API_GROUP_SOURCE lists db); an administrator approves it.")
		return
	}
	var body struct {
		ExpiresAt *time.Time `json:"expires_at"`
		Comment   string     `json:"comment"`
		// Revision, when given, is the request's revision the lead saw.
		Revision *int64 `json:"revision"`
	}
	if !decodeProjectBody(w, r, h, &body) {
		return
	}
	req, ok := h.pendingAccessRequest(w, r, id)
	if !ok || !h.checkRevision(w, req, body.Revision) {
		return
	}
	if !containsFold(req.Projects, project) {
		h.refuseProject(w, r, c, project, req.Identity, "approve", fmt.Sprintf("Request #%d does not name %s.", id, project))
		return
	}
	comment, err := cleanAccessRequestText("comment", body.Comment)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	proposal := h.recordsProposalFor(r.Context(), req)
	if proposal.Account == "" {
		h.writeError(w, http.StatusConflict, "No account name can be suggested for this identity; an administrator approves it.")
		return
	}
	if proposal.ExistingAccount {
		h.refuseProject(w, r, c, project, req.Identity, "approve",
			fmt.Sprintf("The account %s exists already; an administrator decides whether to attach this identity to it.", proposal.Account))
		return
	}
	if !c.admin && proposal.OsUser == "" {
		// The OS account is the person's own, as the local identity
		// strategies find it or an administrator named it,
		// or a generic one; never one named after the identity.
		h.refuseProject(w, r, c, project, req.Identity, "approve",
			"No site account is known for this identity and there is no generic account pool; an administrator approves it.")
		return
	}
	a := recordsApproval{account: proposal.Account, projects: []string{project}, defaultProject: project}
	if e := req.Edited; e != nil {
		a.osUser = e.OsUser
	}
	if body.ExpiresAt != nil {
		a.expires = *body.ExpiresAt
	}
	if why := h.accountProtected(r.Context(), a.account); why != "" {
		h.writeError(w, http.StatusBadRequest, capitalize(why)+".")
		return
	}
	if h.access.enabled {
		if _, err := h.checkProvisionalExpiry(a.expires); err != nil {
			h.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
			return
		}
	}
	h.executeRecordsApproval(w, r, id, req, a, c.actor(project), comment, false, req.Revision)
}
