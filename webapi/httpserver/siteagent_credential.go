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

// A remote job's credential. A job description may ask for an IDTOKEN
// for this access point (siteagent.CredentialRequest): a file name and
// levels, public like the rest of the description. Creating the job
// grants it after the checks a job IDTOKEN gets, for the owner who
// created it; refused, the job is not created.
//
// The cluster's agent then obtains each token by token exchange: its
// access token is the actor, the job (siteagent.SiteJobTokenType) the
// subject. No refresh token is issued. A token is issued only while the
// job is queued or running, its generation current, the agent holding
// the cluster's lease, and the GAHP asking after the job within
// siteJobGAHPLease: a GAHP that is gone takes the grant with it.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/siteagent"
)

const (
	// siteJobCredentialLifetime is an exchanged token's life, within
	// HTTP_API_JOB_IDTOKEN_MAX_LIFETIME. The agent exchanges again once
	// half is gone.
	siteJobCredentialLifetime = 4 * time.Hour
	// siteJobGAHPLease is how long a grant outlives the GAHP's last
	// question about the job.
	siteJobGAHPLease = 15 * time.Minute
	// siteJobGAHPStampEvery bounds how often one job's gahp_seen_at is
	// written.
	siteJobGAHPStampEvery = time.Minute
	// One job's tokens are issued at most siteJobCredentialBurst at
	// once and one per siteJobCredentialEvery after, so an answer lost
	// on the way is asked again without waiting.
	siteJobCredentialEvery = 5 * time.Minute
	siteJobCredentialBurst = 3
)

// siteJobCredentialStates are the states a job's credential is issued
// in: it waits to be submitted, waits in the batch system, or runs.
var siteJobCredentialStates = []string{siteagent.JobSubmitting, siteagent.JobQueued, siteagent.JobRunning}

// siteJobGrant is a job's granted credential.
type siteJobGrant struct {
	Subject string
	Levels  []string
	// Project is the project claim its tokens carry, or "".
	Project   string
	GrantedAt time.Time
	// GAHPSeenAt is when the access point last asked after the job
	// (site_jobs.gahp_seen_at, or the job's creation).
	GAHPSeenAt time.Time
}

// siteJobCredentialGrant decides a job's credential as the job is
// created: refused unless the owner may have an IDTOKEN minted into a
// job with these levels, and the cluster's agent can keep it current.
// A job that asks for none (req nil) gets none.
func (h *Handler) siteJobCredentialGrant(ctx context.Context, r *http.Request, c *siteClusterRow,
	req *siteagent.CredentialRequest) (*siteJobGrant, *jobIDTokenError) {
	if req == nil {
		return nil, nil
	}
	if c.BatchSystem == siteagent.BatchSystemHTCondor {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"cluster %q sends jobs to an HTCondor pool, where its agent cannot keep a credential current; "+
				"leave out SiteCredential", c.Name)
	}
	if refusal := h.jobIDTokenPolicy(ctx, r); refusal != nil {
		return nil, refusal
	}
	plan, refusal := h.planJobIDTokenRequest(ctx, r, jobIDTokenRequest{
		Name: req.Name, Scopes: req.Levels, Lifetime: int64(h.siteJobCredentialLifetime() / time.Second),
	}, nil)
	if refusal != nil {
		return nil, refusal
	}
	return &siteJobGrant{Subject: plan.Subject, Levels: plan.Scopes, Project: plan.Project}, nil
}

// siteJobGrantReadable reports whether owner's job can be granted a
// credential when the GAHP creates it, with no browser session to read
// the owner's groups from: HTTP_API_JOB_IDTOKEN_GROUPS is everyone, or
// this machine's account database puts owner in one of them.
func (h *Handler) siteJobGrantReadable(ctx context.Context, owner string) bool {
	if slices.Contains(h.jobIDTokenGroups, jobIDTokenEveryone) {
		return true
	}
	groups, answered := h.liveGroupsFor(ctx, owner)
	return answered && groupListMatches(h.jobIDTokenGroups, groups)
}

// siteJobCredentialLifetime is an exchanged token's life.
func (h *Handler) siteJobCredentialLifetime() time.Duration {
	return min(siteJobCredentialLifetime, h.jobIDTokenMaxLifetimeOrDefault())
}

// insertJobGrantTx records job id's grant. The GAHP asking for it is
// the GAHP asking after the job.
func insertJobGrantTx(ctx context.Context, tx *sql.Tx, id int64, g *siteJobGrant, now time.Time) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO site_job_credentials (site_job_id, subject, levels, project, granted_at) VALUES (?, ?, ?, ?, ?)`,
		id, g.Subject, strings.Join(g.Levels, " "), g.Project, dbTime(now)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE site_jobs SET gahp_seen_at = ? WHERE id = ?`, dbTime(now), id)
	return err
}

// jobGrant returns job id's grant, or nil.
func (s *siteAgentStore) jobGrant(ctx context.Context, id int64) (*siteJobGrant, error) {
	if err := s.ok(); err != nil {
		return nil, err
	}
	var (
		g      siteJobGrant
		levels string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT subject, levels, project, granted_at FROM site_job_credentials WHERE site_job_id = ?`, id).
		Scan(&g.Subject, &levels, &g.Project, &g.GrantedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if g.GAHPSeenAt, err = s.gahpSeen(ctx, id); err != nil {
		return nil, err
	}
	g.Levels = strings.Fields(levels)
	return &g, nil
}

// gahpSaw records that the GAHP asked after jobs ids, at most once per
// siteJobGAHPStampEvery for each.
func (s *siteAgentStore) gahpSaw(ctx context.Context, ids []int64, now time.Time) error {
	if err := s.ok(); err != nil {
		return err
	}
	for chunk := range slices.Chunk(ids, 400) {
		args := []any{dbTime(now), dbTime(now.Add(-siteJobGAHPStampEvery))}
		marks := make([]string, len(chunk))
		for i, id := range chunk {
			marks[i] = "?"
			args = append(args, id)
		}
		//nolint:gosec // G202: the concatenated text is "?" placeholders, one per id
		if _, err := s.db.ExecContext(ctx, `UPDATE site_jobs SET gahp_seen_at = ?
			WHERE (gahp_seen_at IS NULL OR gahp_seen_at < ?) AND id IN (`+strings.Join(marks, ",")+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// noteGAHPSaw stamps the jobs the GAHP asked after, logging a failure:
// the question is answered either way.
func (h *Handler) noteGAHPSaw(ctx context.Context, jobs ...*siteJobRow) {
	ids := make([]int64, 0, len(jobs))
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	if len(ids) == 0 {
		return
	}
	if err := h.siteAgents().gahpSaw(ctx, ids, time.Now()); err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Recording the GAHP's status query failed", "error", err)
	}
}

// markGrantIssued records a token issued for job id.
func (s *siteAgentStore) markGrantIssued(ctx context.Context, id int64, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE site_job_credentials SET issued_at = ? WHERE site_job_id = ?`, dbTime(now), id)
	return err
}

func (h *Handler) siteJobCredentialLimiter() *LoginRateLimiter {
	h.siteJobCredentialLimitOnce.Do(func() {
		h.siteJobCredentialLimit = NewLoginRateLimiter(rate.Every(siteJobCredentialEvery), siteJobCredentialBurst)
	})
	return h.siteJobCredentialLimit
}

// handleSiteJobTokenExchange is the token exchange whose subject is a
// remote job. The actor is the agent, by its access token: a public
// client, which authenticates no other way.
func (h *Handler) handleSiteJobTokenExchange(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !h.siteAgent.Enabled {
		h.writeOAuthError(w, http.StatusBadRequest, "invalid_request", "site agents are not enabled on this server")
		return
	}
	form := r.PostForm
	key, gen, transfer, status, code, msg := parseSiteJobExchange(form)
	if status != 0 {
		h.writeOAuthError(w, status, code, msg)
		return
	}
	c, _, status, msg := h.siteAgentOf(ctx, form.Get("actor_token"))
	if c == nil {
		code := "invalid_grant"
		if status == http.StatusUnauthorized {
			code = "invalid_client"
		}
		h.writeOAuthError(w, status, code, msg)
		return
	}
	if !h.siteAgentLimiter().Allow("cluster:" + strconv.FormatInt(c.ID, 10)) {
		w.Header().Set("Retry-After", "1")
		h.writeOAuthError(w, http.StatusTooManyRequests, "slow_down", "Too many requests from this cluster's agent")
		return
	}
	now := time.Now()
	store := h.siteAgents()
	held, err := store.holdsLease(ctx, c.ID, form.Get(siteagent.ExchangeSessionParam), now)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Checking an agent's lease failed", "cluster", c.Name, "error", err)
		h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not check the session")
		return
	}
	if !held {
		h.writeSessionNotHeld(w)
		return
	}
	j, err := store.clusterJob(ctx, c.ID, key)
	if transfer {
		if err != nil {
			h.logger.Error(logging.DestinationHTTP, "Reading a remote job failed", "cluster", c.Name, "job", key, "error", err)
			h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not read the job")
			return
		}
		h.issueSiteJobTransferToken(w, r, c, j, gen, now)
		return
	}
	var g *siteJobGrant
	if err == nil && j != nil {
		g, err = store.jobGrant(ctx, j.ID)
	}
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Reading a remote job's credential failed", "cluster", c.Name, "job", key, "error", err)
		h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not read the job")
		return
	}
	refuse := func(why string) {
		h.logger.Info(logging.DestinationSecurity, "Refused a remote job's credential", "cluster", c.Name, "job", key,
			"generation", gen, "reason", why)
		h.writeOAuthError(w, http.StatusBadRequest, "invalid_grant", why)
	}
	if why := siteJobExchangeRefusal(c, j, g, gen, now); why != "" {
		refuse(why)
		return
	}
	levels, why := h.siteJobGrantNow(ctx, g)
	if why != "" {
		refuse(why)
		return
	}
	if err := h.siteJobGrantProject(ctx, g); errors.Is(err, errProjectRefused) {
		refuse(err.Error())
		return
	} else if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Checking a remote job's project failed", "cluster", c.Name, "job", key, "error", err)
		h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not check the job's project")
		return
	}
	levels, bad := narrowLevels(levels, form.Get("scope"))
	if bad != "" {
		h.writeOAuthError(w, http.StatusBadRequest, "invalid_scope", "scope "+bad+" is not within the job's credential")
		return
	}
	if !h.siteJobCredentialLimiter().Allow(strconv.FormatInt(j.ID, 10)) {
		w.Header().Set("Retry-After", strconv.Itoa(int(siteJobCredentialEvery/time.Second)))
		h.writeOAuthError(w, http.StatusTooManyRequests, "slow_down", "this job's credential was issued a moment ago")
		return
	}
	var cred siteagent.CredentialRequest
	if d, err := siteagent.ParseJobDescription([]byte(j.Description)); err == nil && d.Credential != nil {
		cred = *d.Credential
	}
	lifetime := h.siteJobCredentialLifetime()
	tok, err := h.mintJobIDToken(&jobIDTokenPlan{Name: cred.Name, Scopes: levels, Lifetime: lifetime, Subject: g.Subject,
		Project: g.Project}, siteagent.JobID(c.Name, j.Key))
	if errors.Is(err, errProvisionalEnded) {
		refuse("the access of the job's owner has ended")
		return
	}
	if err != nil {
		h.logger.Error(logging.DestinationSecurity, "Minting a remote job's credential failed", "cluster", c.Name, "job", key, "error", err)
		h.writeOAuthError(w, http.StatusInternalServerError, "server_error", "could not issue the token")
		return
	}
	if err := store.markGrantIssued(ctx, j.ID, now); err != nil {
		h.logger.Warn(logging.DestinationHTTP, "Recording a remote job's credential failed", "job", key, "error", err)
	}
	scopes := make([]string, len(levels))
	for i, l := range levels {
		scopes[i] = "condor:/" + l
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	h.writeJSON(w, http.StatusOK, map[string]any{
		"access_token":      tok.token,
		"issued_token_type": siteagent.TokenTypeJWT,
		// RFC 8693: a token that is not an OAuth access token.
		"token_type": "N_A",
		"expires_in": int64(time.Until(tok.ExpiresAt).Round(time.Second) / time.Second),
		"scope":      strings.Join(scopes, " "),
	})
}

// parseSiteJobExchange reads a site job exchange's subject, refusing a
// request that is not one an agent makes: with the status, OAuth error
// code and description to answer with.
// transfer says the agent asks for the job's transfer token
// (siteagent.SiteJobTransferTokenType) rather than its credential.
func parseSiteJobExchange(form url.Values) (key string, gen int, transfer bool, status int, code, msg string) {
	if id := form.Get("client_id"); id != "" && id != siteagent.ClientID {
		return "", 0, false, http.StatusUnauthorized, "invalid_client", "a job's credential is exchanged by the site agent's client"
	}
	if form.Get("actor_token") == "" || form.Get("actor_token_type") != siteagent.TokenTypeAccessToken {
		return "", 0, false, http.StatusBadRequest, "invalid_request",
			"actor_token must be the agent's access token, with actor_token_type " + siteagent.TokenTypeAccessToken
	}
	switch rt := form.Get("requested_token_type"); rt {
	case "", siteagent.TokenTypeJWT:
	case siteagent.SiteJobTransferTokenType:
		transfer = true
	default:
		return "", 0, false, http.StatusBadRequest, "invalid_request", "a job's credential is a JWT; request " +
			siteagent.TokenTypeJWT + ", or " + siteagent.SiteJobTransferTokenType + " for its transfer token"
	}
	key, gen, ok := siteagent.ParseCredentialSubject(form.Get("subject_token"))
	if !ok {
		return "", 0, false, http.StatusBadRequest, "invalid_request", "subject_token must be <job key>.<generation>"
	}
	return key, gen, transfer, 0, "", ""
}

// siteJobExchangeRefusal says why generation gen of job j, on cluster
// c, with grant g, gets no token now; "" when it may.
func siteJobExchangeRefusal(c *siteClusterRow, j *siteJobRow, g *siteJobGrant, gen int, now time.Time) string {
	switch {
	case j == nil || j.Owner != c.Owner:
		return "there is no such job on this cluster"
	case g == nil:
		return "this job was granted no credential"
	case j.Generation != gen:
		return "generation " + strconv.Itoa(gen) + " is not the job's current one"
	case !slices.Contains(siteJobCredentialStates, j.State):
		return "the job is " + j.State + ", not queued or running"
	case now.Sub(g.GAHPSeenAt) > siteJobGAHPLease:
		return "the access point has not asked after this job since " + g.GAHPSeenAt.UTC().Format(time.RFC3339)
	}
	return ""
}

// narrowLevels is levels narrowed to scope's condor:/ levels, or levels
// when scope is empty. bad is a scope entry outside levels.
func narrowLevels(levels []string, scope string) (out []string, bad string) {
	asked := strings.Fields(scope)
	if len(asked) == 0 {
		return levels, ""
	}
	for _, s := range asked {
		l, ok := strings.CutPrefix(s, "condor:/")
		if !ok || !slices.Contains(levels, strings.ToUpper(l)) {
			return nil, s
		}
		out = append(out, strings.ToUpper(l))
	}
	return out, ""
}

// siteJobGrantNow is what a grant holds now: its levels that this
// access point still grants, unless it mints no job IDTOKENs at all or
// the subject has left HTTP_API_JOB_IDTOKEN_GROUPS. Membership that
// cannot be read is not taken for leaving: it was checked at the grant.
func (h *Handler) siteJobGrantNow(ctx context.Context, g *siteJobGrant) ([]string, string) {
	switch {
	case h.multi != nil, len(h.jobIDTokenScopes) == 0, h.signingKeyPath == "", h.trustDomain == "":
		return nil, "this access point no longer mints job IDTOKENs"
	case len(h.jobIDTokenGroups) == 0:
		return nil, "this access point mints job IDTOKENs for nobody"
	}
	if !slices.Contains(h.jobIDTokenGroups, jobIDTokenEveryone) {
		groups, answered := h.liveGroupsFor(ctx, g.Subject)
		switch {
		case answered && !groupListMatches(h.jobIDTokenGroups, groups):
			return nil, "the job's owner is no longer among those this access point mints job IDTOKENs for"
		case !answered:
			h.logger.Debug(logging.DestinationSecurity, "Could not read a job credential's subject's groups; it was checked at the grant",
				"subject", g.Subject)
		}
	}
	var levels []string
	for _, l := range g.Levels {
		if slices.Contains(h.jobIDTokenScopes, l) {
			levels = append(levels, l)
		}
	}
	if len(levels) == 0 {
		return nil, "this access point no longer grants any of the job credential's levels"
	}
	return levels, ""
}

// siteJobGrantProject checks that g's subject may still carry its project
// where the schedd's records say who may: errProjectRefused when not, and
// any other error when they could not be read. Elsewhere the project
// stands as granted.
func (h *Handler) siteJobGrantProject(ctx context.Context, g *siteJobGrant) error {
	if g.Project == "" || h.accountDirectory != AccountDirectoryRecords {
		return nil
	}
	_, err := h.checkTokenProject(ctx, g.Subject, g.Project)
	return err
}
