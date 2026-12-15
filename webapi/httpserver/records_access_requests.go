package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// Access requests on the schedd's records (HTTP_API_ACCOUNT_DIRECTORY =
// records).
//
// Filing is unchanged: the request lives in this server's database. An
// approval writes, in order, each step audited:
//
//  1. the owner record, created with _htc_SignInIdentities (the request's
//     identity), OsUser, _htc_DefaultProject and _htc_ProvisionalExpires --
//     refused when the record exists, unless the administrator chose to
//     attach the identity to it;
//  2. the provisional access membership with its expiry;
//  3. the project memberships (_htc_Members, compare-and-set).
//
// The request is approved when all three committed. A failure after step 1
// leaves the record disabled and the request back in pending, with the
// error shown.
//
// The OS account, in order of preference: the one the administrator named;
// the site account the local identity strategies find for the sign-in; a
// generic account from the pool (generic_os_users.go).

// recordsOnboardingEnabled reports whether onboarding -- onboarding
// sessions, access requests and their approval -- runs on the records: the
// records are the account directory, there is a schedd, and this is not a
// multi-AP server.
func (h *Handler) recordsOnboardingEnabled() bool {
	return h.multi == nil && h.accountDirectory == AccountDirectoryRecords &&
		h.placementRecords() != nil && h.placementOnboard.requests != nil
}

// onboardingEnabled reports whether onboarding sessions and access requests
// are served, by the placementd or on the records.
func (h *Handler) onboardingEnabled(ctx context.Context) bool {
	return h.recordsOnboardingEnabled() || h.placementOnboardingEnabled(ctx)
}

// recordsProposal is GET .../requests/{id}/proposal: what the approval form
// offers for a request on the records.
type recordsProposal struct {
	// SiteAccount is the local account the identity strategies find for
	// the sign-in, when there is one.
	SiteAccount string `json:"site_account,omitempty"`
	// Account is the AP account (User) proposed: the site account in
	// UID_DOMAIN, else the one suggested from the identity.
	Account string `json:"account,omitempty"`
	// OsUser is the OS account proposed: the site account, or "pool".
	OsUser string `json:"os_user"`
	// ExistingAccount is set when a record for Account exists already.
	ExistingAccount bool `json:"existing_account"`
	// Pool is the generic account pool, when one is configured.
	Pool *genericPoolState `json:"pool,omitempty"`
	// PoolError says why the pool could not be read.
	PoolError string `json:"pool_error,omitempty"`
	// ProvisionalExpiresAt is the default expiry; ProvisionalMaxExpiresAt
	// the latest allowed now.
	ProvisionalExpiresAt    time.Time `json:"provisional_expires_at"`
	ProvisionalMaxExpiresAt time.Time `json:"provisional_max_expires_at"`
	ProvisionalGroup        string    `json:"provisional_group"`
}

// siteAccountFor is the local account the configured local strategies map
// req's sign-in to, or "".
func (h *Handler) siteAccountFor(ctx context.Context, req *placementAccessRequest) string {
	if h.localIdentity == nil || !h.localIdentity.mapsAccount() || req.IDPSubject == "" {
		return ""
	}
	account, _, _, err := h.localIdentity.resolveWithHint(ctx, req.IDPSubject, nil, "")
	if err != nil {
		return ""
	}
	return account
}

// accessRequestProposed is the account an approval of a pending request
// would create or attach to, as the approval form proposes it: shown with
// the request in the administrators' list.
type accessRequestProposed struct {
	// Account is the AP account; "" when none can be suggested.
	Account string `json:"account,omitempty"`
	// OsUser is the site account, "pool" for a generic account, or ""
	// when the approver must name one.
	OsUser string `json:"os_user"`
	// SiteAccount is the local account the identity strategies find.
	SiteAccount string `json:"site_account,omitempty"`
	// ExistingAccount is set when Account's record exists already: the
	// approval attaches the identity to it.
	ExistingAccount bool `json:"existing_account"`
}

// accessRequestProposalLimit is the most pending requests a listing
// proposes an account for: each costs a lookup of the site account and of
// the owner record.
const accessRequestProposalLimit = 50

// recordsAccountFor proposes the account for req: the site account in
// UID_DOMAIN, else the one suggested from the identity, and the OS account
// -- the site account, else a generic one when there is a pool.
func (h *Handler) recordsAccountFor(ctx context.Context, req *placementAccessRequest) accessRequestProposed {
	var p accessRequestProposed
	if h.genericOS.configured() {
		p.OsUser = OsUserPoolValue
	}
	if site := h.siteAccountFor(ctx, req); site != "" {
		p.SiteAccount, p.OsUser = site, site
		if h.uidDomain != "" {
			p.Account = site + "@" + h.uidDomain
		}
	}
	if p.Account == "" {
		p.Account = h.suggestedPlacementAccount(req.Identity)
	}
	// An administrator's edit of the request chose these.
	if e := req.Edited; e != nil {
		if e.Account != "" {
			p.Account = e.Account
		}
		if e.OsUser != "" {
			p.OsUser = e.OsUser
		}
	}
	if p.Account != "" {
		if rec, err := h.ownerRecord(ctx, p.Account); err == nil && rec != nil {
			p.ExistingAccount = true
		}
	}
	return p
}

func (h *Handler) recordsProposalFor(ctx context.Context, req *placementAccessRequest) recordsProposal {
	now := h.access.clock()
	a := h.recordsAccountFor(ctx, req)
	p := recordsProposal{
		SiteAccount:             a.SiteAccount,
		Account:                 a.Account,
		OsUser:                  a.OsUser,
		ExistingAccount:         a.ExistingAccount,
		ProvisionalGroup:        h.access.provisionalGroup,
		ProvisionalExpiresAt:    now.Add(h.access.defaultDuration).UTC().Truncate(time.Second),
		ProvisionalMaxExpiresAt: now.Add(h.access.maxDuration).UTC().Truncate(time.Second),
	}
	if h.genericOS.configured() {
		free, state, err := h.genericFreeList(ctx)
		if err != nil {
			p.PoolError = err.Error()
		} else {
			if len(free) > 200 {
				free = free[:200]
			}
			state.FreeNames = free
			p.Pool = &state
		}
	}
	return p
}

// OsUserPoolValue is the approval os_user that asks for a generic account.
const OsUserPoolValue = "pool"

// ownerRecord reads account's owner record from the schedd, or nil.
func (h *Handler) ownerRecord(ctx context.Context, account string) (*htcondor.UserRecord, error) {
	records := h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	recs, err := records.QueryUserRecords(htcondor.WithDaemonCredential(ctx, "access approval: owner record"),
		&htcondor.UserRecordQueryOptions{Constraint: "User == " + htcondor.QuoteClassAdString(account)})
	if err != nil {
		return nil, err
	}
	for i := range recs {
		if recs[i].User == account || (recs[i].Ad != nil && recordString(recs[i], "User") == account) {
			return &recs[i], nil
		}
	}
	return nil, nil
}

func recordString(r htcondor.UserRecord, attr string) string {
	if r.Ad == nil {
		return ""
	}
	v, _ := r.Ad.EvaluateAttrString(attr)
	return v
}

// accountProtected says why an approval may not create or attach to
// account, or "": the reserved accounts and SCIM's protected users.
func (h *Handler) accountProtected(ctx context.Context, account string) string {
	if err := h.checkPlacementAccountName(account); err != nil {
		return err.Error()
	}
	if id, ok := strings.CutSuffix(account, "@"+h.scimDomain()); ok && h.scimDomain() != "" {
		if why := h.scimProtected(ctx, id); why != "" {
			return "account " + account + " is protected: " + why
		}
	}
	return ""
}

// recordsApproval is an approval on the records.
type recordsApproval struct {
	account string
	osUser  string
	// by is the approver as creatorStamp writes it, for the creation and
	// approval metadata.
	by string
	// osUserVerified is the administrator's confirmation that osUser,
	// named by them, is this person's own account.
	osUserVerified bool
	attach         bool
	levels         []string
	projects       []string
	defaultProject string
	expires        time.Time
}

// approveRecordsAccessRequest is the records half of
// approvePlacementAccessRequest.
func (h *Handler) approveRecordsAccessRequest(w http.ResponseWriter, r *http.Request, id int64, body placementApproveBody, in approveInput, comment string) {
	req, ok := h.pendingAccessRequest(w, r, id)
	if !ok || !h.checkRevision(w, req, body.Revision) {
		return
	}
	ctx := r.Context()
	a, msg := h.recordsApprovalFrom(ctx, body, in)
	if msg != "" {
		h.auditApprovalRefused(r, accessActor{Name: h.sessionAdmin(r), Role: "admin"}, id, req.Identity, a.account, msg)
		h.writeError(w, http.StatusBadRequest, msg)
		return
	}
	h.executeRecordsApproval(w, r, id, req, a, accessActor{Name: h.sessionAdmin(r), Role: "admin"}, comment,
		body.DryRun || placementDryRun(r), revisionOf(body.Revision))
}

// executeRecordsApproval writes an approval a checked: by an administrator
// (approveRecordsAccessRequest) or a project lead (handlers_projects.go).
// revision is the request's revision the approval was made from, or
// anyRevision.
func (h *Handler) executeRecordsApproval(w http.ResponseWriter, r *http.Request, id int64, req *placementAccessRequest,
	a recordsApproval, by accessActor, comment string, dryRun bool, revision int64) {
	ctx := r.Context()
	admin := by.Name
	a.by = creatorStamp(by.Role, by.Name)
	refused := func(why string) { h.auditApprovalRefused(r, by, id, req.Identity, a.account, why) }

	// The identity must not be mapped already: onboarded some other way,
	// the administrator marks the request resolved instead.
	if _, err := h.lookupUserrecAccount(ctx, req.Identity); err == nil || userrecStops(err) {
		refused("the identity is already mapped to an account")
		h.writeIdentityExists(w, req.Identity)
		return
	} else if userrecUnanswered(err) {
		refused("could not read the owner records: " + err.Error())
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the owner records: %v", err))
		return
	}
	existing, err := h.ownerRecord(ctx, a.account)
	if err != nil {
		refused("could not read the owner records: " + err.Error())
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the owner records: %v", err))
		return
	}
	if existing != nil && !a.attach {
		refused("the account exists and attaching was not confirmed")
		h.writeJSON(w, http.StatusConflict, map[string]any{
			"error":          http.StatusText(http.StatusConflict),
			"message":        fmt.Sprintf("The account %s already exists. Confirm attaching this identity to it.", a.account),
			"code":           http.StatusConflict,
			"account_exists": true,
			"account":        map[string]any{"name": a.account, "identities": recattrs.Identities(existing.Ad), "enabled": !existing.IsDisabled()},
		})
		return
	}
	if dryRun {
		h.writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "committed": false,
			"proposal": h.recordsProposalFor(ctx, req), "attach": existing != nil})
		return
	}

	store := h.placementOnboard.requests
	if _, err := store.beginApproval(ctx, id, admin, revision); !h.writeDecisionError(w, id, err) {
		return
	}
	fail := func(status int, msg string, created bool) {
		if created {
			off := false
			if _, err := h.placementRecords().UpdateUserRecord(htcondor.WithDaemonCredential(context.WithoutCancel(ctx), "access approval: undo"),
				htcondor.UserRecordOwner, a.account, &off,
				htcondor.UserRecordAttrs{"DisableReason": "Access approval did not complete"}); err != nil {
				h.logger.Error(logging.DestinationHTTP, "Could not disable the record of an approval that did not complete",
					"account", a.account, "error", err)
			}
		}
		if err := store.abandonApproval(context.WithoutCancel(ctx), id); err != nil {
			h.logger.Error(logging.DestinationHTTP, "Could not return an access request to pending", "request", id, "error", err)
		}
		refused(msg)
		h.writeError(w, status, msg)
	}

	osUser, created, err := h.writeApprovalRecord(ctx, req, a, existing)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, errPoolExhausted), errors.Is(err, errNotFree), errors.Is(err, errRecordExists):
			status = http.StatusConflict
		case errors.Is(err, errNoPool), errors.Is(err, errOsUserRefused):
			status = http.StatusBadRequest
		}
		fail(status, fmt.Sprintf("Could not write the owner record: %v", err), created)
		return
	}
	h.auditApprovalStep(r, admin, id, req.Identity, a.account, "record",
		map[string]any{"OsUser": osUser, "Attached": existing != nil, "OsUserVerified": a.osUserVerified, "Role": by.Role})

	if h.access.enabled {
		if _, err := h.grantAccessForProjects(ctx, by, h.access.provisionalGroup, a.account, a.expires,
			fmt.Sprint(id), a.projects); err != nil {
			fail(http.StatusBadGateway, fmt.Sprintf("Could not grant provisional access: %v", err), created)
			return
		}
	}
	for _, p := range a.projects {
		if err := h.addProjectMember(ctx, p, a.account, a.by); err != nil {
			fail(http.StatusBadGateway, fmt.Sprintf("Could not add the account to project %s: %v", p, err), created)
			return
		}
	}
	if len(a.projects) > 0 {
		h.auditApprovalStep(r, admin, id, req.Identity, a.account, "projects", map[string]any{"Projects": a.projects, "Role": by.Role})
	}
	decided, err := store.finishApproval(context.WithoutCancel(ctx), id, placementAccessDecision{By: admin, Note: comment, Account: a.account})
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Approved an access request the records now reflect, but could not record it",
			"request", id, "error", err)
	}
	h.logger.Info(logging.DestinationSecurity, "Access request approved on the records",
		"admin", admin, "request", id, "identity", req.Identity, "account", a.account, "os_user", osUser,
		"attached", existing != nil, "projects", a.projects)
	j := h.accessRequestJSON(decided)
	if by.Role != "admin" {
		j = j.forLead()
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"committed": true, "account": a.account, "os_user": osUser, "request": j,
	})
}

// approvalChoice is what an administrator chooses for a request's
// approval: in the approval itself, or ahead of it in an edit of the
// request. Both are checked by checkApprovalChoice.
type approvalChoice struct {
	// account is "" in an edit that leaves it to the proposal.
	account string
	// osUser is a name, OsUserPoolValue, or "" for the proposal's.
	osUser         string
	osUserVerified bool
	projects       []string
	defaultProject string
}

// checkApprovalChoice checks c as an approval on the records does, and
// adds the default project to the projects. It returns a message for a
// 400, or "". Whether a named OS account may be assigned to the person is
// checked when it is (namedOsUserRefusal).
func (h *Handler) checkApprovalChoice(ctx context.Context, c *approvalChoice) string {
	for _, p := range append(slices.Clone(c.projects), c.defaultProject) {
		if p != "" && sanitizePlacementProject(p) != p {
			return fmt.Sprintf("%q is not a project name (letters, digits, _ and -, at most 64).", p)
		}
	}
	if c.defaultProject != "" && !slices.Contains(c.projects, c.defaultProject) {
		c.projects = append(c.projects, c.defaultProject)
	}
	if c.account != "" {
		if why := h.accountProtected(ctx, c.account); why != "" {
			return capitalize(why) + "."
		}
	}
	if c.osUser != "" && c.osUser != OsUserPoolValue && (!genericNameRE.MatchString(c.osUser) || reservedOsUserNames[strings.ToLower(c.osUser)]) {
		return fmt.Sprintf("%q is not an OS account an approval may assign.", c.osUser)
	}
	return ""
}

// recordsApprovalFrom checks an approval's body for the records, returning
// a message for a 400 when it is refused.
func (h *Handler) recordsApprovalFrom(ctx context.Context, body placementApproveBody, in approveInput) (recordsApproval, string) {
	a := recordsApproval{
		account:        in.account,
		osUser:         strings.TrimSpace(body.OsUser),
		osUserVerified: body.OsUserVerified,
		attach:         body.AttachToExisting,
		projects:       in.projects,
		defaultProject: in.defaultProject,
	}
	if len(in.authorizations) > 0 {
		for _, l := range in.authorizations {
			if !recattrs.IsMintableLevel(l) {
				return a, fmt.Sprintf("%q is not READ or WRITE.", l)
			}
		}
		a.levels = recattrs.NormalizeLevels(in.authorizations)
	}
	if t, ok := in.expires.(time.Time); ok {
		a.expires = t
	}
	c := approvalChoice{account: a.account, osUser: a.osUser, osUserVerified: a.osUserVerified,
		projects: a.projects, defaultProject: a.defaultProject}
	if msg := h.checkApprovalChoice(ctx, &c); msg != "" {
		return a, msg
	}
	a.projects = c.projects
	if h.access.enabled {
		if _, err := h.checkProvisionalExpiry(a.expires); err != nil {
			return a, capitalize(err.Error()) + "."
		}
	}
	return a, ""
}

// writeApprovalRecord does step 1: attaches the identity to existing, or
// creates the record with its OS account. created reports a new record.
func (h *Handler) writeApprovalRecord(ctx context.Context, req *placementAccessRequest, a recordsApproval, existing *htcondor.UserRecord) (osUser string, created bool, err error) {
	records := h.placementRecords()
	rctx := htcondor.WithDaemonCredential(ctx, "access approval: owner record")
	if existing != nil {
		ids := append(recattrs.Identities(existing.Ad), req.Identity)
		attrs := htcondor.UserRecordAttrs{recattrs.SignInIdentities: ids}
		if a.defaultProject != "" {
			attrs[recattrs.DefaultProject] = a.defaultProject
		}
		if _, err := records.EditUserRecord(rctx, htcondor.UserRecordOwner, a.account, attrs); err != nil {
			return "", false, err
		}
		return recordString(*existing, "OsUser"), false, nil
	}
	attrs := htcondor.UserRecordAttrs{recattrs.SignInIdentities: []string{req.Identity}}
	if a.defaultProject != "" {
		attrs[recattrs.DefaultProject] = a.defaultProject
	}
	if a.levels != nil && !recattrs.AllLevels(a.levels) {
		attrs[recattrs.TokenLevels] = a.levels
	}
	create := func(ctx context.Context, os string) error {
		cattrs := htcondor.UserRecordAttrs{}
		for k, v := range attrs {
			cattrs[k] = v
		}
		if os != "" {
			cattrs["OsUser"] = os
		}
		now := time.Now().Unix()
		cattrs[recattrs.CreateTime] = now
		cattrs[recattrs.ApprovedBy] = a.by
		cattrs[recattrs.ApprovedTime] = now
		cattrs[recattrs.AccessRequest] = req.ID
		err := createRecordOnce(htcondor.WithDaemonCredential(ctx, "access approval: owner record"), records,
			htcondor.UserRecordOwner, a.account, true, cattrs, a.by)
		switch {
		case errors.Is(err, errRecordExists):
			return fmt.Errorf("the account %s was created meanwhile; review the request again: %w", a.account, err)
		case errors.Is(err, errRecordNotKept):
			return fmt.Errorf("the schedd created no record for %s", a.account)
		case err != nil:
			// Created disabled but not enabled: undone like any other.
			created = true
			return err
		}
		created = true
		return nil
	}
	undo := func(ctx context.Context) error {
		_, err := records.DeleteUserRecord(htcondor.WithDaemonCredential(ctx, "access approval: undo duplicate"),
			htcondor.UserRecordOwner, a.account, "duplicate generic account")
		created = false
		return err
	}
	site := h.siteAccountFor(ctx, req)
	want := a.osUser
	if want == "" {
		if site != "" {
			want = site
		} else if h.genericOS.configured() {
			want = OsUserPoolValue
		}
	}
	if want == OsUserPoolValue {
		osUser, err = h.assignGenericOSUser(ctx, a.account, "", create, undo)
		return osUser, created, err
	}
	if want != "" && h.genericOS.configured() {
		// An administrator's pick from the pool: it must be free.
		in, err := h.genericPoolHolds(ctx, want)
		if err != nil {
			return "", false, err
		}
		if in {
			osUser, err = h.assignGenericOSUser(ctx, a.account, want, create, undo)
			return osUser, created, err
		}
	}
	if err := h.namedOsUserRefusal(want, site, a.osUserVerified); err != nil {
		return "", false, err
	}
	return want, created, create(ctx, want)
}

// namedOsUserRefusal says why want, an OS account that is not a generic
// one, may not be assigned to the person whose site account is site, or
// nil. Never an existing account of this host for somebody it may not
// belong to: the account must be the one the site's identity mapping
// gives this identity, or one the administrator confirmed (verified) is
// theirs. With neither, the schedd's default (the account name's local
// part) is not used either.
func (h *Handler) namedOsUserRefusal(want, site string, verified bool) error {
	switch {
	case want == "":
		return fmt.Errorf("%w: no OS account is known for this person; pick a generic account, "+
			"or name their own account and confirm it is theirs", errOsUserRefused)
	case want != site && !verified:
		return fmt.Errorf("%w: %q is not the account the site maps this identity to; "+
			"confirm it is this person's own account (os_user_verified)", errOsUserRefused, want)
	}
	if err := h.osUserRefusal(want); err != nil {
		return fmt.Errorf("%w: %w", errOsUserRefused, err)
	}
	return nil
}

// osUserChoiceRefusal checks, for an edit of req, the OS account an
// approval would assign as writeApprovalRecord does: a generic account
// from the pool, or a named one namedOsUserRefusal allows. nil for
// osUser "" (the proposal's) and OsUserPoolValue when there is a pool.
func (h *Handler) osUserChoiceRefusal(ctx context.Context, req *placementAccessRequest, osUser string, verified bool) error {
	switch {
	case osUser == "":
		return nil
	case osUser == OsUserPoolValue:
		if !h.genericOS.configured() {
			return fmt.Errorf("%w: there is no generic account pool", errOsUserRefused)
		}
		return nil
	}
	if h.genericOS.configured() {
		in, err := h.genericPoolHolds(ctx, osUser)
		if err != nil {
			return err
		}
		if in {
			return nil
		}
	}
	return h.namedOsUserRefusal(osUser, h.siteAccountFor(ctx, req), verified)
}

// errOsUserRefused is an OS account an approval may not assign.
var errOsUserRefused = errors.New("refused OS account")

// errRecordExists is a create that found the record already there.
var errRecordExists = errors.New("the record exists already")

// errRecordNotKept is a create the schedd answered without keeping a
// record: a project record with PERSISTENT_PROJECT_RECORDS off.
var errRecordNotKept = errors.New("the schedd kept no record")

// creatorStamp is _htc_CreatedBy's (and _htc_ApprovedBy's) form of an
// actor: role then account, "admin:alice@ap.example" or
// "lead:lab:lena@ap.example".
func creatorStamp(role, account string) string {
	if account == "" {
		return role
	}
	return role + ":" + account
}

// createRecordOnce creates the owner or project record name with attrs,
// enabled or not, only when there is none. The schedd's create enables a
// record that exists and applies no attributes, so the record is created
// disabled with a one-time marker (recattrs.CreateNonce) and then enabled
// through it: errRecordExists when a record was there already, left as it
// was.
func createRecordOnce(ctx context.Context, records placementRecordClient, kind htcondor.UserRecordKind, name string,
	enabled bool, attrs htcondor.UserRecordAttrs, createdBy string) error {
	nonce, err := generateSessionID()
	if err != nil {
		return err
	}
	cattrs := htcondor.UserRecordAttrs{recattrs.CreateNonce: nonce}
	for k, v := range attrs {
		cattrs[k] = v
	}
	// The creation metadata goes on with the record, in the same
	// command: no record of ours exists without it.
	if _, ok := cattrs[recattrs.CreateTime]; !ok {
		cattrs[recattrs.CreateTime] = time.Now().Unix()
	}
	if createdBy != "" {
		cattrs[recattrs.CreatedBy] = createdBy
	}
	var res *htcondor.UserRecordActionResult
	if kind == htcondor.UserRecordProject {
		res, err = records.CreateProjectRecord(ctx, name, false, cattrs)
	} else {
		res, err = records.CreateUserRecord(ctx, name, false, cattrs)
	}
	if err != nil {
		return err
	}
	if res != nil && res.NumAds == 0 {
		return errRecordNotKept
	}
	var on *bool
	if enabled {
		on = &enabled
	}
	res, err = records.UpdateUserRecordIf(ctx, kind, name, "TARGET."+recattrs.CreateNonce+" =?= "+htcondor.QuoteClassAdString(nonce),
		on, htcondor.UserRecordAttrs{recattrs.CreateNonce: nil})
	if err != nil {
		return fmt.Errorf("enabling the new record: %w", err)
	}
	if res.NumAds == 0 {
		return errRecordExists
	}
	return nil
}

// genericPoolHolds reports whether name is one of the pool's accounts,
// those the schedd's AP_GENERIC_OS_USERS also holds included.
func (h *Handler) genericPoolHolds(ctx context.Context, name string) (bool, error) {
	pool, overlap, err := h.genericPoolNames(ctx)
	if err != nil {
		return false, err
	}
	_, found := slices.BinarySearch(pool, name)
	return found || slices.Contains(overlap, name), nil
}

// auditApprovalRefused records an approval on the records that was refused
// or did not complete, with why.
func (h *Handler) auditApprovalRefused(r *http.Request, by accessActor, id int64, identity, account, why string) {
	ev := h.appEvent(r, audit.AppPlacementAccessRequest, by.Name, audit.OutcomeDenied)
	ev.Target = account
	ev.Subject = identity
	ev.Reason = why
	ev.Details = map[string]any{"AccessRequest": id, "Directory": AccountDirectoryRecords, "Decision": "approve", "Role": by.Role}
	h.recordApp(r.Context(), ev)
}

func (h *Handler) auditApprovalStep(r *http.Request, admin string, id int64, identity, account, step string, details map[string]any) {
	ev := h.appEvent(r, audit.AppPlacementAccessRequest, admin, audit.OutcomeSuccess)
	ev.Target = account
	ev.Subject = identity
	ev.Reason = "approve:" + step
	if details == nil {
		details = map[string]any{}
	}
	details["AccessRequest"] = id
	details["Directory"] = AccountDirectoryRecords
	ev.Details = details
	h.recordApp(r.Context(), ev)
}

// projectMembersRetries is how many times a membership compare-and-set is
// tried before giving up.
const projectMembersRetries = 5

// addProjectMember adds account to project's _htc_Members by
// compare-and-set on _htc_MembersVersion, creating the project record when
// the schedd has none.
func (h *Handler) addProjectMember(ctx context.Context, project, account, by string) error {
	return h.editProjectMembers(ctx, project, by, func(members []string) ([]string, bool) {
		if slices.Contains(members, account) {
			return members, false
		}
		return append(members, account), true
	})
}

// editProjectMembers applies change to project's member list by
// compare-and-set: read the record, write the new list with the version
// bumped only while the record still holds the version read, retry on a
// lost race. change reports whether it changed anything.
func (h *Handler) editProjectMembers(ctx context.Context, project, by string, change func([]string) ([]string, bool)) error {
	records := h.placementRecords()
	if records == nil {
		return errNoSchedd
	}
	rctx := htcondor.WithDaemonCredential(ctx, "project membership")
	for range projectMembersRetries {
		recs, err := records.QueryProjectRecords(rctx, &htcondor.UserRecordQueryOptions{
			Constraint: "Name == " + htcondor.QuoteClassAdString(project),
		})
		if err != nil {
			return err
		}
		// The schedd keeps project names regardless of case.
		var rec *htcondor.UserRecord
		for i := range recs {
			if strings.EqualFold(recordString(recs[i], "Name"), project) {
				rec = &recs[i]
			}
		}
		if rec == nil {
			members, changed := change(nil)
			if !changed {
				return nil // nothing to remove from a project with no record
			}
			err := createRecordOnce(rctx, records, htcondor.UserRecordProject, project, true, htcondor.UserRecordAttrs{
				recattrs.Members: members, recattrs.MembersVersion: 1,
			}, by)
			switch {
			case errors.Is(err, errRecordExists):
				continue // created meanwhile: edit it
			case errors.Is(err, errRecordNotKept):
				return fmt.Errorf("the schedd did not keep project record %q; it keeps project records only with PERSISTENT_PROJECT_RECORDS = true", project)
			}
			return err
		}
		project = recordString(*rec, "Name")
		version, _ := rec.Ad.EvaluateAttrInt(recattrs.MembersVersion)
		members, changed := change(recattrs.MembersOf(rec.Ad))
		if !changed {
			return nil
		}
		cond := "TARGET." + recattrs.MembersVersion + " =?= undefined"
		if _, has := rec.Ad.Lookup(recattrs.MembersVersion); has {
			cond = fmt.Sprintf("TARGET.%s =?= %d", recattrs.MembersVersion, version)
		}
		var mv any = members
		if len(members) == 0 {
			mv = []string{}
		}
		res, err := records.EditUserRecordIf(rctx, htcondor.UserRecordProject, project, cond, htcondor.UserRecordAttrs{
			recattrs.Members: mv, recattrs.MembersVersion: version + 1,
		})
		if err != nil {
			return err
		}
		if res.NumAds > 0 {
			return nil
		}
	}
	return fmt.Errorf("the members of %q kept changing; gave up after %d attempts", project, projectMembersRetries)
}
