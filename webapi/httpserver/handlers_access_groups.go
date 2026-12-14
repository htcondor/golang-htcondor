package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// The access group administration API, admin-gated:
//
//	GET    /api/v1/admin/access-groups                                   groups, with member counts
//	POST   /api/v1/admin/access-groups                {name, description} create a standing group
//	DELETE /api/v1/admin/access-groups/{group}                           delete one with no current members
//	GET    /api/v1/admin/access-groups/{group}/members                   memberships, ended ones too
//	PUT    /api/v1/admin/access-groups/{group}/members/{account} {expires_at} grant, or move the expiry
//	DELETE /api/v1/admin/access-groups/{group}/members/{account}         end it
//	POST   /api/v1/admin/access-groups/{group}/members/{account}/promote {to} provisional only: move it to a standing group, or end it
//
// Names in the path are escaped path segments; ":" may appear unescaped.

const accessGroupsAdminPath = "/api/v1/admin/access-groups"

// accessGroupSummary is one row of the groups list.
type accessGroupSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Provisional marks the provisional group, whose memberships need an
	// expiry.
	Provisional bool `json:"provisional"`
	// Members is how many hold it now; Expiring how many of those end
	// within the next 14 days.
	Members  int       `json:"members"`
	Expiring int       `json:"expiring"`
	Created  time.Time `json:"created_at,omitzero"`
}

// accessExpiringWindow is how far ahead "expiring" looks, for the counts on
// the administrators' pages.
const accessExpiringWindow = 14 * 24 * time.Hour

func (s *Handler) handleAccessGroupsAdmin(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	if !s.access.enabled {
		s.writeError(w, http.StatusServiceUnavailable, errAccessDisabled.Error())
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, accessGroupsAdminPath), "/")
	var parts []string
	if rest != "" {
		for _, p := range strings.Split(rest, "/") {
			u, err := url.PathUnescape(p)
			if err != nil || u == "" {
				s.writeError(w, http.StatusNotFound, "Not found")
				return
			}
			parts = append(parts, u)
		}
	}
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		s.listAccessGroups(w, r)
	case len(parts) == 0 && r.Method == http.MethodPost:
		s.createAccessGroup(w, r)
	case len(parts) == 1 && r.Method == http.MethodDelete:
		s.deleteAccessGroup(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "members" && r.Method == http.MethodGet:
		s.listAccessMembers(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "members" && r.Method == http.MethodPut:
		s.putAccessMember(w, r, parts[0], parts[2])
	case len(parts) == 3 && parts[1] == "members" && r.Method == http.MethodDelete:
		s.deleteAccessMember(w, r, parts[0], parts[2])
	case len(parts) == 4 && parts[1] == "members" && parts[3] == "promote" && r.Method == http.MethodPost:
		s.promoteAccessMember(w, r, parts[0], parts[2])
	case len(parts) <= 4:
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	default:
		s.writeError(w, http.StatusNotFound, "Not found")
	}
}

// adminAccessActor is the administrator making a change.
func (s *Handler) adminAccessActor(r *http.Request) accessActor {
	sd, _ := s.getSessionFromRequest(r)
	name := ""
	if sd != nil {
		name = sd.Username
	}
	return accessActor{Name: name, Role: "admin"}
}

// writeAccessError maps a membership error to a status.
func (s *Handler) writeAccessError(w http.ResponseWriter, err error) {
	var tooLong errAccessTooLong
	switch {
	case errors.Is(err, errAccessNoGroup), errors.Is(err, errAccessNotMember):
		s.writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errAccessBadName), errors.Is(err, errAccessPast), errors.Is(err, errAccessNoExpiry),
		errors.As(err, &tooLong):
		s.writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, errAccessDisabled):
		s.writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("Could not change the membership: %v", err))
	}
}

func (s *Handler) listAccessGroups(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	groups := map[string]*accessGroupSummary{
		strings.ToLower(s.access.provisionalGroup): {Name: s.access.provisionalGroup, Provisional: true},
	}
	rows, err := s.db.QueryContext(ctx, `SELECT name, description, created_at FROM access_groups`)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the access groups.")
		return
	}
	for rows.Next() {
		var g accessGroupSummary
		var created int64
		if rows.Scan(&g.Name, &g.Description, &created) == nil {
			g.Created = timeOrZero(created)
			if cur, ok := groups[strings.ToLower(g.Name)]; ok {
				cur.Description, cur.Created = g.Description, g.Created
				continue
			}
			groups[strings.ToLower(g.Name)] = &g
		}
	}
	_ = rows.Close()
	now := s.access.clock()
	members, err := s.queryAccessMemberships(ctx, `state = ?`, accessActive)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the memberships.")
		return
	}
	for i := range members {
		m := &members[i]
		g := groups[strings.ToLower(m.Group)]
		if g == nil || !m.current(now) {
			continue
		}
		g.Members++
		if !m.ExpiresAt.IsZero() && m.ExpiresAt.Before(now.Add(accessExpiringWindow)) {
			g.Expiring++
		}
	}
	out := make([]accessGroupSummary, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	sortAccessGroups(out)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"groups":                     out,
		"provisional_group":          s.access.provisionalGroup,
		"provisional_default_days":   int(s.access.defaultDuration / (24 * time.Hour)),
		"provisional_max_days":       int(s.access.maxDuration / (24 * time.Hour)),
		"provisional_max_expires_at": now.Add(s.access.maxDuration).UTC().Truncate(time.Second),
	})
}

func sortAccessGroups(gs []accessGroupSummary) {
	for i := 1; i < len(gs); i++ {
		for j := i; j > 0 && (gs[j].Provisional && !gs[j-1].Provisional ||
			gs[j].Provisional == gs[j-1].Provisional && strings.ToLower(gs[j].Name) < strings.ToLower(gs[j-1].Name)); j-- {
			gs[j], gs[j-1] = gs[j-1], gs[j]
		}
	}
}

func (s *Handler) createAccessGroup(w http.ResponseWriter, r *http.Request) {
	setBodyLimit(w, r, 1<<14)
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	actor := s.adminAccessActor(r)
	refuse := func(code int, msg string) {
		s.auditAccessGroup(r.Context(), actor, audit.AppAccessGroupCreate, req.Name, msg)
		s.writeError(w, code, msg)
	}
	if !accessNameRE.MatchString(req.Name) {
		refuse(http.StatusBadRequest, errAccessBadName.Error())
		return
	}
	if strings.EqualFold(req.Name, s.access.provisionalGroup) {
		refuse(http.StatusConflict, "The provisional group always exists.")
		return
	}
	_, err := s.db.ExecContext(r.Context(), `INSERT INTO access_groups (name, description, created_by, created_at) VALUES (?, ?, ?, ?)`,
		req.Name, req.Description, actor.Name, s.access.clock().Unix())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			refuse(http.StatusConflict, fmt.Sprintf("%s already exists.", req.Name))
			return
		}
		refuse(http.StatusInternalServerError, "Could not create the group.")
		return
	}
	s.auditAccessGroup(r.Context(), actor, audit.AppAccessGroupCreate, req.Name, "")
	s.writeJSON(w, http.StatusCreated, accessGroupSummary{Name: req.Name, Description: req.Description, Created: s.access.clock().UTC()})
}

func (s *Handler) deleteAccessGroup(w http.ResponseWriter, r *http.Request, group string) {
	ctx := r.Context()
	actor := s.adminAccessActor(r)
	refuse := func(code int, msg string) {
		s.auditAccessGroup(ctx, actor, audit.AppAccessGroupDelete, group, msg)
		s.writeError(w, code, msg)
	}
	if strings.EqualFold(group, s.access.provisionalGroup) {
		refuse(http.StatusConflict, "The provisional group cannot be deleted.")
		return
	}
	ms, err := s.queryAccessMemberships(ctx, `group_name = ? AND state = ?`, group, accessActive)
	if err != nil {
		refuse(http.StatusInternalServerError, "Could not read the memberships.")
		return
	}
	for i := range ms {
		if ms[i].current(s.access.clock()) {
			refuse(http.StatusConflict, fmt.Sprintf("%s still has members; end their memberships first.", group))
			return
		}
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM access_groups WHERE name = ?`, group)
	if err != nil {
		refuse(http.StatusInternalServerError, "Could not delete the group.")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		refuse(http.StatusNotFound, errAccessNoGroup.Error())
		return
	}
	s.auditAccessGroup(ctx, actor, audit.AppAccessGroupDelete, group, "")
	w.WriteHeader(http.StatusNoContent)
}

// auditAccessGroup records an access group's creation or deletion, or with
// refusal set, its refusal.
func (s *Handler) auditAccessGroup(ctx context.Context, by accessActor, typ, group, refusal string) {
	ev := audit.NewAppEvent(typ, by.Name)
	ev.Outcome = audit.OutcomeSuccess
	ev.Subject = group
	ev.Details = map[string]any{"Group": group, "Role": by.Role}
	if refusal != "" {
		ev.Outcome = audit.OutcomeDenied
		ev.Reason = refusal
	}
	s.recordApp(ctx, ev)
}

func (s *Handler) listAccessMembers(w http.ResponseWriter, r *http.Request, group string) {
	ok, err := s.accessGroupExists(r.Context(), group)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the access groups.")
		return
	}
	if !ok {
		s.writeError(w, http.StatusNotFound, errAccessNoGroup.Error())
		return
	}
	ms, err := s.queryAccessMemberships(r.Context(), `group_name = ?`, group)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the memberships.")
		return
	}
	now := s.access.clock()
	for i := range ms {
		// Past its expiry is expired, whether or not the sweeper has
		// marked it yet.
		if ms[i].State == accessActive && !ms[i].current(now) {
			ms[i].State = accessExpired
		}
	}
	if ms == nil {
		ms = []accessMembership{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"group": group, "members": ms})
}

// accessMemberRequest is the body of a grant or extend.
type accessMemberRequest struct {
	// ExpiresAt is when the membership ends; absent is the provisional
	// default, or no expiry for a standing group.
	ExpiresAt *time.Time `json:"expires_at"`
	// Days, instead of ExpiresAt, is the expiry that many days from now.
	Days int `json:"days,omitempty"`
}

func (s *Handler) putAccessMember(w http.ResponseWriter, r *http.Request, group, account string) {
	setBodyLimit(w, r, 1<<12)
	var req accessMemberRequest
	if r.ContentLength != 0 {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
			return
		}
	}
	var expires time.Time
	switch {
	case req.ExpiresAt != nil && req.Days != 0:
		s.writeError(w, http.StatusBadRequest, "Give expires_at or days, not both.")
		return
	case req.ExpiresAt != nil:
		expires = *req.ExpiresAt
	case req.Days < 0:
		s.writeError(w, http.StatusBadRequest, "days must be positive.")
		return
	case req.Days > 0:
		expires = s.access.clock().Add(time.Duration(req.Days) * 24 * time.Hour)
	}
	m, err := s.grantAccess(r.Context(), s.adminAccessActor(r), group, account, expires, "")
	if err != nil {
		s.writeAccessError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, m)
}

func (s *Handler) deleteAccessMember(w http.ResponseWriter, r *http.Request, group, account string) {
	if err := s.revokeAccess(r.Context(), s.adminAccessActor(r), group, account); err != nil {
		s.writeAccessError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Handler) promoteAccessMember(w http.ResponseWriter, r *http.Request, group, account string) {
	if !strings.EqualFold(group, s.access.provisionalGroup) {
		s.writeError(w, http.StatusBadRequest, "Only provisional access is promoted.")
		return
	}
	setBodyLimit(w, r, 1<<12)
	var req struct {
		// To is the standing group to move to, or "" to end provisional
		// access because a site login group now admits the account.
		To string `json:"to"`
	}
	if r.ContentLength != 0 {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
			return
		}
	}
	if err := s.promoteAccess(r.Context(), s.adminAccessActor(r), account, strings.TrimSpace(req.To)); err != nil {
		s.writeAccessError(w, err)
		return
	}
	ms, _ := s.accessMembershipsOf(r.Context(), s.accessAccount(account))
	if ms == nil {
		ms = []accessMembership{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"account": s.accessAccount(account), "memberships": ms})
}
