package httpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"golang.org/x/time/rate"
)

// The access request endpoints; see placement_access_requests.go.
//
//	GET|POST|DELETE /api/v1/placement/me/request      the session's own
//	GET  /api/v1/placement/admin/requests[?status=]    admins
//	GET  /api/v1/placement/admin/requests/count
//	POST /api/v1/placement/admin/requests/{id}/approve
//	POST /api/v1/placement/admin/requests/{id}/deny
//	POST /api/v1/placement/admin/requests/{id}/resolve
//	POST /api/v1/placement/admin/requests/{id}/edit
//
// Whose request it is comes from the session and nothing else: the request
// body names no identity (an unknown field is refused), and no query
// parameter or header is consulted.

// Rate limits on filing a request: per identity, and per client address so
// that many sign-ins from one place cannot flood the queue.
var (
	accessRequestIdentityRate  = rate.Every(10 * time.Minute)
	accessRequestIdentityBurst = 3
	accessRequestAddressRate   = rate.Every(time.Minute)
	accessRequestAddressBurst  = 10
)

// placementMeRequestBody is POST /api/v1/placement/me/request.
type placementMeRequestBody struct {
	Projects []string `json:"projects"`
	Note     string   `json:"note"`
}

// placementMeRequestJSON is a request as its requester sees it.
type placementMeRequestJSON struct {
	ID        int64      `json:"id"`
	Status    string     `json:"status"`
	Projects  []string   `json:"projects"`
	Note      string     `json:"note,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DecidedAt *time.Time `json:"decided_at,omitempty"`
	// Reason is the administrator's reason, on a denial.
	Reason string `json:"reason,omitempty"`
	// Account is the account access was granted as, on an approval.
	Account string `json:"account,omitempty"`
	// Edited is set when an administrator changed the request; Projects
	// are then the projects as they changed them.
	Edited bool `json:"edited,omitempty"`
}

// placementMeRequestResponse is GET /api/v1/placement/me/request: who the
// session is, as a request would record it, and their latest request.
type placementMeRequestResponse struct {
	Identity    string                  `json:"identity"`
	DisplayName string                  `json:"display_name,omitempty"`
	Email       string                  `json:"email,omitempty"`
	Request     *placementMeRequestJSON `json:"request"`
}

func meRequestJSON(req *placementAccessRequest) *placementMeRequestJSON {
	if req == nil {
		return nil
	}
	status := req.Status
	if status == accessRequestApproving {
		// Not decided until the directory change commits.
		status = accessRequestPending
	}
	out := &placementMeRequestJSON{
		ID:        req.ID,
		Status:    status,
		Projects:  nonNilStrings(req.Projects),
		Note:      req.Note,
		CreatedAt: req.CreatedAt,
		UpdatedAt: req.UpdatedAt,
		DecidedAt: optionalTime(req.DecidedAt),
		Edited:    req.Revision > 0,
	}
	switch req.Status {
	case accessRequestDenied:
		out.Reason = req.DecisionNote
	case accessRequestApproved:
		out.Account = req.Account
	}
	return out
}

// handlePlacementMeRequest serves /api/v1/placement/me/request. The caller
// has authenticated the session and checked the CSRF header.
func (s *Handler) handlePlacementMeRequest(w http.ResponseWriter, r *http.Request, session *SessionData) {
	store := s.placementOnboard.requests
	if store == nil {
		s.writeError(w, http.StatusServiceUnavailable, "Access requests are not available on this server.")
		return
	}
	identity := session.PlacementIdentity
	if identity == "" {
		s.writeError(w, http.StatusForbidden, "Your sign-in did not provide an identity the placement service knows.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		req, err := store.latest(r.Context(), identity)
		if err != nil {
			s.logger.Error(logging.DestinationHTTP, "Failed to read an access request", "identity", identity, "error", err)
			s.writeError(w, http.StatusInternalServerError, "Could not read your request.")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, placementMeRequestResponse{
			Identity:    identity,
			DisplayName: session.DisplayName,
			Email:       session.Email,
			Request:     meRequestJSON(req),
		})
	case http.MethodPost:
		s.createPlacementAccessRequest(w, r, session)
	case http.MethodDelete:
		req, err := store.withdraw(r.Context(), identity)
		if err != nil {
			s.logger.Error(logging.DestinationHTTP, "Failed to withdraw an access request", "identity", identity, "error", err)
			s.writeError(w, http.StatusInternalServerError, "Could not withdraw your request.")
			return
		}
		if req == nil {
			// An approval in progress holds the request.
			if cur, err := store.latest(r.Context(), identity); err == nil && cur != nil && cur.Status == accessRequestApproving {
				s.writeError(w, http.StatusConflict, "Your request is being approved.")
				return
			}
			s.writeError(w, http.StatusNotFound, "You have no pending request.")
			return
		}
		s.logger.Info(logging.DestinationHTTP, "Access request withdrawn", "identity", identity, "request", req.ID)
		s.writeJSON(w, http.StatusOK, placementMeRequestResponse{
			Identity: identity, DisplayName: session.DisplayName, Email: session.Email, Request: meRequestJSON(req),
		})
	default:
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	}
}

func (s *Handler) createPlacementAccessRequest(w http.ResponseWriter, r *http.Request, session *SessionData) {
	po := &s.placementOnboard
	// The only identity this request can ever be for.
	identity := session.PlacementIdentity

	// Charged before anything else is done for the caller, refusals
	// included: the limit is on attempts.
	if !po.requestIdentityLimiter.Allow(identity) || !s.allowAccessRequestFrom(r) {
		w.Header().Set("Retry-After", "600")
		s.writeError(w, http.StatusTooManyRequests, "Too many requests. Try again later.")
		return
	}

	setBodyLimit(w, r, 1<<14)
	var body placementMeRequestBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	projects, err := cleanAccessRequestProjects(body.Projects)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	note, err := cleanAccessRequestText("note", body.Note)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}

	// Only somebody without access may ask for it.
	if s.recordsOnboardingEnabled() {
		_, err := s.lookupUserrecAccount(r.Context(), identity)
		var refusal *userrecRefusal
		switch {
		case err == nil:
			s.writeError(w, http.StatusConflict, "You already have access to this access point.")
			return
		case errors.As(err, &refusal) && refusal.disabled:
			s.writeError(w, http.StatusConflict,
				"Your access to this access point has expired or been suspended. Ask an administrator of this access point to extend it.")
			return
		case userrecUnanswered(err):
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the account records: %v", err))
			return
		}
	} else {
		self, err := s.lookupPlacementSelf(r, identity)
		if err != nil {
			s.writePlacementError(w, "look up your placement identity", err)
			return
		}
		if self.authorized {
			s.writeError(w, http.StatusConflict, "You already have access to this access point.")
			return
		}
		// An expired mapping is still in the directory, where an
		// approval cannot create it again: it needs its expiry extended.
		if self.expired {
			s.writeError(w, http.StatusConflict,
				"Your access to this access point has expired. Ask an administrator of this access point to extend it.")
			return
		}
	}

	req, err := po.requests.create(r.Context(), placementAccessRequest{
		Identity:     identity,
		IDPSubject:   session.IDPSubject,
		DisplayName:  session.DisplayName,
		Email:        session.Email,
		SignInClaims: session.SignInClaims,
		Projects:     projects,
		Note:         note,
	})
	if errors.Is(err, errAccessRequestPending) {
		s.writeError(w, http.StatusConflict, "You already have a pending request.")
		return
	}
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "Failed to store an access request", "identity", identity, "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not store your request.")
		return
	}
	s.logger.Info(logging.DestinationHTTP, "Access request filed",
		"identity", identity, "request", req.ID, "projects", projects)
	s.writeJSON(w, http.StatusCreated, placementMeRequestResponse{
		Identity: identity, DisplayName: session.DisplayName, Email: session.Email, Request: meRequestJSON(req),
	})
}

// allowAccessRequestFrom charges the per-address limit on filing requests.
//
// The address is only worth limiting when it is the client's. With no
// trusted proxies configured, a loopback or private peer is most likely a
// proxy or ingress in front of this server, and every user would share
// its one budget; the per-identity limit still applies then.
func (s *Handler) allowAccessRequestFrom(r *http.Request) bool {
	po := &s.placementOnboard
	if len(s.trustedProxies) == 0 {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			po.requestAddressOff.Do(func() {
				s.logger.Info(logging.DestinationHTTP,
					"Access requests from a private address are limited per identity only; set HTTP_API_TRUSTED_PROXIES to limit them per client address",
					"peer", host)
			})
			return true
		}
	}
	return po.requestAddressLimiter.Allow(clientIP(r, s.trustedProxies))
}

// capitalize upper-cases the first letter of an error message used as a
// sentence.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// --- Admin ---

// placementAccessRequestJSON is a request as administrators see it.
type placementAccessRequestJSON struct {
	ID int64 `json:"id"`
	// Kind is "access", or "join" for a request by Account to join a
	// project; see project_join_requests.go.
	Kind         string     `json:"kind"`
	Identity     string     `json:"identity"`
	IDPSubject   string     `json:"idp_subject,omitempty"`
	DisplayName  string     `json:"display_name,omitempty"`
	Email        string     `json:"email,omitempty"`
	Projects     []string   `json:"projects"`
	Note         string     `json:"note,omitempty"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	DecidedBy    string     `json:"decided_by,omitempty"`
	DecidedAt    *time.Time `json:"decided_at,omitempty"`
	DecisionNote string     `json:"decision_note,omitempty"`
	Account      string     `json:"account,omitempty"`
	ChangesetID  int64      `json:"changeset_id,omitempty"`
	// SuggestedAccount is the account a map file line with "*" would give
	// this identity: its part before the last "@", in UID_DOMAIN.
	SuggestedAccount string `json:"suggested_account,omitempty"`
	// SignIn is what the provider said about the person at sign-in
	// (signInClaimNames), for deciding the request. The email there is
	// unverified unless email_verified is "true".
	SignIn map[string]string `json:"sign_in,omitempty"`
	// Proposed is, for a pending request in the list on the records, the
	// account its approval would create or attach to.
	Proposed *accessRequestProposed `json:"proposed,omitempty"`
	// RequestedProjects are the projects the requester named; Projects
	// are those in force, an administrator's edit's when there was one.
	RequestedProjects []string `json:"requested_projects"`
	// Revision counts the administrators' edits. An edit or approval
	// made from what was read gives it back.
	Revision int64 `json:"revision"`
	// Current is what the approval starts from: the latest edit's values,
	// or the requested projects alone.
	Current accessRequestValues `json:"current"`
	// Edits are the administrators' edits, oldest first, in the list and
	// in a request read by id.
	Edits []accessRequestEditJSON `json:"edits,omitempty"`
}

// forLead is the request as a project lead sees it: the administrators'
// comment and choice of OS account left out.
func (j *placementAccessRequestJSON) forLead() *placementAccessRequestJSON {
	if j == nil {
		return nil
	}
	out := *j
	out.Current = accessRequestValues{Projects: j.Current.Projects, DefaultProject: j.Current.DefaultProject, Account: j.Current.Account}
	out.Edits = nil
	return &out
}

// accessRequestEditJSON is one edit of a request.
type accessRequestEditJSON struct {
	Revision int64               `json:"revision"`
	EditedBy string              `json:"edited_by"`
	EditedAt time.Time           `json:"edited_at"`
	Before   accessRequestValues `json:"before"`
	After    accessRequestValues `json:"after"`
	// Changed names the fields the edit changed.
	Changed []string `json:"changed"`
}

func accessRequestEditsJSON(edits []accessRequestEdit) []accessRequestEditJSON {
	out := make([]accessRequestEditJSON, 0, len(edits))
	for _, e := range edits {
		out = append(out, accessRequestEditJSON{
			Revision: e.Revision, EditedBy: e.By, EditedAt: e.At,
			Before: e.Before, After: e.After, Changed: nonNilStrings(e.Before.changedFields(e.After)),
		})
	}
	return out
}

// withEdits fills in the edits of the edited requests among out.
func (s *Handler) withEdits(ctx context.Context, out []placementAccessRequestJSON) error {
	var ids []int64
	for _, j := range out {
		if j.Revision > 0 {
			ids = append(ids, j.ID)
		}
	}
	edits, err := s.placementOnboard.requests.edits(ctx, ids)
	if err != nil {
		return err
	}
	for i := range out {
		if e := edits[out[i].ID]; len(e) > 0 {
			out[i].Edits = accessRequestEditsJSON(e)
		}
	}
	return nil
}

// placementAccessRequestList is GET /api/v1/placement/admin/requests.
type placementAccessRequestList struct {
	Requests []placementAccessRequestJSON `json:"requests"`
	// Pending counts every pending request, whatever the filter.
	Pending int `json:"pending"`
	// CanApprove is whether the placementd serves the directory edits an
	// approval needs. Without them the requests are read-only.
	CanApprove bool `json:"can_approve"`
	// Directory is where approvals write: "placementd" or "records".
	Directory string `json:"directory,omitempty"`
}

// placementApproveBody is POST .../requests/{id}/approve.
type placementApproveBody struct {
	Account        string   `json:"account"`
	Authorizations []string `json:"authorizations"`
	Projects       []string `json:"projects"`
	DefaultProject string   `json:"default_project"`
	// ExpiresAt is an RFC 3339 time, Unix seconds, or null for never.
	ExpiresAt   json.RawMessage `json:"expires_at,omitempty"`
	DisplayName string          `json:"display_name"`
	Comment     string          `json:"comment"`
	DryRun      bool            `json:"dry_run"`
	// AttachToExisting confirms mapping the identity to an account that
	// already exists, and that other identities may share. Without it,
	// an existing account is refused with what it holds. Attaching never
	// changes the account: its grants stay as they are, and the
	// authorizations and projects given are not used.
	AttachToExisting bool `json:"attach_to_existing"`
	// OsUser, on the records, is the OS account: a name, "pool" for a
	// generic account, or "" for the site account or else the pool.
	OsUser string `json:"os_user,omitempty"`
	// OsUserVerified confirms that OsUser, a name that is not the
	// account the site's identity mapping gives this identity, is the
	// person's own account. Audited.
	OsUserVerified bool `json:"os_user_verified,omitempty"`
	// Revision, when given, is the request's revision the approval was
	// made from: refused with 409 when it was edited since.
	Revision *int64 `json:"revision,omitempty"`
}

// placementAccountExistsBody is the 409 an approval answers when the
// account exists and attaching was not confirmed.
type placementAccountExistsBody struct {
	Error         string                `json:"error"`
	Message       string                `json:"message"`
	Code          int                   `json:"code"`
	AccountExists bool                  `json:"account_exists"`
	Account       *placementAccountJSON `json:"account"`
}

// placementApproveResponse answers an approval: the batch's outcome and,
// once committed, the request as recorded.
type placementApproveResponse struct {
	placementBatchResponse
	Request *placementAccessRequestJSON `json:"request,omitempty"`
}

// suggestedPlacementAccount is what the map file's "*" gives identity: the
// part before its last "@", in UID_DOMAIN. It is suggested only for an
// identity in a domain listed in HTTP_API_PLACEMENT_PREFILL_DOMAINS: the
// part before the "@" is chosen by whoever controls the identity, and only
// the operator knows for which domains that is the person's own name.
func (s *Handler) suggestedPlacementAccount(identity string) string {
	at := strings.LastIndex(identity, "@")
	if at <= 0 || s.uidDomain == "" ||
		!s.placementOnboard.prefillDomains[strings.ToLower(identity[at+1:])] {
		return ""
	}
	account := identity[:at] + "@" + s.uidDomain
	if s.checkPlacementAccountName(account) != nil {
		return ""
	}
	return account
}

// reservedPlacementAccounts is the set of account names, lower-cased and
// without a domain, an approval may never create or attach to: root,
// condor and condor_pool, and every name in QUEUE_SUPER_USERS (a group's
// name too, without its "%"), whatever its domain. The schedd qualifies a
// super-user name with its own UID_DOMAIN, which need not be the
// placementd's, so the name alone decides.
func reservedPlacementAccounts(queueSuperUsers string) map[string]bool {
	out := map[string]bool{"root": true, "condor": true, "condor_pool": true}
	for _, f := range strings.FieldsFunc(queueSuperUsers, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		f = strings.TrimPrefix(f, "%")
		if at := strings.Index(f, "@"); at >= 0 {
			f = f[:at]
		}
		if f != "" {
			out[strings.ToLower(f)] = true
		}
	}
	return out
}

// checkPlacementAccountName refuses an account name the placementd would
// not hold, or that would act as a super user: it must be user@domain,
// one "@" with something on both sides, no whitespace, control or format
// characters, and no double quote, backslash or comma.
func (s *Handler) checkPlacementAccountName(account string) error {
	if len(account) > 256 || !utf8.ValidString(account) {
		return fmt.Errorf("account %q is not a valid account name", account)
	}
	if strings.IndexFunc(account, func(r rune) bool {
		return unicode.IsSpace(r) || isControlOrFormat(r) || r == '"' || r == '\\' || r == ','
	}) >= 0 {
		return fmt.Errorf("account %q contains a character an account name cannot", account)
	}
	user, domain, ok := strings.Cut(account, "@")
	if !ok || user == "" || domain == "" || strings.Contains(domain, "@") {
		return fmt.Errorf("account %q must be user@domain", account)
	}
	if s.placementOnboard.reservedAccounts[strings.ToLower(user)] {
		return fmt.Errorf("account %q is reserved for the access point itself", account)
	}
	return nil
}

func (s *Handler) accessRequestJSON(req *placementAccessRequest) *placementAccessRequestJSON {
	if req == nil {
		return nil
	}
	return &placementAccessRequestJSON{
		ID:                req.ID,
		Kind:              req.Kind,
		Identity:          req.Identity,
		IDPSubject:        req.IDPSubject,
		DisplayName:       req.DisplayName,
		Email:             req.Email,
		Projects:          nonNilStrings(req.Projects),
		Note:              req.Note,
		Status:            req.Status,
		CreatedAt:         req.CreatedAt,
		UpdatedAt:         req.UpdatedAt,
		DecidedBy:         req.DecidedBy,
		DecidedAt:         optionalTime(req.DecidedAt),
		DecisionNote:      req.DecisionNote,
		Account:           req.Account,
		ChangesetID:       req.ChangesetID,
		SuggestedAccount:  s.suggestedPlacementAccount(req.Identity),
		SignIn:            req.SignInClaims,
		RequestedProjects: nonNilStrings(req.RequestedProjects),
		Revision:          req.Revision,
		Current:           req.values(),
	}
}

// handlePlacementAccessRequestsAdmin serves /api/v1/placement/admin/requests
// and below; rest is the path after "requests".
func (s *Handler) handlePlacementAccessRequestsAdmin(w http.ResponseWriter, r *http.Request, rest string) {
	if !s.requireAdmin(w, r) {
		return
	}
	store := s.placementOnboard.requests
	if store == nil {
		s.writeError(w, http.StatusServiceUnavailable, "Access requests are not available on this server.")
		return
	}
	rest = strings.Trim(rest, "/")
	switch rest {
	case "":
		if !placementMethod(s, w, r, http.MethodGet) {
			return
		}
		s.listPlacementAccessRequests(w, r)
		return
	case "count":
		if !placementMethod(s, w, r, http.MethodGet) {
			return
		}
		n, err := store.countPending(r.Context())
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Could not count the requests.")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]int{"pending": n})
		return
	}

	parts := strings.Split(rest, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 || len(parts) > 2 {
		s.writeError(w, http.StatusNotFound, "Placement admin endpoint not found")
		return
	}
	if s.joinRequestAdmin(w, r, id, parts) {
		return
	}
	if len(parts) == 2 && parts[1] == "proposal" {
		if !placementMethod(s, w, r, http.MethodGet) {
			return
		}
		if !s.recordsOnboardingEnabled() {
			s.writeError(w, http.StatusNotFound, "Proposals are made for approvals on the records.")
			return
		}
		req, ok := s.pendingAccessRequest(w, r, id)
		if !ok {
			return
		}
		s.writeJSON(w, http.StatusOK, s.recordsProposalFor(r.Context(), req))
		return
	}
	if len(parts) == 1 {
		if !placementMethod(s, w, r, http.MethodGet) {
			return
		}
		req, err := store.get(r.Context(), id)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Could not read the request.")
			return
		}
		if req == nil {
			s.writeError(w, http.StatusNotFound, fmt.Sprintf("No access request #%d.", id))
			return
		}
		out := []placementAccessRequestJSON{*s.accessRequestJSON(req)}
		if err := s.withEdits(r.Context(), out); err != nil {
			s.writeError(w, http.StatusInternalServerError, "Could not read the request's edits.")
			return
		}
		s.writeJSON(w, http.StatusOK, out[0])
		return
	}
	if !placementMethod(s, w, r, http.MethodPost) {
		return
	}
	switch parts[1] {
	case "edit":
		s.editPlacementAccessRequest(w, r, id)
	case "approve":
		s.approvePlacementAccessRequest(w, r, id)
	case "deny":
		s.denyPlacementAccessRequest(w, r, id)
	case "resolve":
		s.resolvePlacementAccessRequest(w, r, id)
	default:
		s.writeError(w, http.StatusNotFound, "Placement admin endpoint not found")
	}
}

func (s *Handler) listPlacementAccessRequests(w http.ResponseWriter, r *http.Request) {
	store := s.placementOnboard.requests
	status := r.URL.Query().Get("status")
	switch status {
	case "":
		status = accessRequestPending
	case "all":
		status = ""
	case accessRequestPending, accessRequestApproving, accessRequestApproved, accessRequestDenied, accessRequestWithdrawn:
	default:
		s.writeError(w, http.StatusBadRequest, "status must be pending, approving, approved, denied, withdrawn or all")
		return
	}
	// An approval interrupted mid-way gives its request back.
	if _, err := store.releaseStaleApprovals(r.Context()); err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not release interrupted approvals", "error", err)
	}
	reqs, err := store.list(r.Context(), status)
	if err != nil {
		s.logger.Error(logging.DestinationHTTP, "Failed to list access requests", "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not list the requests.")
		return
	}
	pending, err := store.countPending(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not count the requests.")
		return
	}
	out := placementAccessRequestList{Requests: make([]placementAccessRequestJSON, 0, len(reqs)), Pending: pending}
	proposals := 0
	for i := range reqs {
		j := s.accessRequestJSON(&reqs[i])
		if reqs[i].Status == accessRequestPending && reqs[i].Kind != accessRequestKindJoin &&
			s.recordsOnboardingEnabled() && proposals < accessRequestProposalLimit {
			proposals++
			p := s.recordsAccountFor(r.Context(), &reqs[i])
			j.Proposed = &p
		}
		out.Requests = append(out.Requests, *j)
	}
	if err := s.withEdits(r.Context(), out.Requests); err != nil {
		s.logger.Error(logging.DestinationHTTP, "Failed to read access request edits", "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not list the requests.")
		return
	}
	out.CanApprove = s.recordsOnboardingEnabled() || (s.placementdReady(r.Context()) &&
		s.placementAPIVersion(r.Context()) >= htcondor.PlacementdAPIVersionDirectory)
	out.Directory = s.accountDirectory
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, out)
}

// pendingAccessRequest loads request id for a decision, writing the error
// response when it does not exist or is no longer pending.
func (s *Handler) pendingAccessRequest(w http.ResponseWriter, r *http.Request, id int64) (*placementAccessRequest, bool) {
	req, err := s.placementOnboard.requests.get(r.Context(), id)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Could not read the request.")
		return nil, false
	}
	if req == nil {
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("No access request #%d.", id))
		return nil, false
	}
	if req.Status != accessRequestPending {
		s.writeError(w, http.StatusConflict, fmt.Sprintf("Access request #%d is already %s.", id, req.Status))
		return nil, false
	}
	return req, true
}

// sessionAdmin is the signed-in admin's username. requireAdmin has already
// checked there is a session.
func (s *Handler) sessionAdmin(r *http.Request) string {
	if session, ok := s.getSessionFromRequest(r); ok {
		return session.Username
	}
	return ""
}

// accessRequestComment is the directory change comment for an approval of
// request id, with the admin's own comment after it.
func accessRequestComment(id int64, comment string) string {
	c := fmt.Sprintf("access request #%d", id)
	if comment != "" {
		c += ": " + comment
	}
	return c
}

// placementIdentityExistsBody is the 409 an approval answers when the
// identity is already in the directory; the UI offers "mark resolved".
type placementIdentityExistsBody struct {
	Error          string `json:"error"`
	Message        string `json:"message"`
	Code           int    `json:"code"`
	IdentityExists bool   `json:"identity_exists"`
}

func (s *Handler) writeIdentityExists(w http.ResponseWriter, identity string) {
	s.writeJSON(w, http.StatusConflict, placementIdentityExistsBody{
		Error:          http.StatusText(http.StatusConflict),
		Message:        fmt.Sprintf("The identity %s is already in the directory.", identity),
		Code:           http.StatusConflict,
		IdentityExists: true,
	})
}

func (s *Handler) approvePlacementAccessRequest(w http.ResponseWriter, r *http.Request, id int64) {
	if s.recordsOnboardingEnabled() {
		body, in, comment, ok := s.decodeApproval(w, r, func(msg string) {
			s.auditApprovalRefused(r, accessActor{Name: s.sessionAdmin(r), Role: "admin"}, id, "", "", msg)
		})
		if !ok {
			return
		}
		s.approveRecordsAccessRequest(w, r, id, body, in, comment)
		return
	}
	if !s.placementdReady(r.Context()) {
		s.writeError(w, http.StatusServiceUnavailable, s.placementUnavailable(
			"No condor_placementd is available. Set PLACEMENTD_ADDRESS_FILE or run one in the pool."))
		return
	}
	if v := s.placementAPIVersion(r.Context()); v < htcondor.PlacementdAPIVersionDirectory {
		s.writeError(w, http.StatusNotImplemented, fmt.Sprintf(
			"This placementd does not support directory management (API version %d; %d is required).",
			v, htcondor.PlacementdAPIVersionDirectory))
		return
	}

	body, in, comment, ok := s.decodeApproval(w, r, nil)
	if !ok {
		return
	}
	account := in.account

	req, ok := s.pendingAccessRequest(w, r, id)
	if !ok || !s.checkRevision(w, req, body.Revision) {
		return
	}
	ctx := placementContext(r)

	// An identity already in the directory (onboarded some other way) is
	// not created again; the admin marks the request resolved instead.
	found, err := s.placementd.Query(ctx, htcondor.PlacementQuery{
		TargetType: htcondor.PlacementTargetIdentity, Key: req.Identity, Limit: 1,
	})
	if err != nil {
		s.writePlacementAdminError(w, "look up the identity", err, nil)
		return
	}
	for _, o := range found {
		if o.Identity != nil {
			s.writeIdentityExists(w, req.Identity)
			return
		}
	}
	accounts, err := s.placementd.Query(ctx, htcondor.PlacementQuery{
		TargetType: htcondor.PlacementTargetAccount, Key: account, Limit: 1,
	})
	if err != nil {
		s.writePlacementAdminError(w, "look up the account", err, nil)
		return
	}
	var existing *htcondor.PlacementAccount
	for _, o := range accounts {
		if o.Account != nil {
			existing = o.Account
		}
	}
	// Another identity's account is shared from now on; that takes the
	// admin's say-so, given with what the account holds in front of them.
	if existing != nil && !body.AttachToExisting {
		acct, _ := placementObjectJSON(htcondor.PlacementObject{Account: existing}).(placementAccountJSON)
		s.writeJSON(w, http.StatusConflict, placementAccountExistsBody{
			Error: http.StatusText(http.StatusConflict),
			Message: fmt.Sprintf("The account %s already exists, with %d identities. Confirm attaching this identity to it.",
				existing.Name, len(existing.Identities)),
			Code:          http.StatusConflict,
			AccountExists: true,
			Account:       &acct,
		})
		return
	}

	ops := accessRequestApproveOps(req, in, existing != nil)

	admin := s.sessionAdmin(r)
	dryRun := body.DryRun || placementDryRun(r)
	store := s.placementOnboard.requests
	// Held while the directory changes, so it cannot be withdrawn or
	// denied under the admin. A dry run changes nothing and holds nothing.
	if !dryRun {
		if _, err := store.beginApproval(r.Context(), id, admin, revisionOf(body.Revision)); !s.writeDecisionError(w, id, err) {
			return
		}
	}
	opts := htcondor.PlacementEditOptions{
		DryRun:     dryRun,
		OnBehalfOf: admin,
		Comment:    accessRequestComment(id, comment),
	}
	results, err := s.placementd.Edit(ctx, ops, opts)
	out := make([]placementEditResultJSON, 0, len(results))
	for _, res := range results {
		out = append(out, placementEditResultJSON{
			Index: res.Index, ID: res.ID, Version: res.Version,
			Warning: res.Warning, ErrorCode: res.ErrorCode, Error: res.ErrorString,
		})
	}
	s.logger.Info(logging.DestinationSecurity, "Access request approval",
		"admin", admin, "request", id, "identity", req.Identity, "account", account,
		"operations", len(ops), "dry_run", dryRun, "error", err)
	if !dryRun {
		s.auditPlacementChangeset(r, admin, ops, results, opts.Comment, err, map[string]any{
			"AccessRequest": id, "Identity": req.Identity, "Account": account,
		})
	}
	if err != nil {
		// Nothing was granted: the request is pending again.
		if !dryRun {
			if aerr := store.abandonApproval(context.WithoutCancel(r.Context()), id); aerr != nil {
				s.logger.Error(logging.DestinationHTTP, "Could not return an access request to pending", "request", id, "error", aerr)
			}
		}
		var perr *htcondor.PlacementError
		identityOp := len(ops) - 1
		if errors.As(err, &perr) && perr.Code == htcondor.PlacementErrDuplicate &&
			identityOp < len(results) && results[identityOp].ErrorCode == htcondor.PlacementErrDuplicate {
			s.writeIdentityExists(w, req.Identity)
			return
		}
		s.writePlacementAdminError(w, "approve the request", err, out)
		return
	}
	resp := placementApproveResponse{
		placementBatchResponse: placementBatchResponse{Committed: !dryRun, DryRun: dryRun, Results: out},
	}
	if dryRun {
		s.writeJSON(w, http.StatusOK, resp)
		return
	}

	decided, err := store.finishApproval(context.WithoutCancel(r.Context()), id, placementAccessDecision{
		By:          admin,
		Note:        comment,
		Account:     account,
		ChangesetID: s.placementChangesetID(r, results, len(ops)-1),
	})
	if err != nil {
		// The directory change committed; only the bookkeeping is off.
		s.logger.Warn(logging.DestinationHTTP, "Approved an access request the directory now reflects, but could not record it",
			"request", id, "error", err)
	}
	resp.Request = s.accessRequestJSON(decided)
	s.writeJSON(w, http.StatusOK, resp)
}

// decodeApproval reads and checks an approval's body, writing the error
// response when it is refused.
func (s *Handler) decodeApproval(w http.ResponseWriter, r *http.Request, refused func(msg string)) (placementApproveBody, approveInput, string, bool) {
	setBodyLimit(w, r, 1<<16)
	badRequest := func(msg string) {
		if refused != nil {
			refused(msg)
		}
		s.writeError(w, http.StatusBadRequest, msg)
	}
	var body placementApproveBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		badRequest(fmt.Sprintf("Invalid request body: %v", err))
		return body, approveInput{}, "", false
	}
	account := strings.TrimSpace(body.Account)
	if account == "" {
		badRequest("account is required")
		return body, approveInput{}, "", false
	}
	if err := s.checkPlacementAccountName(account); err != nil {
		badRequest(capitalize(err.Error()) + ".")
		return body, approveInput{}, "", false
	}
	comment, err := cleanAccessRequestText("comment", body.Comment)
	if err != nil {
		badRequest(capitalize(err.Error()) + ".")
		return body, approveInput{}, "", false
	}
	var expires any
	if len(body.ExpiresAt) > 0 && strings.TrimSpace(string(body.ExpiresAt)) != "null" {
		expires, err = placementFieldValue(placementFieldSpec{attr: "ExpiresAt", kind: placementFieldTime}, body.ExpiresAt)
		if err != nil {
			badRequest("expires_at " + err.Error())
			return body, approveInput{}, "", false
		}
		if t, ok := expires.(time.Time); ok && !t.After(time.Now()) {
			badRequest("expires_at is in the past")
			return body, approveInput{}, "", false
		}
	}
	return body, approveInput{
		account:        account,
		authorizations: trimmedStrings(body.Authorizations),
		projects:       trimmedStrings(body.Projects),
		defaultProject: strings.TrimSpace(body.DefaultProject),
		expires:        expires,
		displayName:    strings.TrimSpace(body.DisplayName),
	}, comment, true
}

// approveInput is an approval's account and grants.
type approveInput struct {
	account        string
	authorizations []string
	projects       []string
	defaultProject string
	expires        any
	displayName    string
}

// accessRequestApproveOps is the batch that onboards req's identity: the
// account created when it does not exist, then the identity, keyed by the
// request's identity, mapped to it. An existing account is never changed:
// its grants are those of every identity mapped to it, and they are
// changed on the directory page, where that is visible. The identity is
// always the last operation.
func accessRequestApproveOps(req *placementAccessRequest, in approveInput, accountExists bool) []htcondor.PlacementOp {
	var ops []htcondor.PlacementOp
	if !accountExists {
		fields := map[string]any{
			"Name":           in.account,
			"Authorizations": nonNilStrings(in.authorizations),
			"Projects":       nonNilStrings(in.projects),
		}
		if in.defaultProject != "" {
			fields["DefaultProject"] = in.defaultProject
		}
		ops = append(ops, htcondor.PlacementOp{
			Operation: htcondor.PlacementOpCreate, TargetType: htcondor.PlacementTargetAccount, Fields: fields,
		})
	}
	identity := map[string]any{
		"Identity": req.Identity,
		"Account":  in.account,
	}
	if in.expires != nil {
		identity["ExpiresAt"] = in.expires
	}
	if in.displayName != "" {
		identity["DisplayName"] = in.displayName
	}
	ops = append(ops, htcondor.PlacementOp{
		Operation: htcondor.PlacementOpCreate, TargetType: htcondor.PlacementTargetIdentity, Fields: identity,
	})
	return ops
}

func trimmedStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// placementChangesetID is the change set a committed approval made, or 0
// when it cannot be told: a ChangesetId on a result, else the identity's
// newest history entry, provided that entry is the one the batch wrote.
func (s *Handler) placementChangesetID(r *http.Request, results []htcondor.PlacementEditResult, identityOp int) int64 {
	for _, res := range results {
		if res.Ad == nil {
			continue
		}
		if v, ok := res.Ad.EvaluateAttrInt("ChangesetId"); ok && v > 0 {
			return v
		}
	}
	if identityOp < 0 || identityOp >= len(results) || results[identityOp].ID == "" {
		return 0
	}
	created := results[identityOp]
	objs, err := s.placementd.Query(placementContext(r), htcondor.PlacementQuery{
		TargetType: htcondor.PlacementTargetModification, EntityID: created.ID, Limit: 1,
	})
	if err != nil {
		s.logger.Debug(logging.DestinationHTTP, "Could not read the approval's change set", "error", err)
		return 0
	}
	for _, o := range objs {
		if m := o.Modification; m != nil && m.EntityID == created.ID && (created.Version == 0 || m.ID == created.Version) {
			return m.ChangesetID
		}
	}
	return 0
}

func (s *Handler) denyPlacementAccessRequest(w http.ResponseWriter, r *http.Request, id int64) {
	setBodyLimit(w, r, 1<<14)
	var body struct {
		Reason string `json:"reason"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	reason, err := cleanAccessRequestText("reason", body.Reason)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	if reason == "" {
		s.writeError(w, http.StatusBadRequest, "A reason is required.")
		return
	}
	if _, ok := s.pendingAccessRequest(w, r, id); !ok {
		return
	}
	admin := s.sessionAdmin(r)
	req, err := s.placementOnboard.requests.decide(r.Context(), id, placementAccessDecision{
		Status: accessRequestDenied, By: admin, Note: reason,
	})
	if !s.writeDecisionError(w, id, err) {
		return
	}
	s.logger.Info(logging.DestinationSecurity, "Access request denied",
		"admin", admin, "request", id, "identity", req.Identity)
	s.auditAccessRequest(r, admin, id, req.Identity, "", "denied")
	s.writeJSON(w, http.StatusOK, s.accessRequestJSON(req))
}

// resolvePlacementAccessRequest marks a request approved without changing
// the directory, for an identity that was given access some other way. It
// checks the placementd: the identity must have access now.
func (s *Handler) resolvePlacementAccessRequest(w http.ResponseWriter, r *http.Request, id int64) {
	records := s.recordsOnboardingEnabled()
	if !records && !s.placementdReady(r.Context()) {
		s.writeError(w, http.StatusServiceUnavailable, s.placementUnavailable(
			"No condor_placementd is available. Set PLACEMENTD_ADDRESS_FILE or run one in the pool."))
		return
	}
	setBodyLimit(w, r, 1<<14)
	var body struct {
		Comment string `json:"comment"`
	}
	raw, ok := s.decodeOptionalPlacementObject(w, r)
	if !ok {
		return
	}
	if c, present := raw["comment"]; present {
		if err := json.Unmarshal(c, &body.Comment); err != nil {
			s.writeError(w, http.StatusBadRequest, "comment must be a string")
			return
		}
		delete(raw, "comment")
	}
	if len(raw) > 0 {
		s.writeError(w, http.StatusBadRequest, "resolving takes only comment")
		return
	}
	comment, err := cleanAccessRequestText("comment", body.Comment)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, capitalize(err.Error())+".")
		return
	}
	req, ok := s.pendingAccessRequest(w, r, id)
	if !ok {
		return
	}
	var account string
	if records {
		// On the records: the identity must map to an account now.
		info, err := s.lookupUserrecAccount(r.Context(), req.Identity)
		if userrecUnanswered(err) {
			s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the account records: %v", err))
			return
		}
		if err != nil {
			s.writeError(w, http.StatusConflict, fmt.Sprintf("The identity %s does not have access yet.", req.Identity))
			return
		}
		account = info.Account
	} else {
		users, err := s.placementd.QueryUsers(placementContext(r), req.Identity)
		if err != nil {
			s.writePlacementError(w, "look up the identity", err)
			return
		}
		var user *htcondor.PlacementUser
		for i := range users {
			if users[i].UserName == req.Identity {
				user = &users[i]
			}
		}
		if user == nil || !user.Authorized ||
			(!user.MappingExpiration.IsZero() && user.MappingExpiration.Before(time.Now())) {
			s.writeError(w, http.StatusConflict, fmt.Sprintf("The identity %s does not have access yet.", req.Identity))
			return
		}
		account = user.APUserID
	}
	admin := s.sessionAdmin(r)
	decided, err := s.placementOnboard.requests.decide(r.Context(), id, placementAccessDecision{
		Status: accessRequestApproved, By: admin, Note: comment, Account: account,
	})
	if !s.writeDecisionError(w, id, err) {
		return
	}
	s.logger.Info(logging.DestinationSecurity, "Access request marked resolved",
		"admin", admin, "request", id, "identity", req.Identity, "account", account)
	s.auditAccessRequest(r, admin, id, req.Identity, account, "resolved")
	s.writeJSON(w, http.StatusOK, s.accessRequestJSON(decided))
}

// revisionOf is the revision an approval names, or anyRevision.
func revisionOf(rev *int64) int64 {
	if rev == nil {
		return anyRevision
	}
	return *rev
}

// checkRevision writes a 409 and returns false when rev is given and req
// was edited since it.
func (s *Handler) checkRevision(w http.ResponseWriter, req *placementAccessRequest, rev *int64) bool {
	if rev != nil && *rev != req.Revision {
		s.writeStale(w, req.ID)
		return false
	}
	return true
}

func (s *Handler) writeStale(w http.ResponseWriter, id int64) {
	s.writeError(w, http.StatusConflict, fmt.Sprintf(
		"Access request #%d was changed since you opened it. Reload it and review it again.", id))
}

// writeDecisionError writes the response for a failed decide and reports
// whether there was no failure.
func (s *Handler) writeDecisionError(w http.ResponseWriter, id int64, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, sql.ErrNoRows):
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("No access request #%d.", id))
	case errors.Is(err, errAccessRequestNotPending):
		s.writeError(w, http.StatusConflict, fmt.Sprintf("Access request #%d was decided or withdrawn meanwhile.", id))
	case errors.Is(err, errAccessRequestStale):
		s.writeStale(w, id)
	default:
		s.logger.Error(logging.DestinationHTTP, "Failed to record an access request decision", "request", id, "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not record the decision.")
	}
	return false
}

// sweepPlacementAccessRequests gives back requests whose approval was
// interrupted, and deletes approved, denied and withdrawn requests older
// than the retention: they hold the requester's provider subject, name,
// email and note, which are not needed once the request is settled.
func (s *Handler) sweepPlacementAccessRequests(ctx context.Context) {
	store := s.placementOnboard.requests
	if store == nil {
		return
	}
	if n, err := store.releaseStaleApprovals(ctx); err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not release interrupted approvals", "error", err)
	} else if n > 0 {
		s.logger.Info(logging.DestinationHTTP, "Released interrupted access request approvals", "count", n)
	}
	n, err := store.deleteClosedBefore(ctx, store.now().Add(-s.placementOnboard.requestRetention))
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not delete old access requests", "error", err)
		return
	}
	if n > 0 {
		s.logger.Info(logging.DestinationHTTP, "Deleted old access requests", "count", n,
			"retention", s.placementOnboard.requestRetention)
	}
}

// auditAccessRequest records an administrator's decision on an access
// request that changed no directory entry. An approval that did is a
// placement changeset.
func (s *Handler) auditAccessRequest(r *http.Request, admin string, id int64, identity, account, decision string) {
	e := s.appEvent(r, audit.AppPlacementAccessRequest, admin, audit.OutcomeSuccess)
	e.Subject = strconv.FormatInt(id, 10)
	e.Target = account
	e.Details = map[string]any{"Decision": decision, "Identity": identity}
	s.recordApp(r.Context(), e)
}

// placementEditRequestBody is POST .../requests/{id}/edit: the values the
// request's approval starts from, replacing those in force. The requester's
// own values are kept as they were.
type placementEditRequestBody struct {
	// Revision is the request's revision the edit was made from.
	Revision       *int64    `json:"revision"`
	Projects       *[]string `json:"projects"`
	DefaultProject string    `json:"default_project"`
	// Account is the access point account; "" leaves it to the proposal.
	Account string `json:"account"`
	// OsUser is as an approval's, on the records only.
	OsUser         string `json:"os_user"`
	OsUserVerified bool   `json:"os_user_verified"`
	Comment        string `json:"comment"`
}

// editPlacementAccessRequest records an administrator's edit of a pending
// request, checked as an approval checks the same values.
func (s *Handler) editPlacementAccessRequest(w http.ResponseWriter, r *http.Request, id int64) {
	ctx := r.Context()
	admin := s.sessionAdmin(r)
	setBodyLimit(w, r, 1<<14)
	var body placementEditRequestBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return
	}
	if body.Revision == nil {
		s.writeError(w, http.StatusBadRequest, "revision is required: the request's revision the edit was made from.")
		return
	}
	if body.Projects == nil {
		s.writeError(w, http.StatusBadRequest, "projects is required.")
		return
	}
	req, ok := s.pendingAccessRequest(w, r, id)
	if !ok || !s.checkRevision(w, req, body.Revision) {
		return
	}
	refused := func(msg string) {
		s.auditAccessRequestEdit(r, admin, req, nil, msg)
		s.writeError(w, http.StatusBadRequest, msg)
	}
	projects, err := cleanAccessRequestProjects(*body.Projects)
	if err != nil {
		refused(capitalize(err.Error()) + ".")
		return
	}
	comment, err := cleanAccessRequestText("comment", body.Comment)
	if err != nil {
		refused(capitalize(err.Error()) + ".")
		return
	}
	c := approvalChoice{
		account:        strings.TrimSpace(body.Account),
		osUser:         strings.TrimSpace(body.OsUser),
		osUserVerified: body.OsUserVerified,
		projects:       projects,
		defaultProject: strings.TrimSpace(body.DefaultProject),
	}
	if s.recordsOnboardingEnabled() {
		if msg := s.checkApprovalChoice(ctx, &c); msg != "" {
			refused(msg)
			return
		}
		if err := s.osUserChoiceRefusal(ctx, req, c.osUser, c.osUserVerified); err != nil {
			if !errors.Is(err, errOsUserRefused) {
				s.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the generic account pool: %v", err))
				return
			}
			refused(capitalize(strings.TrimPrefix(err.Error(), errOsUserRefused.Error()+": ")) + ".")
			return
		}
	} else {
		// The placementd's approval names no OS account.
		if c.osUser != "" || c.osUserVerified {
			refused("The Unix account is chosen only when approvals write the account records.")
			return
		}
		if c.account != "" {
			if err := s.checkPlacementAccountName(c.account); err != nil {
				refused(capitalize(err.Error()) + ".")
				return
			}
		}
		if c.defaultProject != "" && !containsFold(c.projects, c.defaultProject) {
			c.projects = append(c.projects, c.defaultProject)
		}
	}
	if c.osUser == "" || c.osUser == OsUserPoolValue {
		// Only a named account is confirmed.
		c.osUserVerified = false
	}
	edited, e, err := s.placementOnboard.requests.edit(ctx, id, *body.Revision, admin, accessRequestValues{
		Projects:       c.projects,
		DefaultProject: c.defaultProject,
		Account:        c.account,
		OsUser:         c.osUser,
		OsUserVerified: c.osUserVerified,
		Comment:        comment,
	})
	if !s.writeDecisionError(w, id, err) {
		return
	}
	if e != nil {
		s.logger.Info(logging.DestinationSecurity, "Access request edited",
			"admin", admin, "request", id, "identity", edited.Identity, "revision", e.Revision,
			"changed", e.Before.changedFields(e.After))
		s.auditAccessRequestEdit(r, admin, edited, e, "")
	}
	out := []placementAccessRequestJSON{*s.accessRequestJSON(edited)}
	if err := s.withEdits(ctx, out); err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Could not read an access request's edits", "request", id, "error", err)
	}
	s.writeJSON(w, http.StatusOK, out[0])
}

// auditAccessRequestEdit records an edit of request req: e, with the
// fields it changed before and after, or, when e is nil, a refusal and
// why.
func (s *Handler) auditAccessRequestEdit(r *http.Request, admin string, req *placementAccessRequest, e *accessRequestEdit, why string) {
	details := map[string]any{"AccessRequest": req.ID, "Decision": "edit", "Directory": s.accountDirectory}
	outcome, reason := audit.OutcomeDenied, why
	target := req.values().Account
	if e != nil {
		outcome, reason = audit.OutcomeSuccess, "edit"
		changed := e.Before.changedFields(e.After)
		before, after := map[string]any{}, map[string]any{}
		for _, f := range changed {
			before[f] = e.Before.field(f)
			after[f] = e.After.field(f)
		}
		details["Revision"] = e.Revision
		details["Changed"] = changed
		details["Before"] = before
		details["After"] = after
		target = e.After.Account
	}
	ev := s.appEvent(r, audit.AppPlacementAccessRequest, admin, outcome)
	ev.Subject = req.Identity
	ev.Target = target
	ev.Reason = reason
	ev.Details = details
	s.recordApp(r.Context(), ev)
}
