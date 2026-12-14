package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/recattrs"
)

// The project claim in issued IDTOKENs.
//
// An IDTOKEN this server issues -- a placement token, an htcondor:idtoken
// grant's access token, so `htcondor-api token fetch --idtoken` -- carries
// a project claim when a project is known: the one the caller asked for (a
// placement token's project, a grant's htcondor:project.<name> scope, which
// `token fetch --project` adds), or else the account's _htc_DefaultProject.
// HTCondor reads the claim into the authenticated TokenProject, and the
// schedd requires a job's ProjectName to match it.
//
// A named project is checked at every mint: its record is enabled, lists
// the account in _htc_Members with a membership that has not expired (or
// the account leads it), and the account's own record is enabled. With no
// project known the token carries no claim, unless
// HTTP_API_TOKEN_REQUIRE_PROJECT is true: then the mint is refused.

const (
	// projectScopeRoot is what a client registration holds to ask for a
	// project scope; fosite's hierarchic scope strategy lets it request
	// projectScopeRoot + "." + <project>.
	projectScopeRoot = "htcondor:project"
	// projectScopePrefix starts a project scope.
	projectScopePrefix = projectScopeRoot + "."
)

var (
	// errProjectRequired is a mint with no project known while
	// HTTP_API_TOKEN_REQUIRE_PROJECT is true.
	errProjectRequired = errors.New("this access point issues tokens only for a project (HTTP_API_TOKEN_REQUIRE_PROJECT); " +
		"name one, or set a default project for the account")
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
			if p == "" || sanitizePlacementProject(p) != p {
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

// tokenProject is the project a token minted for account carries: asked
// when the caller named one, else the account's _htc_DefaultProject. It is
// checked against the records (checkTokenProject). "" with no error is a
// token with no claim; with HTTP_API_TOKEN_REQUIRE_PROJECT that is
// errProjectRequired instead.
func (h *Handler) tokenProject(ctx context.Context, account, asked string) (string, error) {
	account = h.accessAccount(account)
	project := asked
	if project == "" && (h.accountDirectory == AccountDirectoryRecords || h.tokenRequireProject) {
		def, err := h.defaultProjectOf(ctx, account)
		if err != nil {
			return "", err
		}
		project = def
	}
	if project == "" {
		if h.tokenRequireProject {
			return "", errProjectRequired
		}
		return "", nil
	}
	return h.checkTokenProject(ctx, account, project)
}

// defaultProjectOf is account's _htc_DefaultProject, or "" with no records
// or no record.
func (h *Handler) defaultProjectOf(ctx context.Context, account string) (string, error) {
	if h.placementRecords() == nil {
		return "", nil
	}
	rec, err := h.ownerRecord(ctx, account)
	if err != nil {
		return "", fmt.Errorf("reading the account record of %s: %w", account, err)
	}
	if rec == nil {
		return "", nil
	}
	return recordString(*rec, recattrs.DefaultProject), nil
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
// scope asks for, else the one its sign-in chose (a records-mapped
// session's), else its default, checked by tokenProject.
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
	if asked == "" && bound != nil {
		asked = bound.Project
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
