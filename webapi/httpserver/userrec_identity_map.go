package httpserver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/droppriv"
	"github.com/htcondor/golang-htcondor/idmap"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The schedd's owner records as an identity mapping (HTTP_API_IDENTITY_MAP
// = userrec, alone or in the ordered list).
//
// A sign-in identity listed in exactly one owner record's
// _htc_SignInIdentities signs in AS that record's User, the way a
// placementd-mapped identity signs in as its account (see
// placement_identity_map.go, whose session and grant machinery this
// reuses): the session's username is the account verbatim, and every token
// minted for it is bounded by the record --
//
//   - the subject is the account;
//   - the scope is READ and WRITE, narrowed by _htc_TokenLevels;
//   - the "project" claim is the selected project, which must be an
//     enabled project record listing the account in _htc_Members.
//
// Unlike the placementd's answer, which is re-read every
// placementRevalidateEvery, the record is read again at EVERY mint: a
// disabled, deleted or re-pointed record stops the next token.

// DefaultPlacementTokenLifetime is HTTP_API_PLACEMENT_TOKEN_LIFETIME's
// default: placementd's own PLACEMENTD_TOKEN_DURATION.
const DefaultPlacementTokenLifetime = 24 * time.Hour

// directoryRecords marks a PlacementAccountInfo that came from the schedd's
// owner records rather than from condor_placementd.
const directoryRecords = "records"

// The account directories HTTP_API_ACCOUNT_DIRECTORY names.
const (
	AccountDirectoryPlacementd = "placementd"
	AccountDirectoryRecords    = "records"
)

// ParseAccountDirectory reads HTTP_API_ACCOUNT_DIRECTORY: placementd (the
// default, for "") or records.
func ParseAccountDirectory(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", AccountDirectoryPlacementd:
		return AccountDirectoryPlacementd, nil
	case AccountDirectoryRecords:
		return AccountDirectoryRecords, nil
	}
	return "", fmt.Errorf("unknown account directory %q (want %q or %q)", v, AccountDirectoryPlacementd, AccountDirectoryRecords)
}

var (
	// errNoUserrecAccount: no owner record lists the identity. The next
	// strategy is tried.
	errNoUserrecAccount = errors.New("no account on this access point lists this sign-in identity")
	// errUserrecAmbiguous: several do. Resolution stops: picking one
	// would be picking a victim (as idmap's ErrAmbiguous).
	errUserrecAmbiguous = errors.New("several accounts on this access point list this sign-in identity; an administrator must remove it from all but one")
	// errUserrecUnavailable: the owner records could not be read. The
	// sign-in is refused, not passed to the next strategy.
	errUserrecUnavailable = errors.New("this access point's account records could not be read; try again shortly")
)

// userrecRefusal is an identity whose record says it may not sign in as the
// account: the record is disabled, or holds no level this server mints.
// Like ambiguity it stops the identity map, so a suspension cannot be
// stepped around by a strategy listed later.
type userrecRefusal struct {
	reason string
	// account is the record's User; disabled is set when the record is
	// disabled (rather than holding no level).
	account  string
	disabled bool
}

func (e *userrecRefusal) Error() string { return e.reason }

// userrecStops reports whether err from lookupUserrecAccount ends the
// identity map rather than passing to the next strategy.
func userrecStops(err error) bool {
	var refusal *userrecRefusal
	return errors.Is(err, errUserrecAmbiguous) || errors.As(err, &refusal)
}

// userrecUnanswered reports whether err means the records could not be
// asked at all: neither a mapping nor a verdict about one.
func userrecUnanswered(err error) bool {
	return err != nil && !errors.Is(err, errNoUserrecAccount) && !userrecStops(err)
}

// lookupUserrecAccount reads the owner record listing identity and returns
// the account it maps to. The error is errNoUserrecAccount when no record
// lists it, errUserrecAmbiguous or a *userrecRefusal when a record answers
// but may not be signed in as, and anything else when the schedd could not
// be asked.
func (h *Handler) lookupUserrecAccount(ctx context.Context, identity string) (*PlacementAccountInfo, error) {
	identity = recattrs.NormalizeIdentity(identity)
	if identity == "" {
		return nil, errNoUserrecAccount
	}
	records := h.placementRecords()
	if records == nil {
		return nil, errNoSchedd
	}
	v, err, _ := h.userrecLookups.Do(identity, func() (any, error) {
		return h.readUserrecAccount(context.WithoutCancel(ctx), records, identity)
	})
	if err != nil {
		return nil, err
	}
	info := *v.(*PlacementAccountInfo)
	if _, ended := h.provisionalStanding(ctx, info.Account); ended {
		return nil, &userrecRefusal{reason: "the provisional access of " + info.Account + " has ended", account: info.Account}
	}
	info.Projects = slices.Clone(info.Projects)
	info.Authorizations = slices.Clone(info.Authorizations)
	return &info, nil
}

func (h *Handler) readUserrecAccount(ctx context.Context, records placementRecordClient, identity string) (*PlacementAccountInfo, error) {
	ctx, cancel := context.WithTimeout(htcondor.WithDaemonCredential(ctx,
		"userrec identity mapping: the sign-in identity's own record"), 30*time.Second)
	defer cancel()
	recs, err := records.QueryUserRecords(ctx, &htcondor.UserRecordQueryOptions{
		Constraint: recattrs.IdentityConstraint(identity),
	})
	if err != nil {
		return nil, fmt.Errorf("reading the owner records: %w", err)
	}
	var match *htcondor.UserRecord
	for i := range recs {
		r := &recs[i]
		if r.Ad == nil || !recattrs.HasIdentity(r.Ad, identity) || recattrs.Deleted(r.Ad) {
			continue
		}
		if match != nil {
			return nil, errUserrecAmbiguous
		}
		match = r
	}
	if match == nil || match.User == "" || !strings.Contains(match.User, "@") {
		return nil, errNoUserrecAccount
	}
	if match.IsDisabled() {
		reason := "the account " + match.User + " is disabled"
		if match.DisableReason != "" {
			reason += ": " + match.DisableReason
		}
		return nil, &userrecRefusal{reason: reason, account: match.User, disabled: true}
	}
	levels := recattrs.Levels(match.Ad)
	if len(levels) == 0 {
		return nil, &userrecRefusal{reason: "the account " + match.User + " holds no permission on this access point's jobs",
			account: match.User}
	}
	projects, err := h.userrecProjects(ctx, records, match)
	if err != nil {
		return nil, err
	}
	info := &PlacementAccountInfo{
		Account:        match.User,
		Authorizations: levels,
		Projects:       projects,
		Directory:      directoryRecords,
		CheckedAt:      time.Now(),
	}
	if len(projects) > 0 {
		info.Project = projects[0]
	}
	return info, nil
}

// userrecProjects are the enabled project records listing rec's account in
// _htc_Members, sorted, its _htc_DefaultProject first when it is one of
// them. A default project the account is not a member of is not offered.
func (h *Handler) userrecProjects(ctx context.Context, records placementRecordClient, rec *htcondor.UserRecord) ([]string, error) {
	recs, err := records.QueryProjectRecords(ctx, &htcondor.UserRecordQueryOptions{
		Constraint: recattrs.MemberConstraint(rec.User),
	})
	if err != nil {
		return nil, fmt.Errorf("reading the project records: %w", err)
	}
	var out []string
	for i := range recs {
		p := &recs[i]
		if p.Ad == nil || p.IsDisabled() || !slices.Contains(recattrs.MembersOf(p.Ad), rec.User) {
			continue
		}
		name, _ := p.Ad.EvaluateAttrString("Name")
		if h.expiredProjectMember(ctx, name, rec.User) {
			// Past the member's expiry: no token names it, whether or
			// not the sweeper has taken them out yet.
			continue
		}
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	if def, _ := rec.Ad.EvaluateAttrString(recattrs.DefaultProject); def != "" {
		if i := slices.Index(out, def); i > 0 {
			out = slices.Insert(slices.Delete(out, i, i+1), 0, def)
		}
	}
	return out, nil
}

// userrecMapLogin tries the owner records for a login. stop is set when the
// answer ends the identity map (ambiguous, disabled, no levels); err then
// says why. A schedd that cannot be asked is logged and passes, as an
// unreachable placementd does.
func (h *Handler) userrecMapLogin(ctx context.Context, identity string) (info *PlacementAccountInfo, stop bool, err error) {
	if identity == "" {
		return nil, false, errNoUserrecAccount
	}
	info, err = h.lookupUserrecAccount(ctx, identity)
	switch {
	case err == nil:
		return info, false, nil
	case userrecStops(err):
		h.logger.Info(logging.DestinationSecurity, "The owner record for a sign-in identity refuses it",
			"identity", identity, "reason", err.Error())
		return nil, true, err
	case userrecUnanswered(err):
		// No answer is not "no record": a record might list the identity
		// and refuse it. The sign-in is refused rather than handed to a
		// later stage.
		h.logger.Warn(logging.DestinationHTTP, "Could not read the owner records for a sign-in identity; refusing the sign-in",
			"identity", identity, "error", err)
		return nil, true, errUserrecUnavailable
	}
	return nil, false, err
}

// identityStep is one stage of HTTP_API_IDENTITY_MAP as the sign-in runs
// it: the local resolver (gecos and username, in their own order), the
// placementd, or the owner records.
type identityStep int

const (
	stepLocal identityStep = iota
	stepPlacementd
	stepUserrec
)

// identitySteps orders the stages by where each first appears in the list.
// The local strategies are one stage, at the first of them.
func identitySteps(all []idmap.Strategy) []identityStep {
	var out []identityStep
	add := func(s identityStep) {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	for _, s := range all {
		switch s {
		case idmap.StrategyPlacementd:
			add(stepPlacementd)
		case idmap.StrategyUserrec:
			add(stepUserrec)
		default:
			add(stepLocal)
		}
	}
	return out
}

// identityOrder is the stages a sign-in runs, in order. A local resolver
// that maps no account (groups only) is a stage only when no directory is:
// otherwise it would pass an unmapped subject through.
func (h *Handler) identityOrder() []identityStep {
	steps := h.identityStepsCfg
	if steps == nil {
		// A handler built without HTTP_API_IDENTITY_MAP (tests set the
		// flags directly): placementd first when listed first or alone.
		po := &h.placementOnboard
		if po.mapIdentity && (po.mapIdentityFirst || !h.localIdentity.mapsAccount()) {
			steps = append(steps, stepPlacementd)
		}
		steps = append(steps, stepLocal)
		if po.mapIdentity && !po.mapIdentityFirst && h.localIdentity.mapsAccount() {
			steps = append(steps, stepPlacementd)
		}
	}
	directory := slices.Contains(steps, stepPlacementd) || slices.Contains(steps, stepUserrec)
	out := make([]identityStep, 0, len(steps))
	for _, st := range steps {
		if st == stepLocal && (h.localIdentity == nil || (directory && !h.localIdentity.mapsAccount())) {
			continue
		}
		out = append(out, st)
	}
	return out
}

// mapsWithoutUsername reports whether a sign-in with identity can be mapped
// with no username claim: a stage of the identity map -- the placementd or
// the owner records -- goes by the identity. Only the local strategies need
// the claim.
func (h *Handler) mapsWithoutUsername(identity string) bool {
	if identity == "" {
		return false
	}
	steps := h.identityOrder()
	return slices.Contains(steps, stepPlacementd) || slices.Contains(steps, stepUserrec)
}

// userrecMapping reports whether HTTP_API_IDENTITY_MAP lists userrec.
func (h *Handler) userrecMapping() bool {
	return slices.Contains(h.identityStepsCfg, stepUserrec)
}

// userrecTokensEnabled reports whether the placement token endpoints are
// served for accounts the owner records map, with no placementd: userrec is
// listed and this is not a multi-AP server. HTTP_API_PLACEMENT_DISABLE
// turns off the placementd, not these: every mint is gated by the record.
func (h *Handler) userrecTokensEnabled() bool {
	return h.userrecMapping() && h.multi == nil && h.placementRecords() != nil
}

// revalidateUserrecSession re-reads a userrec session's record, at every
// mint. A record that no longer lists the identity, lists it twice, is
// disabled or names another account ends the session; changed levels or
// projects are taken up. A schedd that cannot be asked refuses the mint and
// leaves the session.
func (h *Handler) revalidateUserrecSession(ctx context.Context, sessionID string, sd *SessionData) (*SessionData, error) {
	info, err := h.lookupUserrecAccount(ctx, sd.PlacementIdentity)
	if userrecUnanswered(err) {
		return nil, fmt.Errorf("could not check the account record for %s: %w", sd.Placement.Account, err)
	}
	if err != nil || info.Account != sd.Placement.Account {
		reason := "identity_unmapped"
		if info != nil {
			reason = "identity_repointed"
		} else if userrecStops(err) {
			reason = "account_refused"
		}
		h.endUserrecSession(ctx, sessionID, sd, reason)
		return nil, errPlacementSessionEnded
	}
	info.Project = ""
	for _, p := range info.Projects {
		if strings.EqualFold(p, sd.Placement.Project) {
			info.Project = p
		}
	}
	if sd.Placement.Project != "" && info.Project == "" {
		// A session bound to a project never mints without it, and is
		// never moved to another: it ends.
		h.endUserrecSession(ctx, sessionID, sd, "project_membership_changed")
		return nil, fmt.Errorf("%w: %w: %s is no longer a member of project %s; sign in again",
			errPlacementSessionEnded, errProjectMembershipChanged, sd.Placement.Account, sd.Placement.Project)
	}
	if info.Project == "" && sd.Placement.Project == "" && len(info.Projects) > 0 {
		info.Project = info.Projects[0]
	}
	expires := sd.ExpiresAt
	if !info.MappingExpiresAt.IsZero() && info.MappingExpiresAt.Before(expires) {
		expires = info.MappingExpiresAt
	}
	if !sameAccountBounds(sd.Placement, info) || !expires.Equal(sd.ExpiresAt) {
		if err := h.sessionStore.UpdatePlacement(sessionID, info, expires); err != nil {
			return nil, fmt.Errorf("storing the re-read account record: %w", err)
		}
	}
	updated := *sd
	updated.Placement = info
	updated.ExpiresAt = expires
	return &updated, nil
}

// errProjectMembershipChanged is a session or grant bound to a project the
// account may no longer use.
var errProjectMembershipChanged = errors.New("your project membership changed")

// endUserrecSession ends a userrec session whose record changed, with why.
func (h *Handler) endUserrecSession(ctx context.Context, sessionID string, sd *SessionData, reason string) {
	h.sessionStore.Delete(sessionID)
	h.logger.Info(logging.DestinationSecurity, "Ended a userrec session whose record changed",
		"identity", sd.PlacementIdentity, "account", sd.Placement.Account, "reason", reason)
	ended := audit.NewAppEvent(audit.AppSessionEnded, sd.PlacementIdentity)
	ended.Outcome = audit.OutcomeSuccess
	ended.Reason = reason
	ended.OnBehalfOf = sd.Placement.Account
	ended.Target = sd.Placement.Account
	h.recordApp(ctx, ended)
}

// sameAccountBounds reports whether two reads of an account bound a token
// the same way, so a mint need not rewrite the session.
func sameAccountBounds(a, b *PlacementAccountInfo) bool {
	return a.Account == b.Account && a.Project == b.Project &&
		slices.Equal(a.Authorizations, b.Authorizations) && slices.Equal(a.Projects, b.Projects) &&
		a.MappingExpiresAt.Equal(b.MappingExpiresAt)
}

// userrecGrantBound is the bound for a grant of subject a userrec session
// authorized through identity, read from the record now. A record that no
// longer maps identity to subject leaves no level to mint; a schedd that
// cannot be asked is an error, which refuses the mint.
func (h *Handler) userrecGrantBound(ctx context.Context, subject, identity, project string) (*placementMintBound, error) {
	info, err := h.lookupUserrecAccount(ctx, identity)
	if userrecUnanswered(err) {
		return nil, fmt.Errorf("could not check the account record for %s: %w", subject, err)
	}
	if err != nil || info.Account != subject {
		return &placementMintBound{Directory: directoryRecords}, nil
	}
	bound := &placementMintBound{Levels: info.Levels(), Directory: directoryRecords}
	for _, p := range info.Projects {
		if strings.EqualFold(p, project) {
			bound.Project = p
		}
	}
	if project != "" && bound.Project == "" {
		// A grant bound to a project never mints without it.
		return nil, fmt.Errorf("%w: %s is no longer a member of project %s", errProjectMembershipChanged, subject, project)
	}
	return bound, nil
}

// reauthorizeUserrecIdentity is reauthorizePlacementIdentity for an identity
// the owner records map: why a grant resting on it must end, or "".
func (h *Handler) reauthorizeUserrecIdentity(ctx context.Context, identity, wantAccount string) (string, error) {
	if identity == "" {
		return "this grant names no sign-in identity", nil
	}
	info, err := h.lookupUserrecAccount(ctx, identity)
	switch {
	case userrecUnanswered(err):
		return "", fmt.Errorf("reading the owner record for %s: %w", identity, err)
	case errors.Is(err, errNoUserrecAccount), errors.Is(err, errUserrecAmbiguous):
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return "the sign-in identity is no longer mapped to an account on this access point", nil
	case err != nil:
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return err.Error(), nil
	case wantAccount != "" && info.Account != wantAccount:
		h.updatePlacementSubject(ctx, wantAccount, identity, nil)
		return "the sign-in identity now maps to a different account", nil
	}
	if wantAccount != "" {
		if project := h.placementSubjectProject(ctx, wantAccount, identity); project != "" && !containsFold(info.Projects, project) {
			return fmt.Sprintf("%s: %s is no longer a member of project %s", errProjectMembershipChanged, wantAccount, project), nil
		}
		h.updatePlacementSubject(ctx, wantAccount, identity, info)
	}
	return "", nil
}

// placementSubjectProject is the project a grant for subject through
// identity was bound to, or "".
func (h *Handler) placementSubjectProject(ctx context.Context, subject, identity string) string {
	if h.db == nil {
		return ""
	}
	var project string
	_ = h.db.QueryRowContext(ctx, `SELECT project FROM placement_oauth_subjects WHERE subject = ? AND identity = ?`,
		subject, identity).Scan(&project)
	return project
}

// directoryForIdentity is the account directory that maps identity, by
// HTTP_API_IDENTITY_MAP's order, for callers that have only the identity (a
// placement grant, a placement bearer): directoryRecords when the owner
// records answer for it, "" for the placementd, and ok false when neither
// is configured to. A record that refuses the identity still answers: its
// verdict is the one that stands.
func (h *Handler) directoryForIdentity(ctx context.Context, identity string) (directory string, ok bool, err error) {
	for _, st := range h.identityOrder() {
		switch st {
		case stepUserrec:
			_, lerr := h.lookupUserrecAccount(ctx, identity)
			if lerr == nil || userrecStops(lerr) {
				return directoryRecords, true, nil
			}
			if userrecUnanswered(lerr) {
				return "", false, lerr
			}
		case stepPlacementd:
			if h.placementd != nil && h.placementdReady(ctx) {
				return "", true, nil
			}
		}
	}
	return "", false, nil
}

// DefaultOsUserMinUID is HTTP_API_OS_USER_MIN_UID's default: accounts below
// it are system accounts.
const DefaultOsUserMinUID = 1000

// reservedOsUserNames are never an account's OS user, whatever their uid.
var reservedOsUserNames = map[string]bool{"root": true, "condor": true, "condor_pool": true, "nobody": true}

// osUserRefusal says why osUser may not be put on a record as the account
// jobs run as: a reserved name, one of the schedd's QUEUE_SUPER_USERS, or
// a system account (one this host knows, with a uid below
// HTTP_API_OS_USER_MIN_UID). nil when it may. A name this host does not
// know is allowed: the API server's host need not have the access
// point's accounts.
func (h *Handler) osUserRefusal(osUser string) error {
	name := strings.ToLower(osUser)
	if reservedOsUserNames[name] {
		return fmt.Errorf("%q is reserved", osUser)
	}
	if h.htcondorConfig != nil {
		if v, ok := h.htcondorConfig.Get("QUEUE_SUPER_USERS"); ok {
			for _, su := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
				if strings.EqualFold(su, osUser) {
					return fmt.Errorf("%q is one of the schedd's QUEUE_SUPER_USERS", osUser)
				}
			}
		}
	}
	lookup := h.osUserLookup
	if lookup == nil {
		lookup = lookupOsUID
	}
	uid, err := lookup(osUser)
	if err != nil {
		return nil
	}
	minUID := h.osUserMinUID
	if minUID <= 0 {
		minUID = DefaultOsUserMinUID
	}
	if uid < minUID {
		return fmt.Errorf("%q is a system account (uid %d is below HTTP_API_OS_USER_MIN_UID, %d)", osUser, uid, minUID)
	}
	return nil
}

// lookupOsUID is the uid of an account this host knows, through the same
// lookup the rest of the server uses: SSSD and systemd-userdb as well as
// /etc/passwd, so directory users are found in builds without cgo, where
// os/user reads only /etc/passwd.
func lookupOsUID(name string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u, err := droppriv.LookupUser(ctx, name)
	if err != nil {
		return 0, err
	}
	return int(u.UID), nil
}
