// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package httpserver

// Site agents: a user's program on a cluster's login node, which
// connects back to this server. See design_notes/SITE_AGENT.md.
//
// Three kinds of caller reach this file, each with its own credential:
//
//   - anyone, for the install script and the builds (siteagent_dist.go);
//   - the user, with any credential this server accepts, for their
//     clusters and to approve an agent's enrollment;
//   - the agent, with an OAuth2 token of the built-in htcondor-site-agent
//     client and scope site-agent, for its session and its tasks. That
//     token is refused everywhere else (IntrospectAccessToken), because a
//     grant with no condor: scope would otherwise be minted READ as its
//     user by the legacy MCP mapping.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ory/fosite"
	"golang.org/x/time/rate"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// SiteAgentConfig is HTTP_API_SITE_AGENT and its related settings.
type SiteAgentConfig struct {
	Enabled bool
	// Groups is HTTP_API_SITE_AGENT_GROUPS, unparsed. Empty is nobody.
	Groups string
	// Dir is where agent builds are found first.
	Dir string
	// MinVersion is the oldest agent accepted; empty accepts any.
	MinVersion string
	// Lease is how long a session holds its cluster without renewing.
	Lease time.Duration

	MaxClustersPerUser    int
	MaxClusters           int
	MaxPendingEnrollments int
	MaxPendingTasks       int

	// Remote jobs: active jobs per user, the largest input relayed,
	// and concurrent transfers per user and in all.
	MaxActiveJobs       int
	MaxInputBytes       int64
	MaxTransfersPerUser int
	MaxTransfers        int

	// HoldAfter is how long an agent may be silent before its jobs are
	// held (HTTP_API_SITE_AGENT_HOLD_AFTER).
	HoldAfter time.Duration
	// CacheLimit, when positive, lowers each agent's input cache limit
	// (HTTP_API_SITE_AGENT_CACHE_LIMIT).
	CacheLimit int64
	// Now is the clock of the away sweep and its holds; time.Now when
	// nil. Tests replace it.
	Now func() time.Time

	// ClaimWait is the longest a task claim waits for work. Tests
	// shorten it.
	ClaimWait time.Duration
	// TransferPeerWait is how long one side of a transfer waits for the
	// other. Tests shorten it.
	TransferPeerWait time.Duration
	// JobCreateRate and JobCreateBurst bound how fast one user creates
	// remote jobs. Tests lower them.
	JobCreateRate  float64
	JobCreateBurst int
	// SelfBuild says this server's binary runs as an agent
	// (`htcondor-api site-agent`), so it may be served as the build for
	// its own platform.
	SelfBuild bool
}

func (c SiteAgentConfig) withDefaults() SiteAgentConfig {
	if c.Lease <= 0 {
		c.Lease = knobs.SiteAgentLease.Default()
	}
	if c.MaxClustersPerUser <= 0 {
		c.MaxClustersPerUser = int(knobs.SiteAgentMaxClustersPerUser.Default())
	}
	if c.MaxClusters <= 0 {
		c.MaxClusters = int(knobs.SiteAgentMaxClusters.Default())
	}
	if c.MaxPendingEnrollments <= 0 {
		c.MaxPendingEnrollments = int(knobs.SiteAgentMaxPendingEnrollments.Default())
	}
	if c.MaxPendingTasks <= 0 {
		c.MaxPendingTasks = int(knobs.SiteAgentMaxPendingTasks.Default())
	}
	if c.ClaimWait <= 0 {
		c.ClaimWait = siteAgentClaimWait
	}
	if c.MaxActiveJobs <= 0 {
		c.MaxActiveJobs = int(knobs.SiteAgentMaxActiveJobs.Default())
	}
	if c.MaxInputBytes <= 0 {
		c.MaxInputBytes = knobs.SiteAgentMaxInputBytes.Default()
	}
	if c.MaxTransfersPerUser <= 0 {
		c.MaxTransfersPerUser = int(knobs.SiteAgentMaxTransfersPerUser.Default())
	}
	if c.MaxTransfers <= 0 {
		c.MaxTransfers = int(knobs.SiteAgentMaxTransfers.Default())
	}
	if c.TransferPeerWait <= 0 {
		c.TransferPeerWait = siteRelayPeerWait
	}
	if c.JobCreateRate <= 0 {
		c.JobCreateRate = siteJobCreateRate
	}
	if c.JobCreateBurst <= 0 {
		c.JobCreateBurst = siteJobCreateBurst
	}
	if c.HoldAfter <= 0 {
		c.HoldAfter = knobs.SiteAgentHoldAfter.Default()
	}
	return c
}

func (c SiteAgentConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Fixed limits. The knobs are the ones an operator would plausibly
// change; these are the protocol's own.
const (
	siteAgentClaimWait       = 60 * time.Second
	siteAgentClaimMax        = 10 // tasks per claim
	siteAgentClaimsPerSess   = 2  // concurrent claims per cluster
	siteAgentRequestRate     = 10 // agent requests per second per cluster
	siteAgentRequestBurst    = 50
	siteAgentDeviceCodeTTL   = 10 * time.Minute // what HandleDeviceAuthorizationRequest gives
	siteAgentTaskKeep        = 7 * 24 * time.Hour
	siteAgentProbeTaskLease  = 2 * time.Minute
	siteAgentProbeAttempts   = 3
	siteAgentSessionBodyMax  = 64 << 10
	siteAgentDecisionBodyMax = 16 << 10
)

// siteEnrollmentNotFound is every refusal of a code, alike, so the
// answers do not tell which codes exist.
const siteEnrollmentNotFound = "No agent enrollment is waiting with that code. It may have expired; start the agent's enrollment again."

var (
	errSiteAgentToken    = errors.New("a site agent's token is accepted only by the agent endpoints (/api/v1/agent/)")
	errNotSiteAgentToken = errors.New("not a site agent's token")

	siteSessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	siteTaskIDPattern    = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// isSiteAgentGrant reports whether a grant is a site agent's: issued to
// the built-in client, or carrying its scope.
//
// Either is enough. The client can ask for nothing else, and no other
// client is offered the scope, but each check stands on its own so that
// neither depends on the other staying true.
func isSiteAgentGrant(ar fosite.Requester) bool {
	if ar == nil {
		return false
	}
	if c := ar.GetClient(); c != nil && c.GetID() == siteagent.ClientID {
		return true
	}
	return slices.Contains(ar.GetGrantedScopes(), siteagent.Scope) ||
		slices.Contains(ar.GetRequestedScopes(), siteagent.Scope)
}

func (h *Handler) siteAgents() *siteAgentStore { return &siteAgentStore{db: h.db} }

// startSiteAgents creates the agent's OAuth2 client and prunes finished
// tasks.
func (h *Handler) startSiteAgents(ctx context.Context) {
	if !h.siteAgent.Enabled {
		return
	}
	if h.oauth2Provider == nil {
		h.logger.Warn(logging.DestinationHTTP,
			"Site agents are enabled but OAuth2 is not configured; agents cannot sign in",
			"setting", knobs.SiteAgent.Name())
		return
	}
	if err := h.seedSiteAgentClient(ctx); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Could not create the site agent's OAuth2 client", "error", err)
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if err := h.siteAgents().prune(ctx, siteAgentTaskKeep, time.Now()); err != nil && ctx.Err() == nil {
				h.logger.Warn(logging.DestinationHTTP, "Pruning finished site agent tasks failed", "error", err)
			}
			if err := h.siteAgents().pruneJobs(ctx, siteJobKeep, time.Now()); err != nil && ctx.Err() == nil {
				h.logger.Warn(logging.DestinationHTTP, "Pruning cleaned-up remote jobs failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		t := time.NewTicker(siteAwaySweepEvery(h.siteAgent.HoldAfter))
		defer t.Stop()
		for {
			h.holdAwaySiteJobs(ctx, h.siteAgent.now())
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// seedSiteAgentClient makes sure the public client agents sign in as
// exists. Public, with no secret, as the SSH gateway's: the device grant
// authenticates no client, so a secret would protect nothing and would
// have to be shipped in every agent.
func (h *Handler) seedSiteAgentClient(ctx context.Context) error {
	storage := h.oauth2Provider.GetStorage()
	if _, err := storage.GetClient(ctx, siteagent.ClientID); err == nil {
		return nil
	}
	client := &fosite.DefaultClient{
		ID:         siteagent.ClientID,
		GrantTypes: []string{deviceCodeGrant, "refresh_token"},
		Scopes:     siteagent.Scopes,
		Public:     true,
	}
	if err := storage.CreateClient(ctx, client); err != nil {
		return fmt.Errorf("creating the site agent OAuth2 client: %w", err)
	}
	h.markSeededClient(ctx, siteagent.ClientID, "Site agent")
	h.logger.Info(logging.DestinationHTTP, "Created the site agent OAuth2 client", "client_id", siteagent.ClientID)
	return nil
}

// siteAgentEnrollmentReport checks a site agent's device authorization
// request: the feature is on, the scope is the agent's alone, the report
// is valid, and there is room for another pending enrollment. It returns
// the report re-encoded, or the refusal as (status, OAuth error, message).
func (h *Handler) siteAgentEnrollmentReport(ctx context.Context, r *http.Request, scopes []string) (string, int, string, string) {
	if !h.siteAgent.Enabled {
		return "", http.StatusServiceUnavailable, "temporarily_unavailable",
			"Site agents are not enabled on this server (" + knobs.SiteAgent.Name() + ")"
	}
	if !slices.Equal(slices.Sorted(slices.Values(scopes)), slices.Sorted(slices.Values(siteagent.Scopes))) {
		return "", http.StatusBadRequest, "invalid_scope",
			"A site agent asks for scopes " + strings.Join(siteagent.Scopes, " ") + " and nothing else"
	}
	report, err := siteagent.ParseEnrollmentReport(r.FormValue(siteagent.ReportFormField))
	if err != nil {
		return "", http.StatusBadRequest, "invalid_request", "The agent's report is not valid: " + err.Error()
	}
	pending, err := h.oauth2Provider.GetStorage().CountPendingDeviceCodes(ctx, siteagent.ClientID, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Counting pending site agent enrollments failed", "error", err)
		return "", http.StatusServiceUnavailable, "temporarily_unavailable", "Could not start an enrollment; try again"
	}
	if pending >= h.siteAgent.MaxPendingEnrollments {
		h.logger.Warn(logging.DestinationSecurity, "Refusing a site agent enrollment: too many are pending",
			"pending", pending, "setting", knobs.SiteAgentMaxPendingEnrollments.Name())
		if h.auditThrottle.allow("siteagent.pending\x00"+clientIP(r, h.trustedProxies), auditRefusalEvery, time.Now()) {
			h.auditSiteEnrollment(r, "", "", audit.OutcomeDenied, "too_many_pending", report.Platform.Host, report.Platform.User, nil)
		}
		return "", http.StatusTooManyRequests, "temporarily_unavailable",
			"Too many agent enrollments are waiting for approval on this server; try again later"
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return "", http.StatusInternalServerError, "server_error", "Could not record the agent's report"
	}
	h.logger.Info(logging.DestinationSecurity, "Site agent enrollment started",
		"host", report.Platform.Host, "remote_user", report.Platform.User,
		"source", actorResolveSource(r, h.trustedProxies))
	return string(raw), 0, "", ""
}

// siteAgentReport reads the report a site agent's device code carries.
func siteAgentReport(request fosite.Requester) (siteagent.EnrollmentReport, bool) {
	if request == nil || request.GetClient() == nil || request.GetClient().GetID() != siteagent.ClientID {
		return siteagent.EnrollmentReport{}, false
	}
	// Parsed again rather than trusted: it was checked on the way in,
	// and this is the gate in front of an approval.
	report, err := siteagent.ParseEnrollmentReport(request.GetRequestForm().Get(siteagent.ReportFormField))
	if err != nil {
		return siteagent.EnrollmentReport{}, false
	}
	return report, true
}

// siteAgentApprovePath is the web UI page that approves a site agent's
// code: it shows what the agent reported and asks for the cluster's name.
const siteAgentApprovePath = "/annexes/approve"

func isSiteAgentRequest(request fosite.Requester) bool {
	return request != nil && request.GetClient() != nil && request.GetClient().GetID() == siteagent.ClientID
}

// siteAgentApproveRedirect is where the device verification page sends
// a site agent's code: the web UI's approval, when the UI is compiled in
// (embedded), and "" otherwise. The agent prints the verification URL
// this server advertises, so this is what makes that link work.
func siteAgentApproveRedirect(request fosite.Requester, userCode string, embedded bool) string {
	if !embedded || !isSiteAgentRequest(request) {
		return ""
	}
	return siteAgentApprovePath + "?user_code=" + url.QueryEscape(userCode)
}

// refuseSiteAgentDeviceCode keeps the generic consent page away from a
// site agent's code: approving there would skip naming the cluster, and
// the grant would serve none. The agent endpoints refuse such a grant
// anyway; this says why up front. A server with the web UI redirects
// such a code to its approval page first (siteAgentApproveRedirect).
func (h *Handler) refuseSiteAgentDeviceCode(w http.ResponseWriter, request fosite.Requester) bool {
	if !isSiteAgentRequest(request) {
		return false
	}
	h.writeHTMLError(w, "This code signs in a site agent. Approve it as yourself with POST "+
		siteagent.PathEnrollments+"/<code>.")
	return true
}

// siteAgentsOffered is whether the cluster endpoints serve users: site
// agents are on, and this server can sign them in.
func (h *Handler) siteAgentsOffered() bool {
	return h.siteAgent.Enabled && h.oauth2Provider != nil && h.db != nil
}

// siteAgentGroupsAllow is whether a session's groups may enroll agents,
// as siteAgentGroupRefusal decides for a request.
func (h *Handler) siteAgentGroupsAllow(groups []string) bool {
	return slices.Contains(h.siteAgentGroups, jobIDTokenEveryone) || groupListMatches(h.siteAgentGroups, groups)
}

// requireSiteAgents answers 503 naming the setting when site agents are
// off, or when this server cannot sign them in.
func (h *Handler) requireSiteAgents(w http.ResponseWriter) bool {
	if !h.siteAgent.Enabled {
		h.writeError(w, http.StatusServiceUnavailable,
			"Site agents are not enabled on this server ("+knobs.SiteAgent.Name()+")")
		return false
	}
	if h.oauth2Provider == nil || h.db == nil {
		h.writeError(w, http.StatusServiceUnavailable,
			"Site agents need OAuth2 and the application database, and this server has not got both")
		return false
	}
	return true
}

// siteAgentUser authenticates a user's request to the cluster
// endpoints, with any credential this server accepts. It returns the
// authenticated context and the owner the clusters are filed under.
//
// A state-changing request carried only by a browser session must come
// from this origin as JSON, as the SSH approval requires: the cookie
// would otherwise ride along on any site's form post.
func (h *Handler) siteAgentUser(w http.ResponseWriter, r *http.Request) (context.Context, string, bool) {
	if !h.requireSiteAgents(w) {
		return nil, "", false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !hasBearerCredential(r) {
		if err := h.requireSameOrigin(r); err != nil {
			h.writeError(w, http.StatusForbidden, err.Error())
			return nil, "", false
		}
		if r.Method == http.MethodPost && !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			h.writeError(w, http.StatusUnsupportedMediaType, "Send application/json")
			return nil, "", false
		}
	}
	ctx, _, err := h.requireAuthentication(r)
	if err != nil {
		h.writeError(w, http.StatusUnauthorized, "Authentication required: "+err.Error())
		return nil, "", false
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		h.writeError(w, http.StatusUnauthorized, "Authentication required")
		return nil, "", false
	}
	// Clusters are filed under Owner, the part of the actor before the
	// "@". A condor_placementd account's domain need not be UID_DOMAIN,
	// so its Owner can be a local user's (see ownerscope.WithUserScope).
	if ownerscope.UserScoped(ctx) {
		h.writeError(w, http.StatusForbidden, "Site agents are not available to an account assigned by condor_placementd")
		return nil, "", false
	}
	return ctx, ownerFromActor(actor), true
}

// siteAgentGroupRefusal refuses a caller outside HTTP_API_SITE_AGENT_GROUPS,
// reading membership as jobIDTokenGroupRefusal does.
func (h *Handler) siteAgentGroupRefusal(ctx context.Context, r *http.Request) (int, string) {
	if slices.Contains(h.siteAgentGroups, jobIDTokenEveryone) {
		return 0, ""
	}
	if len(h.siteAgentGroups) == 0 {
		return http.StatusForbidden, "Enrolling site agents is not available to anyone on this access point (" +
			knobs.SiteAgentGroups.Name() + " is unset)"
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	var groups []string
	answered := false
	if session, ok := h.getSessionFromRequest(r); ok && session.Username == actor {
		groups, answered = session.Groups, true
	} else {
		groups, answered = h.liveGroupsFor(ctx, actor)
	}
	if !answered {
		return http.StatusForbidden, "Enrolling site agents is limited to certain groups, and this server " +
			"cannot read yours from this request; sign in to the web interface and try again"
	}
	if !groupListMatches(h.siteAgentGroups, groups) {
		return http.StatusForbidden, "Enrolling site agents is not available to you on this access point"
	}
	return 0, ""
}

// handleSiteClusters serves GET /api/v1/clusters: the caller's clusters.
func (h *Handler) handleSiteClusters(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	_, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	rows, err := h.siteAgents().list(r.Context(), owner)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Listing clusters failed", "owner", owner, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not list clusters")
		return
	}
	now := time.Now()
	out := siteagent.ClusterList{Clusters: make([]siteagent.Cluster, 0, len(rows))}
	for _, c := range rows {
		out.Clusters = append(out.Clusters, c.view(now, false))
	}
	h.writeJSON(w, http.StatusOK, out)
}

// handleSiteCluster serves everything under /api/v1/clusters/:
//
//	GET, POST  /api/v1/clusters/enrollments/<user code>
//	POST       /api/v1/clusters/jobs/status
//	POST       /api/v1/clusters/transfers/wanted
//	GET, DELETE /api/v1/clusters/<name>
//	POST       /api/v1/clusters/<name>/probe
//	...        /api/v1/clusters/<name>/jobs/<key>[/...] (siteagent_jobs_handlers.go)
func (h *Handler) handleSiteCluster(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, siteagent.PathClusters+"/"), "/")
	parts := strings.Split(rest, "/")
	switch {
	case r.URL.Path == siteagent.PathClusterJobsStatus:
		h.handleSiteJobsStatus(w, r)
	case r.URL.Path == siteagent.PathTransfersWanted:
		h.handleSiteTransfersWanted(w, r)
	case len(parts) >= 3 && parts[1] == "jobs":
		h.handleSiteJobRequest(w, r, siteJobPath{cluster: parts[0], key: parts[2], rest: parts[3:]})
	case len(parts) == 2 && parts[0] == "enrollments":
		h.handleSiteEnrollment(w, r, parts[1])
	case len(parts) == 1 && parts[0] != "" && parts[0] != "enrollments":
		h.handleSiteClusterItem(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "probe":
		h.handleSiteClusterProbe(w, r, parts[0])
	default:
		h.writeError(w, http.StatusNotFound, "Not found")
	}
}

func (h *Handler) handleSiteClusterItem(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	store := h.siteAgents()
	if r.Method == http.MethodGet {
		c, err := store.get(ctx, owner, name)
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Reading a cluster failed", "owner", owner, "cluster", name, "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not read the cluster")
			return
		}
		if c == nil {
			h.writeError(w, http.StatusNotFound, "You have no cluster named "+strconv.Quote(name))
			return
		}
		h.writeJSON(w, http.StatusOK, c.view(time.Now(), true))
		return
	}

	if r.URL.Query().Get("force") != "true" {
		if c, err := store.get(ctx, owner, name); err == nil && c != nil {
			if n, err := store.activeJobs(ctx, c.ID); err == nil && n > 0 {
				h.writeError(w, http.StatusConflict, fmt.Sprintf(
					"Cluster %s has %d active remote jobs. Remove them first, or remove the cluster with ?force=true, "+
						"which leaves its batch jobs running on the cluster unwatched.", name, n))
				return
			}
		}
	}
	grant, found, err := store.remove(ctx, owner, name)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Removing a cluster failed", "owner", owner, "cluster", name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not remove the cluster")
		return
	}
	if !found {
		h.writeError(w, http.StatusNotFound, "You have no cluster named "+strconv.Quote(name))
		return
	}
	h.revokeSiteAgentGrant(ctx, grant, owner, name, "cluster removed")
	h.notifyAnnexClusters(owner)
	h.logger.Info(logging.DestinationSecurity, "Cluster removed and its agent signed out", "owner", owner, "cluster", name)
	removed := h.appEvent(r, audit.AppSiteAgentClusterRemoved, owner, audit.OutcomeSuccess)
	removed.Target = owner
	removed.Subject = name
	h.recordApp(r.Context(), removed)
	w.WriteHeader(http.StatusNoContent)
}

// revokeSiteAgentGrant ends an agent's tokens. The binding is already
// gone, which alone stops them working here; revoking also stops them
// refreshing.
func (h *Handler) revokeSiteAgentGrant(ctx context.Context, grant, owner, cluster, why string) {
	if grant == "" {
		return
	}
	if _, err := h.oauth2Provider.GetStorage().RevokeGrant(ctx, grant); err != nil {
		h.logger.Warn(logging.DestinationSecurity, "Could not revoke a site agent's tokens; the agent endpoints refuse them regardless",
			"owner", owner, "cluster", cluster, "reason", why, "error", err)
	}
}

func (h *Handler) handleSiteClusterProbe(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	store := h.siteAgents()
	c, err := store.get(ctx, owner, name)
	if err != nil || c == nil {
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Reading a cluster failed", "owner", owner, "cluster", name, "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not read the cluster")
			return
		}
		h.writeError(w, http.StatusNotFound, "You have no cluster named "+strconv.Quote(name))
		return
	}
	payload, _ := json.Marshal(siteagent.ProbeTask{})
	id, err := store.enqueue(ctx, c.ID, siteagent.TaskProbe, payload, siteAgentProbeTaskLease,
		siteAgentProbeAttempts, h.siteAgent.MaxPendingTasks, time.Now())
	if errors.Is(err, errSiteTaskQueueFull) {
		h.writeError(w, http.StatusTooManyRequests, err.Error())
		return
	}
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Queuing a probe failed", "owner", owner, "cluster", name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not queue the probe")
		return
	}
	h.siteAgentWake.wake(c.ID)
	h.writeJSON(w, http.StatusAccepted, map[string]string{"task_id": id})
}

// handleSiteEnrollment serves GET (what is asking) and POST (approve or
// deny) for a pending agent enrollment.
//
// Like the SSH approval endpoints, every lookup spends rate-limit
// budget, and every refusal of a code looks the same, so this cannot be
// used to find which codes exist.
func (h *Handler) handleSiteEnrollment(w http.ResponseWriter, r *http.Request, rawCode string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, owner, ok := h.siteAgentUser(w, r)
	if !ok {
		return
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if !h.sshConsentAllow(r, actor) {
		h.writeError(w, http.StatusTooManyRequests, "Too many attempts. Wait a moment and try again.")
		return
	}
	userCode := strings.ToUpper(strings.TrimSpace(rawCode))
	storage := h.oauth2Provider.GetStorage()
	if userCode == "" || !storage.DeviceCodeIsPending(ctx, userCode) {
		h.writeError(w, http.StatusNotFound, siteEnrollmentNotFound)
		return
	}
	_, request, err := storage.GetDeviceCodeSessionByUserCode(ctx, userCode)
	if err != nil {
		h.writeError(w, http.StatusNotFound, siteEnrollmentNotFound)
		return
	}
	report, ok := siteAgentReport(request)
	if !ok {
		h.writeError(w, http.StatusNotFound, siteEnrollmentNotFound)
		return
	}
	store := h.siteAgents()

	if r.Method == http.MethodGet {
		view := siteagent.Enrollment{
			UserCode:  userCode,
			Report:    report,
			ExpiresAt: request.GetRequestedAt().Add(siteAgentDeviceCodeTTL).UTC(),
		}
		if report.SuggestedCluster != "" {
			if c, err := store.get(ctx, owner, report.SuggestedCluster); err == nil && c != nil {
				view.Existing = true
			}
		}
		h.writeJSON(w, http.StatusOK, view)
		return
	}

	var decision siteagent.EnrollmentDecision
	setBodyLimit(w, r, siteAgentDecisionBodyMax)
	if err := json.NewDecoder(r.Body).Decode(&decision); err != nil {
		h.writeError(w, http.StatusBadRequest, "Could not read the request body")
		return
	}
	switch decision.Action {
	case "deny":
		if err := storage.DenyDeviceCodeSession(ctx, userCode); err != nil {
			if errors.Is(err, fosite.ErrNotFound) {
				h.writeError(w, http.StatusNotFound, siteEnrollmentNotFound)
				return
			}
			h.logger.Error(logging.DestinationHTTP, "Denying a site agent enrollment failed", "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not record the refusal")
			return
		}
		h.logger.Info(logging.DestinationSecurity, "Site agent enrollment denied", "owner", owner,
			"host", report.Platform.Host, "remote_user", report.Platform.User)
		h.auditSiteEnrollment(r, owner, "", audit.OutcomeDenied, "owner_denied", report.Platform.Host, report.Platform.User, nil)
		h.writeJSON(w, http.StatusOK, siteagent.EnrollmentResult{Approved: false})
		return
	case "approve":
		h.approveSiteEnrollment(ctx, w, r, owner, userCode, request, report, decision)
	default:
		h.writeError(w, http.StatusBadRequest, `action must be "approve" or "deny"`)
	}
}

// approveSiteEnrollment approves an agent's enrollment as the cluster
// the decision names, within the caller's groups and the limits.
func (h *Handler) approveSiteEnrollment(ctx context.Context, w http.ResponseWriter, r *http.Request, owner, userCode string,
	request fosite.Requester, report siteagent.EnrollmentReport, decision siteagent.EnrollmentDecision) {
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	storage := h.oauth2Provider.GetStorage()
	store := h.siteAgents()
	if status, msg := h.siteAgentGroupRefusal(ctx, r); status != 0 {
		h.writeError(w, status, msg)
		return
	}
	name := strings.TrimSpace(decision.Cluster)
	if name == "" {
		name = report.SuggestedCluster
	}
	if !siteagent.ValidClusterName(name) {
		h.writeError(w, http.StatusBadRequest,
			"Name the cluster: lowercase letters, digits and dashes, 1 to 32 characters, not starting or ending with a dash")
		return
	}
	existing, err := store.get(ctx, owner, name)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a cluster failed", "owner", owner, "cluster", name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not read your clusters")
		return
	}
	if existing == nil {
		mine, all, err := store.counts(ctx, owner)
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Counting clusters failed", "error", err)
			h.writeError(w, http.StatusInternalServerError, "Could not read your clusters")
			return
		}
		if mine >= h.siteAgent.MaxClustersPerUser {
			h.writeError(w, http.StatusConflict, fmt.Sprintf(
				"You have %d clusters, the most this server allows; remove one first", mine))
			return
		}
		if all >= h.siteAgent.MaxClusters {
			h.logger.Warn(logging.DestinationSecurity, "Refusing a cluster: the server holds as many as it allows",
				"setting", knobs.SiteAgentMaxClusters.Name())
			h.auditSiteEnrollment(r, owner, name, audit.OutcomeDenied, "server_cluster_limit",
				report.Platform.Host, report.Platform.User, nil)
			h.writeError(w, http.StatusTooManyRequests, "This server holds as many clusters as it allows; tell its administrator")
			return
		}
	}

	// Approve first, then bind. The other order could sign out a
	// cluster's working agent for a code that turns out to have expired;
	// this one at worst leaves a grant bound to nothing for an instant,
	// which the agent endpoints refuse until the binding lands.
	session := DefaultOpenIDConnectSession(actor)
	session.WithAuthorizedScopes(siteagent.Scopes)
	if err := storage.ApproveDeviceCodeSessionWithScopes(ctx, userCode, actor, session, siteagent.Scopes); err != nil {
		if errors.Is(err, fosite.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, siteEnrollmentNotFound)
			return
		}
		h.logger.Error(logging.DestinationHTTP, "Approving a site agent enrollment failed", "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not record the approval")
		return
	}
	rawReport, _ := json.Marshal(report)
	old, err := store.bindGrant(ctx, owner, name, request.GetID(), string(rawReport), time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Binding a site agent to its cluster failed",
			"owner", owner, "cluster", name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Approved, but could not record the cluster; enroll the agent again")
		return
	}
	replaced := old != "" && old != request.GetID()
	if replaced {
		h.revokeSiteAgentGrant(ctx, old, owner, name, "replaced by a new enrollment")
	}
	h.notifyAnnexClusters(owner)
	h.logger.Info(logging.DestinationSecurity, "Site agent enrollment approved",
		"owner", owner, "cluster", name, "host", report.Platform.Host,
		"remote_user", report.Platform.User, "replaced", replaced)
	h.auditSiteEnrollment(r, owner, name, audit.OutcomeSuccess, "", report.Platform.Host, report.Platform.User,
		map[string]any{"Replaced": replaced})
	h.writeJSON(w, http.StatusOK, siteagent.EnrollmentResult{Approved: true, Cluster: name, Replaced: replaced})
}

// siteAgentCaller authenticates an agent: an access token of the agent
// client, with its scope, whose grant is bound to a cluster of the
// token's own subject. Anything else is refused.
func (h *Handler) siteAgentCaller(w http.ResponseWriter, r *http.Request) (*siteClusterRow, bool) {
	if !h.requireSiteAgents(w) {
		return nil, false
	}
	auth := r.Header.Get("Authorization")
	token, found := strings.CutPrefix(auth, "Bearer ")
	if !found || strings.TrimSpace(token) == "" {
		h.writeError(w, http.StatusUnauthorized, "An agent token is required")
		return nil, false
	}
	c, ar, status, msg := h.siteAgentOf(r.Context(), strings.TrimSpace(token))
	switch {
	case status == http.StatusUnauthorized:
		h.writeOAuthError(w, status, "invalid_token", msg)
		return nil, false
	case c == nil:
		h.writeError(w, status, msg)
		return nil, false
	}
	actor := h.extractUsernameFromToken(ar)
	// The agent acts for the cluster's owner. Agent requests never
	// reach createAuthenticatedContext, so usage counting and the
	// request audit learn the caller here or not at all.
	noteRESTActor(r.Context(), actor)
	noteRESTClient(r.Context(), oauthClientLabel(ar))
	if !h.siteAgentLimiter().Allow("cluster:" + strconv.FormatInt(c.ID, 10)) {
		w.Header().Set("Retry-After", "1")
		h.writeError(w, http.StatusTooManyRequests, "Too many requests from this cluster's agent")
		return nil, false
	}
	return c, true
}

// siteAgentOf finds the cluster an agent's access token serves. With
// none, it says why, and the status to answer with.
func (h *Handler) siteAgentOf(ctx context.Context, token string) (*siteClusterRow, fosite.AccessRequester, int, string) {
	ar, err := h.oauth2Provider.IntrospectSiteAgentToken(ctx, token)
	if err != nil {
		return nil, nil, http.StatusUnauthorized, "The agent's token is not valid; it refreshes, or enrolls again"
	}
	if ar.GetClient() == nil || ar.GetClient().GetID() != siteagent.ClientID ||
		!slices.Contains(ar.GetGrantedScopes(), siteagent.Scope) {
		return nil, nil, http.StatusForbidden, "This token is not a site agent's"
	}
	c, err := h.siteAgents().byGrant(ctx, ar.GetID())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Finding an agent's cluster failed", "error", err)
		return nil, nil, http.StatusInternalServerError, "Could not find this agent's cluster"
	}
	if c == nil || c.Owner != ownerFromActor(h.extractUsernameFromToken(ar)) {
		return nil, nil, http.StatusForbidden,
			"This agent no longer serves a cluster: it was removed, or replaced by another enrollment. Enroll it again."
	}
	return c, ar, 0, ""
}

func (h *Handler) siteAgentLimiter() *LoginRateLimiter {
	h.siteAgentLimitOnce.Do(func() {
		h.siteAgentRequestLimiter = NewLoginRateLimiter(rate.Limit(siteAgentRequestRate), siteAgentRequestBurst)
		h.siteAgentDistLimiter = NewLoginRateLimiter(rate.Limit(siteAgentDistPerMinute/60.0), siteAgentDistBurst)
	})
	return h.siteAgentRequestLimiter
}

// siteJobCreateLimiter bounds how fast one user creates remote jobs.
func (h *Handler) siteJobCreateLimiter() *LoginRateLimiter {
	h.siteJobLimitOnce.Do(func() {
		h.siteJobCreateLimit = NewLoginRateLimiter(rate.Limit(h.siteAgent.JobCreateRate), h.siteAgent.JobCreateBurst)
	})
	return h.siteJobCreateLimit
}

// readSiteAgentJSON decodes an agent's request body, refusing unknown
// fields and anything over limit bytes.
func (h *Handler) readSiteAgentJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	if r.Method != http.MethodPost {
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return false
	}
	setBodyLimit(w, r, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		h.writeError(w, http.StatusBadRequest, "Could not read the request body: "+err.Error())
		return false
	}
	return true
}

// handleSiteAgentSession serves POST /api/v1/agent/session: take or renew
// the cluster's lease.
func (h *Handler) handleSiteAgentSession(w http.ResponseWriter, r *http.Request) {
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	var req siteagent.SessionRequest
	if !h.readSiteAgentJSON(w, r, siteAgentSessionBodyMax, &req) {
		return
	}
	if !siteSessionIDPattern.MatchString(req.SessionID) {
		h.writeError(w, http.StatusBadRequest, "session_id must be 16 to 64 letters, digits, '-' or '_'")
		return
	}
	if err := req.Platform.Validate(); err != nil {
		h.writeError(w, http.StatusBadRequest, "The agent's platform report is not valid: "+err.Error())
		return
	}
	if len(req.UpdateError) > siteagent.MaxUpdateErrorBytes {
		req.UpdateError = req.UpdateError[:siteagent.MaxUpdateErrorBytes]
	}
	req.UpdateError = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(req.UpdateError, "?"))
	now := time.Now()
	got, holder, err := h.siteAgents().openSession(r.Context(), c.ID, req.SessionID, req.Platform, req.UpdateError,
		now, h.siteAgent.Lease)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Opening an agent session failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not open the session")
		return
	}
	if holder != nil {
		conflict := siteagent.SessionConflict{
			Message: fmt.Sprintf("Another agent, on %s, serves cluster %s.", holder.AgentHost, holder.Name),
			Host:    holder.AgentHost,
		}
		if holder.SessionSince != nil {
			conflict.Since = *holder.SessionSince
		}
		if holder.LeaseExpires != nil {
			conflict.Expires = *holder.LeaseExpires
		}
		h.writeJSON(w, http.StatusConflict, conflict)
		return
	}
	if c.SessionID != req.SessionID {
		h.logger.Info(logging.DestinationSecurity, "Site agent session opened",
			"owner", got.Owner, "cluster", got.Name, "host", req.Platform.Host,
			"remote_user", req.Platform.User, "version", req.Platform.AgentVersion, "took_over", c.SessionID != "")
		opened := h.appEvent(r, audit.AppSiteAgentSession, got.Owner, audit.OutcomeSuccess)
		opened.Target = got.Owner
		opened.Subject = got.Name
		opened.Details = map[string]any{
			"Host":       req.Platform.Host,
			"RemoteUser": req.Platform.User,
			"Version":    req.Platform.AgentVersion,
			"TookOver":   c.SessionID != "",
		}
		h.recordApp(r.Context(), opened)
	}
	if req.UpdateError != "" && req.UpdateError != c.AgentUpdateError {
		h.logger.Warn(logging.DestinationSecurity, "Site agent cannot update itself to this server's minimum version",
			"owner", got.Owner, "cluster", got.Name, "host", req.Platform.Host, "version", req.Platform.AgentVersion,
			"minimum", h.siteAgent.MinVersion, "reason", req.UpdateError)
	}
	// A renewal changes nothing a cluster card shows but when the agent
	// was last seen; a session taken, or retaken after its lease ran
	// out, changes whether it is online.
	if c.SessionID != req.SessionID || !c.online(now) || c.AgentHost != got.AgentHost || c.BatchSystem != got.BatchSystem {
		h.notifyAnnexClusters(got.Owner)
	}
	h.liftSiteAwayHolds(r.Context(), got)
	lease := int(h.siteAgent.Lease.Seconds())
	h.writeJSON(w, http.StatusOK, siteagent.SessionResponse{
		Owner:        got.Owner,
		Cluster:      got.Name,
		LeaseSeconds: lease,
		RenewSeconds: max(lease/3, 1),
		Settings: siteagent.Settings{
			MinAgentVersion:  h.siteAgent.MinVersion,
			ClaimWaitSeconds: int(h.siteAgent.ClaimWait.Seconds()),
			ProbeRequested:   got.ProbeRequested || got.ProbeReport == "",
			CacheLimitBytes:  h.siteAgent.CacheLimit,
			MaxInputBytes:    h.siteAgent.MaxInputBytes,
		},
	})
}

// handleSiteAgentProbe serves POST /api/v1/agent/probe: the agent's
// probe report.
func (h *Handler) handleSiteAgentProbe(w http.ResponseWriter, r *http.Request) {
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	var report siteagent.ProbeReport
	if !h.readSiteAgentJSON(w, r, siteagent.MaxProbeReportBytes, &report) {
		return
	}
	if err := report.Platform.Validate(); err != nil {
		h.writeError(w, http.StatusBadRequest, "The agent's platform report is not valid: "+err.Error())
		return
	}
	for name, p := range report.Probes {
		if len(name) > 64 || len(p.Raw) > siteagent.MaxProbeRawBytes || len(p.Error) > 4096 {
			h.writeError(w, http.StatusBadRequest, "Probe "+strconv.Quote(name)+" is over the size limits")
			return
		}
	}
	raw, err := json.Marshal(report)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "Could not store the report")
		return
	}
	if err := h.siteAgents().saveProbe(r.Context(), c.ID, raw, report.Platform.BatchSystem, time.Now()); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Saving a probe report failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not store the report")
		return
	}
	h.notifyAnnexClusters(c.Owner)
	w.WriteHeader(http.StatusNoContent)
}

// siteAgentKinds are the task kinds this server queues.
var siteAgentKinds = append([]string{siteagent.TaskProbe}, siteagent.JobTaskKinds...)

// handleSiteAgentClaim serves POST /api/v1/agent/tasks/claim: lease
// tasks to the session, waiting up to the claim wait for one to appear.
func (h *Handler) handleSiteAgentClaim(w http.ResponseWriter, r *http.Request) {
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	var req siteagent.ClaimRequest
	if !h.readSiteAgentJSON(w, r, siteAgentSessionBodyMax, &req) {
		return
	}
	store := h.siteAgents()
	ctx := r.Context()
	held, err := store.holdsLease(ctx, c.ID, req.SessionID, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Checking an agent's lease failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not check the session")
		return
	}
	if !held {
		h.writeSessionNotHeld(w)
		return
	}
	if !siteagent.VersionAtLeast(c.AgentVersion, h.siteAgent.MinVersion) {
		h.writeError(w, http.StatusUpgradeRequired, fmt.Sprintf(
			"This server needs agent version %s or later; this agent is %s", h.siteAgent.MinVersion, c.AgentVersion))
		return
	}
	var kinds []string
	for _, k := range req.Kinds {
		if slices.Contains(siteAgentKinds, k) && !slices.Contains(kinds, k) {
			kinds = append(kinds, k)
		}
	}
	limit := min(max(req.Max, 1), siteAgentClaimMax)
	wait := min(time.Duration(max(req.WaitSeconds, 0))*time.Second, h.siteAgent.ClaimWait)

	if h.siteAgentWake.waiting(c.ID) >= siteAgentClaimsPerSess {
		w.Header().Set("Retry-After", "5")
		h.writeError(w, http.StatusTooManyRequests, "This cluster's agent already has claims waiting")
		return
	}
	// Job tasks whose agent never answered fail here, and their jobs
	// move on as if the agent had failed them.
	h.failExhaustedJobTasks(ctx, c)
	// The long-poll outlasts the server's write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(wait + 15*time.Second))
	deadline := time.Now().Add(wait)
	for {
		// Registered before the read, so a task queued between the
		// read and the wait still wakes this claim.
		woken, stop := h.siteAgentWake.wait(c.ID)
		tasks, err := store.claim(ctx, c.ID, req.SessionID, kinds, limit, time.Now())
		if err != nil || len(tasks) > 0 || len(kinds) == 0 || !time.Now().Before(deadline) {
			stop()
			if err != nil {
				h.logger.Error(logging.DestinationHTTP, "Claiming tasks failed", "cluster", c.Name, "error", err)
				h.writeError(w, http.StatusInternalServerError, "Could not claim tasks")
				return
			}
			if tasks == nil {
				tasks = []siteagent.Task{}
			}
			h.markSubmitting(ctx, c, tasks)
			h.writeJSON(w, http.StatusOK, siteagent.ClaimResponse{Tasks: tasks})
			return
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-woken:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			stop()
			return
		}
		timer.Stop()
		stop()
	}
}

// handleSiteAgentTask serves POST /api/v1/agent/tasks/<id>/result.
func (h *Handler) handleSiteAgentTask(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, siteagent.PathAgentTasks+"/")
	id, tail, _ := strings.Cut(rest, "/")
	if tail != "result" || !siteTaskIDPattern.MatchString(id) {
		h.writeError(w, http.StatusNotFound, "Not found")
		return
	}
	c, ok := h.siteAgentCaller(w, r)
	if !ok {
		return
	}
	var res siteagent.TaskResult
	if !h.readSiteAgentJSON(w, r, siteagent.MaxTaskResultBytes, &res) {
		return
	}
	if len(res.Error) > 8192 {
		res.Error = res.Error[:8192]
	}
	accepted, err := h.siteAgents().finish(r.Context(), c.ID, id, res.SessionID, res.OK, res.Error, res.Data, time.Now())
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Recording a task result failed", "cluster", c.Name, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Could not record the result")
		return
	}
	if !accepted {
		h.writeError(w, http.StatusConflict,
			"This task is not leased to this session; its lease ran out, or it was answered already")
		return
	}
	if err := h.applyJobTaskResult(r.Context(), c, id, res); err != nil {
		h.logger.Error(logging.DestinationHTTP, "Moving a remote job on by its task's result failed",
			"cluster", c.Name, "task", id, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Recorded the result, but could not update its job")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// applyJobTaskResult moves a job on by its task's result, and wakes
// whatever waits on the job, and the agent for any task that queued.
func (h *Handler) applyJobTaskResult(ctx context.Context, c *siteClusterRow, taskID string, res siteagent.TaskResult) error {
	store := h.siteAgents()
	t, err := store.taskForResult(ctx, c.ID, taskID)
	if err != nil || t == nil || t.JobID == 0 {
		return err
	}
	t.OK, t.Error, t.Data = res.OK, res.Error, res.Data
	j, err := store.applyTaskOutcome(ctx, *t, h.siteAgent.MaxPendingTasks, time.Now())
	if err != nil {
		return err
	}
	if j != nil {
		h.siteJobWake.wake(j.ID)
		h.siteAgentWake.wake(c.ID)
	}
	return nil
}

// failExhaustedJobTasks applies the failure of job tasks whose leases
// ran out with no attempts left.
func (h *Handler) failExhaustedJobTasks(ctx context.Context, c *siteClusterRow) {
	store := h.siteAgents()
	failed, err := store.failExhausted(ctx, c.ID, time.Now())
	if err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Failing expired tasks failed", "cluster", c.Name, "error", err)
		return
	}
	for _, t := range failed {
		if j, err := store.applyTaskOutcome(ctx, t, h.siteAgent.MaxPendingTasks, time.Now()); err != nil {
			h.logger.Warn(logging.DestinationHTTP, "Moving a remote job on by its expired task failed",
				"cluster", c.Name, "task", t.ID, "error", err)
		} else if j != nil {
			h.siteJobWake.wake(j.ID)
		}
	}
}

// markSubmitting records that the agent took the claimed submits.
func (h *Handler) markSubmitting(ctx context.Context, c *siteClusterRow, tasks []siteagent.Task) {
	var ids []string
	for _, t := range tasks {
		if t.Kind == siteagent.TaskJobSubmit {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := h.siteAgents().markSubmitting(ctx, ids, time.Now()); err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Marking remote jobs submitting failed", "cluster", c.Name, "error", err)
	}
}

// auditSiteEnrollment records a site agent enrollment approved by its
// owner, denied by them, or refused by this server.
func (h *Handler) auditSiteEnrollment(r *http.Request, owner, cluster, outcome, reason, host, remoteUser string, extra map[string]any) {
	e := h.appEvent(r, audit.AppSiteAgentEnrollment, owner, outcome)
	e.Reason = reason
	e.Target = owner
	e.Subject = cluster
	e.Details = map[string]any{"Host": host, "RemoteUser": remoteUser}
	for k, v := range extra {
		e.Details[k] = v
	}
	h.recordApp(r.Context(), e)
}
