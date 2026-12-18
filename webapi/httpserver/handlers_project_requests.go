package httpserver

import (
	"context"
	"net/http"
	"sort"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// The queue of pending access requests across projects, for whoever may
// approve them on the Projects page:
//
//	GET /api/v1/project-requests        the requests, one row per request and project
//	GET /api/v1/project-requests/count  how many requests those rows are
//
// An administrator approves requests naming any project with a record; a
// lead those naming a project they lead, when leads approve here
// (provisional access is on). Everyone else approves none and gets an empty
// queue. Approving is POST /api/v1/projects/{p}/requests/{id}/approve.
//
// The path is outside /api/v1/projects/ so that no project, whatever its
// name, is mistaken for the queue or the queue for a project.
//
// Cost: one read of the pending requests from the app database, shared with
// the per-project list, and, when any is pending, one projected read of the
// project records' names from the schedd.
const projectRequestsPath = "/api/v1/project-requests"

// projectRequestJSON is a pending request under one project the caller
// may approve it for.
type projectRequestJSON struct {
	placementAccessRequestJSON
	Project string `json:"project"`
}

func (h *Handler) handleProjectRequests(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.getSessionFromRequest(r); !ok {
		h.writeError(w, http.StatusUnauthorized, "Authentication required")
		return
	}
	if !h.projectsDirectoryOn() {
		h.writeError(w, http.StatusServiceUnavailable, "Projects are managed on the records (HTTP_API_ACCOUNT_DIRECTORY = records).")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, projectRequestsPath), "/")
	if rest != "" && rest != "count" {
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	rows, err := h.approvableRequests(r.Context(), h.projectCallerFor(r, "", nil), rest != "count")
	if err != nil {
		h.writeError(w, http.StatusBadGateway, "Could not list the requests.")
		return
	}
	ids := map[int64]bool{}
	for i := range rows {
		ids[rows[i].ID] = true
	}
	if rest == "count" {
		h.writeJSON(w, http.StatusOK, map[string]any{"count": len(ids)})
		return
	}
	h.writeJSON(w, http.StatusOK, map[string]any{"requests": rows, "count": len(ids)})
}

// pendingProjectRequests is the pending requests as a project lead sees
// them. The per-project list, the queue and the list's counts all read
// this, so they agree.
// With suggest, each carries the account suggested for it.
func (h *Handler) pendingProjectRequests(ctx context.Context, suggest bool) ([]placementAccessRequestJSON, error) {
	store := h.placementOnboard.requests
	if store == nil {
		return nil, nil
	}
	reqs, err := store.list(ctx, accessRequestPending)
	if err != nil {
		return nil, err
	}
	var sg *accountSuggester
	if suggest {
		sg = h.newAccountSuggester(ctx)
	}
	out := make([]placementAccessRequestJSON, 0, len(reqs))
	for i := range reqs {
		out = append(out, *h.accessRequestJSON(&reqs[i], sg).forLead())
	}
	return out, nil
}

// requestApprover is whose requests c may approve on the Projects page:
// every project's (all), or those of the projects in led, by lower-case
// name. Neither when approvals on the records are off, or for a lead when
// leads approve nothing here.
func (h *Handler) requestApprover(c projectCaller) (all bool, led map[string]bool) {
	if c.session == nil || !h.recordsOnboardingEnabled() {
		return false, nil
	}
	if c.admin {
		return true, nil
	}
	if !h.access.enabled {
		return false, nil
	}
	led = map[string]bool{}
	for _, p := range h.projectLeads.LedProjects(c.session.Username, c.session.Groups) {
		led[strings.ToLower(p)] = true
	}
	return false, led
}

// approvableRequests is the queue: each pending request once under each
// project, with a record, it names and c may approve it for; by project,
// then oldest first. With suggest, each carries the account suggested for
// it.
func (h *Handler) approvableRequests(ctx context.Context, c projectCaller, suggest bool) ([]projectRequestJSON, error) {
	out := []projectRequestJSON{}
	all, led := h.requestApprover(c)
	if !all && len(led) == 0 {
		return out, nil
	}
	reqs, err := h.pendingProjectRequests(ctx, suggest)
	if err != nil || len(reqs) == 0 {
		return out, err
	}
	names, err := h.projectRecordNames(ctx)
	if err != nil {
		return nil, err
	}
	for _, req := range reqs {
		seen := map[string]bool{}
		for _, p := range req.Projects {
			k := strings.ToLower(p)
			name, ok := names[k]
			if !ok || seen[k] || (!all && !led[k]) {
				continue
			}
			seen[k] = true
			out = append(out, projectRequestJSON{placementAccessRequestJSON: req, Project: name})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := strings.ToLower(out[i].Project), strings.ToLower(out[j].Project)
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// projectRecordNames is every project record's name, by its lower case.
func (h *Handler) projectRecordNames(ctx context.Context) (map[string]string, error) {
	records := h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	recs, err := records.QueryProjectRecords(htcondor.WithDaemonCredential(ctx, "projects: names"),
		&htcondor.UserRecordQueryOptions{Constraint: "true", Projection: []string{"Name"}})
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(recs))
	for i := range recs {
		if name := recordString(recs[i], "Name"); name != "" {
			out[strings.ToLower(name)] = name
		}
	}
	return out, nil
}

// pendingRequestCounts is, by lower-case project name, how many pending
// requests name each project c may approve requests for. Nil when c
// approves none. A failure to read is logged and counts nothing: the
// project list does not fail for it.
func (h *Handler) pendingRequestCounts(ctx context.Context, c projectCaller) map[string]int {
	all, led := h.requestApprover(c)
	if !all && len(led) == 0 {
		return nil
	}
	reqs, err := h.pendingProjectRequests(ctx, false)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not count the pending requests by project", "error", err)
		return nil
	}
	out := map[string]int{}
	for _, req := range reqs {
		seen := map[string]bool{}
		for _, p := range req.Projects {
			k := strings.ToLower(p)
			if seen[k] || (!all && !led[k]) {
				continue
			}
			seen[k] = true
			out[k]++
		}
	}
	return out
}
