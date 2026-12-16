package httpserver

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
)

// The project selector on the consent pages.
//
// An account that may use two or more projects can limit what it approves to
// one of them. The choice is stored on the grant's session
// (Session.ProjectLimit) and enforced as a project scope is
// (project_limit.go). It is not added to the granted scopes: the client did
// not ask for the scope and may not be registered for it, and a refresh
// grants only scopes the client holds.

// consentProjectField is the consent form's project choice; "" is no limit.
const consentProjectField = "project_limit"

// consentProjectTimeout bounds reading the projects to offer.
const consentProjectTimeout = 10 * time.Second

// projectLimitApplies reports whether a project limit changes what a grant of
// scopes to clientID can do. It does nothing for one that only signs in or
// names the account, and the SSH gateway and the SCIM endpoints do not apply
// it. A request naming a project is limited already.
func projectLimitApplies(clientID string, scopes []string) bool {
	if clientID == sshGatewayClientID || scopeProject(scopes) != "" || holdsSCIMScope(scopes) ||
		isIdentityGrant(scopes) || isPlacementGrant(scopes) {
		return false
	}
	return slices.ContainsFunc(scopes, func(s string) bool { return !signInScopes[s] && s != "offline_access" })
}

// limitableProjects are the projects username may limit a grant to, on the
// terms checkProjectLimit checks one: the enabled projects it is a current
// member of or leads, its default first. ctx carries the identity approving
// the grant (withGrantIdentityContext).
func (h *Handler) limitableProjects(ctx context.Context, username string) ([]string, error) {
	records := h.placementRecords()
	if h.multi != nil || records == nil {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, consentProjectTimeout)
	defer cancel()
	bound, err := h.placementSubjectBound(ctx, username, grantIdentityFromContext(ctx))
	if err != nil {
		return nil, err
	}
	if bound != nil && bound.Directory != directoryRecords {
		// The placementd names one project for the account.
		return nil, nil
	}
	account := h.accessAccount(username)
	rec, err := h.ownerRecord(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("reading the account record of %s: %w", account, err)
	}
	if rec == nil || rec.IsDisabled() {
		return nil, nil
	}
	projects, err := h.userrecProjects(htcondor.WithDaemonCredential(ctx, "consent page: the account's projects"), records, rec)
	if err != nil {
		return nil, err
	}
	if h.projectLeads == nil {
		return projects, nil
	}
	for _, led := range h.projectLeads.LedProjects(account, nil) {
		if containsFold(projects, led) {
			continue
		}
		name, err := h.checkTokenProject(ctx, account, led)
		if errors.Is(err, errProjectRefused) {
			continue
		}
		if err != nil {
			return nil, err
		}
		projects = append(projects, name)
	}
	return projects, nil
}

// consentProjectHTML is the project selector for a consent page, or "" when
// the account has no choice to make. Projects that cannot be read leave it
// out: the sign-in itself does not depend on them.
func (h *Handler) consentProjectHTML(ctx context.Context, username, clientID string, scopes []string) string {
	if !projectLimitApplies(clientID, scopes) {
		return ""
	}
	projects, err := h.limitableProjects(ctx, username)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not read the projects to offer on the consent page",
			"username", username, "error", err)
		return ""
	}
	if len(projects) < 2 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, `
        <div class="project-limit">
            <h2><label for="projectLimit">Project</label></h2>
            <select name="%s" id="projectLimit" aria-describedby="projectLimitHelp">
                <option value="" selected>No project limit</option>
`, consentProjectField)
	for _, p := range projects {
		fmt.Fprintf(&b, "                <option value=\"%[1]s\">%[1]s</option>\n", html.EscapeString(p))
	}
	b.WriteString(`            </select>
            <p id="projectLimitHelp">With a project chosen, this application sees, changes and submits only that
               project's jobs, and cannot use DAGs, stored credentials, connected data or annexes.`)
	if slices.Contains(scopes, idTokenScope) {
		b.WriteString(` HTCondor command-line tools using this sign-in submit only to the project, but can
               still see and change your other jobs.`)
	}
	b.WriteString("</p>\n        </div>")
	return b.String()
}

// consentProjectError is why an approval cannot take the project chosen, in
// words for the person approving.
type consentProjectError string

func (e consentProjectError) Error() string { return string(e) }

// consentProject is the project a submitted consent form limits the grant to,
// as its record spells it, or "". accepted are the scopes being approved, and
// ctx carries the approving identity.
func (h *Handler) consentProject(ctx context.Context, form url.Values, username, clientID string, accepted []string) (string, error) {
	asked := strings.TrimSpace(form.Get(consentProjectField))
	if asked == "" {
		return "", nil
	}
	if clientID == sshGatewayClientID {
		return "", consentProjectError("An SSH login cannot be limited to a project.")
	}
	if named := scopeProject(accepted); named != "" && !strings.EqualFold(named, asked) {
		return "", consentProjectError(fmt.Sprintf("The application asked for project %s, not %s.", named, asked))
	}
	project, err := h.checkProjectLimit(ctx, projectLimit{
		project: asked, username: username, identity: grantIdentityFromContext(ctx),
	})
	if errors.Is(err, errProjectRefused) {
		return "", consentProjectError(fmt.Sprintf("%s is not one of your projects now.", asked))
	}
	return project, err
}

// refuseConsentProject answers an approval consentProject refused. Nothing is
// granted, and the request can still be approved.
func (h *Handler) refuseConsentProject(w http.ResponseWriter, username string, err error) {
	var refused consentProjectError
	if errors.As(err, &refused) {
		h.writeHTMLError(w, refused.Error()+" Go back to choose again.")
		return
	}
	h.logger.Warn(logging.DestinationHTTP, "Could not check the project chosen on the consent page",
		"username", username, "error", err)
	h.renderResultPage(w, http.StatusServiceUnavailable, "Error", "#f44336", "Error",
		"The project could not be checked right now. Go back to try again.", "")
}

type grantProjectKey struct{}

// withGrantProjectContext names the project a grant being checked is limited
// to, for the tokens minted to check it.
func withGrantProjectContext(ctx context.Context, project string) context.Context {
	if project == "" {
		return ctx
	}
	return context.WithValue(ctx, grantProjectKey{}, project)
}

func grantProjectFromContext(ctx context.Context) string {
	p, _ := ctx.Value(grantProjectKey{}).(string)
	return p
}
