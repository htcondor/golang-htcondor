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

	"github.com/ory/fosite"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A grant holding a project scope (htcondor:project.<name>), or whose
// approver chose a project on the consent page, is limited to that project:
// through the REST API and MCP its bearer reads and acts on
// only the project's jobs, whoever the account is and whatever other scopes
// the grant holds, and submits jobs only to the project.
//
// The limit is applied once, here, for every request. It travels on the
// request's context as ownerscope.WithProject, which every job scope this
// server builds includes, and htcondor.WithSubmitProject, which the schedd
// client applies to submissions and edits. A route serves a limited caller
// only as projectRoutes says.

// projectRoute is what a route does for a caller limited to a project.
type projectRoute int

const (
	// projectRouteRefused is a route that does not apply the limit, so a
	// limited caller may not use it. It is the zero value: a route nobody
	// classified is refused.
	projectRouteRefused projectRoute = iota
	// projectRouteLimited is a route that applies the limit.
	projectRouteLimited
	// projectRouteOpen is a route that serves no project's data, so the
	// limit does not change its answer.
	projectRouteOpen
)

// projectRoutes classifies every pattern setupRoutes registers.
// TestEveryRouteIsClassifiedForProjectLimits fails when one is missing.
var projectRoutes = map[string]projectRoute{
	"/":                            projectRouteOpen,
	"/.well-known/":                projectRouteOpen,
	"/.well-known/ai-catalog.json": projectRouteOpen,
	"/.well-known/api-catalog":     projectRouteOpen,
	"/.well-known/oauth-authorization-server":           projectRouteOpen,
	"/.well-known/oauth-protected-resource":             projectRouteOpen,
	"/.well-known/oauth-protected-resource/mcp":         projectRouteOpen,
	"/.well-known/oauth-protected-resource/mcp/message": projectRouteOpen,

	"/agent/download":   projectRouteOpen,
	"/agent/install.sh": projectRouteOpen,
	"/agent/manifest":   projectRouteOpen,
	"/api/":             projectRouteOpen,

	// Administration is never a project's.
	"/api/v1/admin/access-groups":        projectRouteRefused,
	"/api/v1/admin/access-groups/":       projectRouteRefused,
	"/api/v1/admin/access-requests":      projectRouteRefused,
	"/api/v1/admin/access-requests/":     projectRouteRefused,
	"/api/v1/admin/api-keys":             projectRouteRefused,
	"/api/v1/admin/api-keys/":            projectRouteRefused,
	"/api/v1/admin/condor-config":        projectRouteRefused,
	"/api/v1/admin/connectors":           projectRouteRefused,
	"/api/v1/admin/connectors/":          projectRouteRefused,
	"/api/v1/admin/generic-accounts":     projectRouteRefused,
	"/api/v1/admin/generic-accounts/":    projectRouteRefused,
	"/api/v1/admin/logs":                 projectRouteRefused,
	"/api/v1/admin/oauth2/clients":       projectRouteRefused,
	"/api/v1/admin/oauth2/clients/":      projectRouteRefused,
	"/api/v1/admin/oauth2/revoke":        projectRouteRefused,
	"/api/v1/admin/oauth2/tokens":        projectRouteRefused,
	"/api/v1/admin/oauth2/tokens/revoke": projectRouteRefused,
	"/api/v1/admin/oauth2/tokens/scopes": projectRouteRefused,
	"/api/v1/admin/reservations":         projectRouteRefused,
	"/api/v1/admin/reservations/":        projectRouteRefused,
	"/api/v1/admin/reservations/health":  projectRouteRefused,
	"/api/v1/admin/reservations/windows": projectRouteRefused,
	"/api/v1/admin/site-apps":            projectRouteRefused,
	"/api/v1/admin/site-apps/":           projectRouteRefused,
	"/api/v1/admin/superuser":            projectRouteRefused,
	"/api/v1/admin/usage":                projectRouteRefused,
	"/api/v1/admin/users":                projectRouteRefused,
	"/api/v1/admin/users/":               projectRouteRefused,
	"/api/v1/dbmirror/test":              projectRouteRefused,

	// A site agent's own endpoints, for its own token, and the user's
	// clusters and annexes, whose records name no project.
	"/api/v1/agent/jobs":        projectRouteRefused,
	"/api/v1/agent/jobs/":       projectRouteRefused,
	"/api/v1/agent/jobs/status": projectRouteRefused,
	"/api/v1/agent/probe":       projectRouteRefused,
	"/api/v1/agent/session":     projectRouteRefused,
	"/api/v1/agent/tasks/":      projectRouteRefused,
	"/api/v1/agent/tasks/claim": projectRouteRefused,
	"/api/v1/annexes":           projectRouteRefused,
	"/api/v1/annexes/":          projectRouteRefused,
	"/api/v1/clusters":          projectRouteRefused,
	"/api/v1/clusters/":         projectRouteRefused,

	// Applications, templates and chats are the user's, in no project.
	"/api/v1/apps":                 projectRouteRefused,
	"/api/v1/apps/":                projectRouteRefused,
	"/api/v1/templates":            projectRouteRefused,
	"/api/v1/templates/":           projectRouteRefused,
	"/api/v1/chat":                 projectRouteRefused,
	"/api/v1/chat/info":            projectRouteRefused,
	"/api/v1/chat/scope":           projectRouteRefused,
	"/api/v1/jupyter/":             projectRouteRefused,
	"/api/v1/interactive/profiles": projectRouteRefused,
	"/api/v1/interactive/terminal": projectRouteRefused,

	"/api/v1/auth/logout": projectRouteOpen,
	"/api/v1/auth/me":     projectRouteOpen,

	"/api/v1/batches/":  projectRouteLimited,
	"/api/v1/calendar":  projectRouteLimited,
	"/api/v1/dashboard": projectRouteLimited,
	"/api/v1/issues":    projectRouteLimited,
	"/api/v1/metrics/":  projectRouteLimited,

	"/api/v1/dashboard/activity": projectRouteLimited,
	// The change feed behind the two job streams is not divided by project.
	"/api/v1/dashboard/activity/stream": projectRouteRefused,
	"/api/v1/jobs/watch":                projectRouteRefused,

	// The collector describes the pool. Advertising to it is refused below
	// (projectRouteOf).
	"/api/v1/collector/":             projectRouteOpen,
	"/api/v1/collector/pool-summary": projectRouteOpen,
	"/api/v1/collector/watch":        projectRouteOpen,
	"/api/v1/pool/drain-estimates":   projectRouteOpen,

	// Connected data, stored credentials and the connections to them.
	"/api/v1/connect":        projectRouteRefused,
	"/api/v1/connect/":       projectRouteRefused,
	"/api/v1/creds/service":  projectRouteRefused,
	"/api/v1/creds/service/": projectRouteRefused,
	"/api/v1/creds/user":     projectRouteRefused,
	"/api/v1/data":           projectRouteRefused,
	"/api/v1/data/":          projectRouteRefused,
	"/api/v1/integrations":   projectRouteRefused,
	"/api/v1/integrations/":  projectRouteRefused,
	"/api/v1/pickers":        projectRouteRefused,

	"/api/v1/jobs":           projectRouteLimited,
	"/api/v1/jobs/":          projectRouteLimited, // by path: projectJobRoute
	"/api/v1/jobs/archive":   projectRouteLimited,
	"/api/v1/jobs/dag":       projectRouteRefused, // DAGMan submits its node jobs itself
	"/api/v1/jobs/epochs":    projectRouteLimited,
	"/api/v1/jobs/transfers": projectRouteLimited,

	// The account's own access, grants, projects and keys.
	"/api/v1/me/access":               projectRouteRefused,
	"/api/v1/me/project":              projectRouteRefused,
	"/api/v1/oauth2/grants":           projectRouteRefused,
	"/api/v1/oauth2/grants/revoke":    projectRouteRefused,
	"/api/v1/placement/":              projectRouteRefused,
	"/api/v1/placement/admin/":        projectRouteRefused,
	"/api/v1/project-requests":        projectRouteRefused,
	"/api/v1/project-requests/":       projectRouteRefused,
	"/api/v1/projects":                projectRouteRefused,
	"/api/v1/projects/":               projectRouteRefused,
	"/api/v1/ssh/ca":                  projectRouteRefused,
	"/api/v1/ssh/certificate":         projectRouteRefused,
	"/api/v1/ssh/certificates":        projectRouteRefused,
	"/api/v1/ssh/certificates/revoke": projectRouteRefused,
	"/api/v1/ssh/device":              projectRouteRefused,
	"/api/v1/ssh/device/approve":      projectRouteRefused,
	"/api/v1/webhook-subscriptions":   projectRouteRefused,
	"/api/v1/webhook-subscriptions/":  projectRouteRefused,
	"/api/v1/webhooks":                projectRouteRefused,
	"/api/v1/webhooks/":               projectRouteRefused,

	"/api/v1/dbmirror/status": projectRouteOpen,
	"/api/v1/ping":            projectRouteOpen,
	"/api/v1/schedd/ping":     projectRouteOpen,
	"/api/v1/version":         projectRouteOpen,
	"/api/v1/webui/branding":  projectRouteOpen,
	"/api/v1/whoami":          projectRouteOpen,

	// A share URL carries its own authority, over the one thing it names.
	"/api/v1/share/data":    projectRouteOpen,
	"/api/v1/share/input":   projectRouteOpen,
	"/api/v1/share/jobfile": projectRouteOpen,
	"/api/v1/share/output":  projectRouteOpen,
	"/api/v1/share/watch":   projectRouteOpen,

	"/api/v1/utilization":          projectRouteLimited,
	"/api/v1/utilization/apply":    projectRouteLimited,
	"/api/v1/utilization/for-job/": projectRouteLimited,
	"/api/v1/utilization/jobs":     projectRouteLimited,
	"/api/v1/utilization/workflow": projectRouteLimited,
	"/api/v1/watches/":             projectRouteLimited,

	"/auth/cancel_device":        projectRouteOpen,
	"/auth/code":                 projectRouteOpen,
	"/auth/device_authorization": projectRouteOpen,

	"/branding.css":         projectRouteOpen,
	"/branding/":            projectRouteOpen,
	"/client/download":      projectRouteOpen,
	"/client/manifest":      projectRouteOpen,
	"/docs":                 projectRouteOpen,
	"/docs/oauth2-redirect": projectRouteOpen,
	"/healthz":              projectRouteOpen,
	"/install-ssh.sh":       projectRouteOpen,
	"/install.sh":           projectRouteOpen,
	"/llms.txt":             projectRouteOpen,
	"/login":                projectRouteOpen,
	"/logout":               projectRouteOpen,
	"/metrics":              projectRouteOpen,
	"/openapi.json":         projectRouteOpen,
	"/picker/":              projectRouteOpen,
	"/privacy":              projectRouteOpen,
	"/readyz":               projectRouteOpen,
	"/terms":                projectRouteOpen,

	"/idp/.well-known/jwks.json":            projectRouteOpen,
	"/idp/.well-known/openid-configuration": projectRouteOpen,
	"/idp/authorize":                        projectRouteOpen,
	"/idp/login":                            projectRouteOpen,
	"/idp/token":                            projectRouteOpen,
	"/idp/userinfo":                         projectRouteOpen,

	// MCP applies the limit tool by tool: mcpserver's projectTools.
	"/mcp":             projectRouteLimited,
	"/mcp/message":     projectRouteLimited,
	"/mcp/{$}":         projectRouteLimited,
	"/mcp/server-card": projectRouteOpen,
	"/mcp/setup":       projectRouteOpen,

	"/mcp/oauth2/authorize":        projectRouteOpen,
	"/mcp/oauth2/callback":         projectRouteOpen,
	"/mcp/oauth2/consent":          projectRouteOpen,
	"/mcp/oauth2/device/authorize": projectRouteOpen,
	"/mcp/oauth2/device/verify":    projectRouteOpen,
	"/mcp/oauth2/introspect":       projectRouteOpen,
	"/mcp/oauth2/register":         projectRouteOpen,
	"/mcp/oauth2/revoke":           projectRouteOpen,
	"/mcp/oauth2/token":            projectRouteOpen,
	"/oauth2/authorize":            projectRouteOpen,
	"/oauth2/callback":             projectRouteOpen,
	"/oauth2/consent":              projectRouteOpen,
	"/oauth2/device/authorize":     projectRouteOpen,
	"/oauth2/device/verify":        projectRouteOpen,
	"/oauth2/introspect":           projectRouteOpen,
	"/oauth2/register":             projectRouteOpen,
	"/oauth2/revoke":               projectRouteOpen,
	"/oauth2/token":                projectRouteOpen,
}

// projectJobRoutes are the paths below /api/v1/jobs/{id}/ that apply the
// limit, by their first segment; "" is the job itself. A path not here is
// refused.
var projectJobRoutes = map[string]projectRoute{
	"":                 projectRouteLimited,
	"dag":              projectRouteRefused,
	"files":            projectRouteLimited,
	"hold":             projectRouteLimited,
	"input":            projectRouteLimited,
	"jobfile":          projectRouteLimited,
	"log":              projectRouteLimited,
	"match-analysis":   projectRouteLimited,
	"output":           projectRouteLimited,
	"peek":             projectRouteLimited,
	"proxy":            projectRouteLimited,
	"release":          projectRouteLimited,
	"runtime-estimate": projectRouteLimited,
	"similar":          projectRouteLimited,
	"ssh":              projectRouteLimited,
	"stderr":           projectRouteLimited,
	"stdout":           projectRouteLimited,
	"vnc":              projectRouteLimited,
	"warm":             projectRouteLimited,
	"watch":            projectRouteLimited,
}

// projectRouteOf classifies a request by the pattern that serves it.
func projectRouteOf(pattern, method, path string) projectRoute {
	class := projectRoutes[pattern]
	switch pattern {
	case "/api/v1/jobs/":
		_, sub, _ := strings.Cut(strings.TrimPrefix(path, pattern), "/")
		action, _, _ := strings.Cut(sub, "/")
		return projectJobRoutes[action]
	case "/api/v1/collector/":
		if method != http.MethodGet && method != http.MethodHead {
			return projectRouteRefused
		}
	}
	return class
}

// grantProjectLimit is the project a grant limits its bearer to, or "": the
// one chosen at consent, else the one its project scope names.
func grantProjectLimit(ar fosite.Requester) string {
	if s, ok := sessionFrom(ar); ok && s.ProjectLimit != "" {
		return s.ProjectLimit
	}
	return scopeProject(ar.GetGrantedScopes())
}

// grantScopes is what a token is minted from for ar: its granted scopes, and
// the project scope of its limit.
func grantScopes(ar fosite.Requester) []string {
	return withProjectScope(ar.GetGrantedScopes(), grantProjectLimit(ar))
}

// withProjectScope is scopes, with project's scope added unless project is
// "" or scopes already name one.
func withProjectScope(scopes []string, project string) []string {
	if project == "" || scopeProject(scopes) != "" {
		return scopes
	}
	return append(slices.Clone(scopes), projectScope(project))
}

// projectLimit is the limit a bearer's grant carries: the project, and the
// account and sign-in identity the grant is for.
type projectLimit struct {
	project, username, identity string
}

// projectLimitRecheck is how often a limited caller's membership of its
// project is read again.
const projectLimitRecheck = time.Minute

// projectLimitGate applies a project limit to r. It returns the request to
// serve, and false when it has answered it instead: the route does not apply
// the limit, or the account may no longer use the project.
//
// done is called when the request has been served.
func (h *Handler) projectLimitGate(w http.ResponseWriter, r *http.Request) (limited *http.Request, done func(), ok bool) {
	done = func() {}
	lim, err := h.requestProjectLimit(r)
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Could not read the grant behind a bearer token",
			"method", r.Method, "path", r.URL.Path, "error", err)
		h.writeError(w, http.StatusServiceUnavailable, "This token could not be checked right now; try again.")
		return r, done, false
	}
	if lim.project == "" || h.mux == nil {
		return r, done, true
	}
	_, pattern := h.mux.Handler(r)
	class := projectRouteOf(pattern, r.Method, r.URL.Path)
	if class == projectRouteRefused {
		h.writeError(w, http.StatusForbidden, fmt.Sprintf(
			"This sign-in is limited to project %s, and this is not available to a sign-in limited to a project.", lim.project))
		return r, done, false
	}
	ctx := r.Context()
	project := lim.project
	if class == projectRouteLimited {
		project, err = h.projectLimits.check(ctx, h, lim)
		if errors.Is(err, errProjectRefused) {
			h.writeError(w, http.StatusForbidden, capitalize(err.Error())+".")
			return r, done, false
		}
		if err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Could not check a limited sign-in's project",
				"project", lim.project, "username", lim.username, "error", err)
			h.writeError(w, http.StatusServiceUnavailable, "This sign-in's project could not be checked right now; try again.")
			return r, done, false
		}
		ctx, done = h.endWithProjectLimit(ctx, lim)
	}
	ctx = ownerscope.WithProject(ctx, project)
	ctx = htcondor.WithSubmitProject(ctx, project)
	return r.WithContext(ctx), done, true
}

// requestProjectLimit is the limit of the bearer on r, or none.
func (h *Handler) requestProjectLimit(r *http.Request) (projectLimit, error) {
	if h.oauth2Provider == nil {
		return projectLimit{}, nil
	}
	for _, bearer := range gateBearers(r) {
		e, err := h.confinedBearers.entry(r.Context(), h, bearer)
		if err != nil {
			return projectLimit{}, err
		}
		if e.limit.project != "" {
			return e.limit, nil
		}
	}
	return projectLimit{}, nil
}

// endWithProjectLimit is ctx for one request, cancelled if the account
// stops being able to use the project while the request is still being
// served, as a stream or a terminal may be for hours.
func (h *Handler) endWithProjectLimit(ctx context.Context, lim projectLimit) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	var recheck func()
	recheck = func() {
		if _, err := h.projectLimits.check(ctx, h, lim); errors.Is(err, errProjectRefused) {
			cancel()
			return
		}
		h.projectLimits.after(ctx, recheck)
	}
	h.projectLimits.after(ctx, recheck)
	return ctx, cancel
}

// projectLimitCache remembers for projectLimitRecheck which accounts may use
// which projects.
type projectLimitCache struct {
	mu      sync.Mutex
	entries map[projectLimit]projectLimitEntry
	// recheck overrides projectLimitRecheck when positive.
	recheck time.Duration
}

type projectLimitEntry struct {
	project string
	err     error // nil, or an errProjectRefused
	until   time.Time
}

const projectLimitCacheMax = 10000

func (c *projectLimitCache) interval() time.Duration {
	if c.recheck > 0 {
		return c.recheck
	}
	return projectLimitRecheck
}

// after runs f once, an interval from now, unless ctx is done first.
func (c *projectLimitCache) after(ctx context.Context, f func()) {
	t := time.AfterFunc(c.interval(), func() {
		if ctx.Err() == nil {
			f()
		}
	})
	context.AfterFunc(ctx, func() { t.Stop() })
}

// check is lim's project as its record spells it, when the account may use
// it now, on the terms a token naming it is minted (grantProject). The
// error is errProjectRefused when it may not, and any other when that could
// not be read, which is not remembered.
func (c *projectLimitCache) check(ctx context.Context, h *Handler, lim projectLimit) (string, error) {
	now := time.Now()
	c.mu.Lock()
	e, ok := c.entries[lim]
	c.mu.Unlock()
	if ok && now.Before(e.until) {
		return e.project, e.err
	}
	project, err := h.checkProjectLimit(ctx, lim)
	if err != nil && !errors.Is(err, errProjectRefused) {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil || len(c.entries) >= projectLimitCacheMax {
		c.entries = make(map[projectLimit]projectLimitEntry)
	}
	c.entries[lim] = projectLimitEntry{project: project, err: err, until: now.Add(c.interval())}
	return project, err
}

// checkProjectLimit is check without the cache.
func (h *Handler) checkProjectLimit(ctx context.Context, lim projectLimit) (string, error) {
	if h.multi != nil {
		return "", fmt.Errorf("%w: this server has no project records to check %s against", errProjectRefused, lim.project)
	}
	bound, err := h.placementSubjectBound(ctx, lim.username, lim.identity)
	if errors.Is(err, errPlacementGrantIdentity) {
		return "", fmt.Errorf("%w: %s is no longer assigned by the sign-in that approved this", errProjectRefused, lim.username)
	}
	if err != nil {
		return "", err
	}
	return h.grantProject(ctx, lim.username, []string{projectScope(lim.project)}, bound)
}

// liveJobSubpaths are the paths below /api/v1/jobs/{id}/ that reach a
// running job by its id alone, with no constraint to carry a scope.
var liveJobSubpaths = map[string]bool{"peek": true, "ssh": true, "warm": true, "vnc": true, "proxy": true}

// projectJobLive reports whether a limited caller may use the live job
// cluster.proc: it is in the queue, the caller's own, and in the caller's
// project. It answers the request when not.
//
// It guards liveJobSubpaths, which nothing else applies the limit to. A yes
// is remembered for projectLimitRecheck: a page served through the job proxy
// is many requests.
func (h *Handler) projectJobLive(w http.ResponseWriter, r *http.Request, jobID string) bool {
	project := ownerscope.Project(r.Context())
	if project == "" {
		return true
	}
	cluster, proc, err := parseJobID(jobID)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("Invalid job ID: %v", err))
		return false
	}
	ctx, _, err := h.requireAuthentication(r)
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return false
	}
	key := liveJobKey{
		actor: htcondor.GetAuthenticatedUserFromContext(ctx), project: strings.ToLower(project),
		cluster: cluster, proc: proc,
	}
	if h.projectLiveJobs.known(key) {
		return true
	}
	constraint, err := h.jobOwnerScope(ctx, r, cluster, proc, jobScopeMutate)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	ad, err := h.scheddJobQuery(ctx, constraint)
	if err != nil {
		h.writeError(w, http.StatusBadGateway, fmt.Sprintf("Could not read the job: %v", err))
		return false
	}
	if ad == nil {
		h.writeError(w, http.StatusNotFound, "Job not found")
		return false
	}
	h.projectLiveJobs.remember(key)
	return true
}

type liveJobKey struct {
	actor, project string
	cluster, proc  int
}

// liveJobCache holds the jobs projectJobLive has said yes to.
type liveJobCache struct {
	mu   sync.Mutex
	jobs map[liveJobKey]time.Time
}

const liveJobCacheMax = 10000

func (c *liveJobCache) known(k liveJobKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Before(c.jobs[k])
}

func (c *liveJobCache) remember(k liveJobKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.jobs == nil || len(c.jobs) >= liveJobCacheMax {
		c.jobs = make(map[liveJobKey]time.Time)
	}
	c.jobs[k] = time.Now().Add(projectLimitRecheck)
}

// limitProjects is projects, narrowed for a caller limited to a project to
// that one.
func limitProjects(ctx context.Context, projects []string) []string {
	limit := ownerscope.Project(ctx)
	if limit == "" {
		return projects
	}
	for _, p := range projects {
		if strings.EqualFold(p, limit) {
			return []string{limit}
		}
	}
	return nil
}

// refuseConnectedData refuses a submission that uses the caller's connected
// data while the caller is limited to a project.
func refuseConnectedData(ctx context.Context) error {
	project := ownerscope.Project(ctx)
	if project == "" {
		return nil
	}
	return fmt.Errorf("%w, %s: it cannot use connected data", htcondor.ErrOutsideProject, project)
}

// writeOutsideProject answers 403 for a submission or an edit refused for
// the caller's project limit. It reports whether err was one.
func (h *Handler) writeOutsideProject(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, htcondor.ErrOutsideProject) {
		return false
	}
	h.writeError(w, http.StatusForbidden, capitalize(err.Error()))
	return true
}
