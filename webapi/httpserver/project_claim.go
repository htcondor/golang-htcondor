package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The project claim in issued IDTOKENs.
//
// An IDTOKEN this server issues -- a placement token, an htcondor:idtoken
// grant's access token, so `htcondor-api token fetch --idtoken` -- carries
// a project claim when one was asked for: a placement token's project, a
// grant's project limit (its htcondor:project.<name> scope, which `token
// fetch --project` adds, or the project chosen on the consent page), or the
// project a sign-in selected. With none asked for it carries no claim --
// unless HTTP_API_TOKEN_REQUIRE_PROJECT is true: then it names the
// account's _htc_DefaultProject, else the account's only project, and with
// neither the mint is refused. HTCondor reads the claim into the
// authenticated TokenProject, and the schedd requires a job's ProjectName
// to match it.
//
// A named project is checked at every mint: its record is enabled, lists
// the account in _htc_Members with a membership that has not expired (or
// the account leads it), and the account's own record is enabled.

const (
	// projectScopeRoot is what a client registration holds to ask for a
	// project scope; fosite's hierarchic scope strategy lets it request
	// projectScopeRoot + "." + <project>.
	projectScopeRoot = "htcondor:project"
	// projectScopePrefix starts a project scope.
	projectScopePrefix = projectScopeRoot + "."
)

var (
	// errProjectRequired is a mint with no project asked for, and none
	// to fall back on, while HTTP_API_TOKEN_REQUIRE_PROJECT is true.
	errProjectRequired = errors.New("this access point issues tokens only for a project (HTTP_API_TOKEN_REQUIRE_PROJECT); " +
		"choose a project when signing in or approving access, or name one in the request")
	// errProjectRefused is a named project the account may not use.
	errProjectRefused = errors.New("refused project")
)

// projectScope is the scope asking for project's claim.
func projectScope(project string) string { return projectScopePrefix + project }

// scopeProject is the project a grant's scopes ask for, or "".
func scopeProject(scopes []string) string {
	for _, s := range scopes {
		if p, ok := strings.CutPrefix(s, projectScopePrefix); ok && p != "" {
			return p
		}
	}
	return ""
}

// projectScopeError refuses a request naming more than one project, or a
// project scope whose name is not a project's.
func projectScopeError(scopes []string) error {
	var named []string
	for _, s := range scopes {
		if s == projectScopeRoot {
			return fmt.Errorf("%s names no project; ask for %s<name>", projectScopeRoot, projectScopePrefix)
		}
		if p, ok := strings.CutPrefix(s, projectScopePrefix); ok {
			if !validNewProjectName(p) {
				return fmt.Errorf("%q does not name a project", s)
			}
			named = append(named, p)
		}
	}
	if len(named) > 1 {
		return errors.New("a grant names at most one project")
	}
	return nil
}

// tokenProject is the project a token minted for account carries: asked,
// checked against the records (checkTokenProject). "" asked is a token
// with no claim, or with HTTP_API_TOKEN_REQUIRE_PROJECT the account's
// requiredProject.
func (h *Handler) tokenProject(ctx context.Context, account, asked string) (string, error) {
	account = h.accessAccount(account)
	if asked == "" {
		if h.tokenRequireProject {
			return h.requiredProject(ctx, account)
		}
		return "", nil
	}
	return h.checkTokenProject(ctx, account, asked)
}

// requiredProject is the project a token for account names when every
// token must name one and none was asked for: requiredProjectName, checked
// at every mint as any named project is. errProjectRequired when there is
// none.
func (h *Handler) requiredProject(ctx context.Context, account string) (string, error) {
	project, err := h.requiredProjectName(ctx, account)
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", errProjectRequired
	}
	return h.checkTokenProject(ctx, account, project)
}

// requiredProjectTTL is how long requiredProjectName remembers an
// account's answer. Only which project to fall back on is remembered:
// membership is checked at every mint.
const requiredProjectTTL = 5 * time.Second

// requiredProjectTimeout bounds reading the records for it.
const requiredProjectTimeout = 10 * time.Second

// requiredProjectCache remembers requiredProjectName per account.
type requiredProjectCache struct {
	mu      sync.Mutex
	entries map[string]requiredProjectEntry
	// now is the clock; nil is time.Now.
	now func() time.Time
}

type requiredProjectEntry struct {
	project string
	until   time.Time
}

// requiredProjectName is defaultOrOnlyProject of account's record, or ""
// when it has no record or neither project, remembered for
// requiredProjectTTL. An error reading the records is not remembered.
func (h *Handler) requiredProjectName(ctx context.Context, account string) (string, error) {
	c := &h.requiredProjects
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}
	c.mu.Lock()
	e, ok := c.entries[account]
	c.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.project, nil
	}
	records := h.placementRecords()
	if records == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, requiredProjectTimeout)
	defer cancel()
	project := ""
	rec, err := h.ownerRecord(ctx, account)
	if err != nil {
		return "", fmt.Errorf("reading the account record of %s: %w", account, err)
	}
	if rec != nil {
		projects, err := h.userrecProjects(htcondor.WithDaemonCredential(ctx, "token project: the account's projects"), records, rec)
		if err != nil {
			return "", err
		}
		project = defaultOrOnlyProject(rec, projects)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= projectLimitCacheMax {
		c.entries = make(map[string]requiredProjectEntry)
	}
	c.entries[account] = requiredProjectEntry{project: project, until: now.Add(requiredProjectTTL)}
	return project, nil
}

// defaultOrOnlyProject is the project rec's tokens name when one is
// required and none was chosen: its _htc_DefaultProject when that is one
// of projects (userrecProjects lists it first), else the only one of
// projects, else "".
func defaultOrOnlyProject(rec *htcondor.UserRecord, projects []string) string {
	if len(projects) == 1 {
		return projects[0]
	}
	if def, _ := rec.Ad.EvaluateAttrString(recattrs.DefaultProject); def != "" && len(projects) > 0 && projects[0] == def {
		return def
	}
	return ""
}

// checkTokenProject is project as the records name it, when account may
// carry it in a token now: the project record is enabled and lists the
// account, whose membership has not expired, or the account leads the
// project; and the account's record is enabled. An error says why not.
func (h *Handler) checkTokenProject(ctx context.Context, account, project string) (string, error) {
	records := h.placementRecords()
	if records == nil {
		return "", fmt.Errorf("%w: no project records to check %s against", errProjectRefused, project)
	}
	rctx := htcondor.WithDaemonCredential(ctx, "token project: membership")
	recs, err := records.QueryProjectRecords(rctx, &htcondor.UserRecordQueryOptions{
		Constraint: "Name == " + htcondor.QuoteClassAdString(project),
	})
	if err != nil {
		return "", fmt.Errorf("reading project %s: %w", project, err)
	}
	var rec *htcondor.UserRecord
	for i := range recs {
		if strings.EqualFold(recordString(recs[i], "Name"), project) {
			rec = &recs[i]
		}
	}
	if rec == nil {
		return "", fmt.Errorf("%w: there is no project %s", errProjectRefused, project)
	}
	name := recordString(*rec, "Name")
	if rec.IsDisabled() {
		return "", fmt.Errorf("%w: project %s is disabled", errProjectRefused, name)
	}
	// Owner names are exact at the schedd, as userrecProjects compares.
	member := slices.Contains(recattrs.MembersOf(rec.Ad), account) && !h.expiredProjectMember(ctx, name, account)
	if !member && !h.leadsProject(account, name) {
		return "", fmt.Errorf("%w: %s is not a member of project %s", errProjectRefused, account, name)
	}
	own, err := h.ownerRecord(ctx, account)
	if err != nil {
		return "", fmt.Errorf("reading the account record of %s: %w", account, err)
	}
	if own == nil || own.IsDisabled() {
		return "", fmt.Errorf("%w: the account %s is disabled or has no record", errProjectRefused, account)
	}
	return name, nil
}

// grantProject is the project an htcondor:idtoken grant's token names. A
// placementd-mapped subject carries the placementd's project, which a
// project scope may only repeat. Any other subject carries the project its
// scope asks for (its project limit), else none or, where one is required,
// requiredProject's, checked by tokenProject.
func (h *Handler) grantProject(ctx context.Context, username string, scopes []string, bound *placementMintBound) (string, error) {
	asked := scopeProject(scopes)
	if bound != nil && bound.Directory != directoryRecords {
		if asked != "" && !strings.EqualFold(asked, bound.Project) {
			return "", fmt.Errorf("%w: the placementd names %q for this account, not %q", errProjectRefused, bound.Project, asked)
		}
		if bound.Project == "" && h.tokenRequireProject {
			return "", errProjectRequired
		}
		return bound.Project, nil
	}
	return h.tokenProject(ctx, username, asked)
}

// writeProjectRefusal answers a mint tokenProject refused.
func (h *Handler) writeProjectRefusal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errProjectRequired), errors.Is(err, errProjectRefused):
		h.writeError(w, http.StatusForbidden, capitalize(err.Error())+".")
	default:
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not check the project: %v", err))
	}
}

// leadsProject reports whether account leads project by a source that
// names accounts: the leads file or the database. account is compared
// whole: a bare name in either names an account in UID_DOMAIN only. A
// group-sourced lead is a member too, or carries no claim.
func (h *Handler) leadsProject(account, project string) bool {
	if h.projectLeads == nil {
		return false
	}
	return slices.ContainsFunc(h.projectLeads.LedProjects(account, nil), func(p string) bool { return strings.EqualFold(p, project) })
}

// forget drops every remembered answer.
func (c *requiredProjectCache) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = nil
}
