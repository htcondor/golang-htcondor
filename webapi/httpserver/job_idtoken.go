package httpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/golang-jwt/jwt/v5"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/apikey"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
	"github.com/htcondor/golang-htcondor/webapi/spool"
)

// An IDTOKEN minted into a job's input sandbox.
//
// A multipart input upload may carry a form field, jobIDTokenField, asking
// this server to mint an HTCondor IDTOKEN for the caller and spool it into
// the job as one more input file. The use is a pilot -- an annex on an HPC
// system, started by a grid-universe job -- whose startd has to
// authenticate back to this access point as the person who launched it.
//
// The token goes from this server into the tar and nowhere else: it is not
// in the response and not in the log. It is no secret from its owner, who
// can read the job's spool, so it is what condor_token_fetch would give
// them, bounded by the operator's allowlist and by their own credential.

// jobIDTokenField is the multipart form field that asks for an IDTOKEN.
const jobIDTokenField = "htcondor_idtoken"

// DefaultJobIDTokenMaxLifetime is the longest a job's IDTOKEN may be
// valid when HTTP_API_JOB_IDTOKEN_MAX_LIFETIME is unset. A pilot can sit
// in a batch queue for days before it starts and first uses the token.
const DefaultJobIDTokenMaxLifetime = 7 * 24 * time.Hour

// jobIDTokenGrantableLevels are the authorization levels an operator may
// list in HTTP_API_JOB_IDTOKEN_SCOPES. The administrative levels are not
// among them, for the reason mapCondorScopesToAuthz gives: a token
// claiming one hands that level to whoever holds the token.
var jobIDTokenGrantableLevels = []string{
	"READ", "WRITE", "ADVERTISE_MASTER", "ADVERTISE_STARTD", "ADVERTISE_SCHEDD",
}

// ParseJobIDTokenScopes reads HTTP_API_JOB_IDTOKEN_SCOPES: the levels
// in raw that may be granted, upper-cased and de-duplicated, and the
// entries that may not.
func ParseJobIDTokenScopes(raw []string) (levels, rejected []string) {
	for _, entry := range raw {
		level := strings.ToUpper(strings.TrimSpace(entry))
		if level == "" {
			continue
		}
		if !slices.Contains(jobIDTokenGrantableLevels, level) {
			rejected = append(rejected, entry)
			continue
		}
		if !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	return levels, rejected
}

// jobIDTokenRequest is the JSON a jobIDTokenField carries.
type jobIDTokenRequest struct {
	// Name is the file the token is written to in the sandbox.
	Name string `json:"name"`
	// Scopes are HTCondor authorization levels, e.g. "ADVERTISE_STARTD".
	Scopes []string `json:"scopes"`
	// Lifetime is how long the token is valid, in seconds.
	Lifetime int64 `json:"lifetime"`
}

// jobIDTokenPlan is a request that passed every check that does not need
// the job: what to mint, for whom.
type jobIDTokenPlan struct {
	// Kind is the audit record's Details.Kind; "" is jobIDTokenKind.
	Kind     string
	Name     string
	Scopes   []string
	Lifetime time.Duration
	Subject  string
	// Project is carried in the token's project claim, when set.
	Project string
}

// The audit kinds of a token minted for a job: one placed in its input
// sandbox, and one kept in the credd for it (job_ap_token.go).
const (
	jobIDTokenKind = "job_idtoken"
	jobAPTokenKind = "job_ap_token"
)

// jobIDToken is a minted token and what may be said about it.
type jobIDToken struct {
	Name      string
	Scopes    []string
	ExpiresAt time.Time
	JTI       string
	// token is the credential. It is written to the tar and nowhere else.
	token string
}

// info is what the response says about the token: never the token.
func (t *jobIDToken) info() map[string]any {
	return map[string]any{
		"name":       t.Name,
		"scopes":     t.Scopes,
		"expires_at": t.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

// tarEntry is the token as a sandbox file, readable by its owner alone.
func (t *jobIDToken) tarEntry() spoolTarEntry {
	return spoolTarEntry{Name: t.Name, Mode: 0600, Content: []byte(t.token)}
}

// jobIDTokenError is a refused request: the status to answer and why.
type jobIDTokenError struct {
	status int
	msg    string
	// setting is the configuration that refused it, when one did.
	setting string
}

func (e *jobIDTokenError) Error() string { return e.msg }

func idTokenRefusal(status int, format string, args ...any) *jobIDTokenError {
	return &jobIDTokenError{status: status, msg: fmt.Sprintf(format, args...)}
}

// bySetting records the setting a refusal comes from.
func (e *jobIDTokenError) bySetting(name string) *jobIDTokenError {
	e.setting = name
	return e
}

// authzLevelPattern is the shape of an HTCondor authorization level.
var authzLevelPattern = regexp.MustCompile(`^[A-Z][A-Z_]*$`)

// planJobIDToken checks a request for an IDTOKEN against everything but
// the job: whether the server can mint one at all, the operator's policy,
// the caller's own credential, and the file name. It answers nil, nil
// when the form asks for no token.
func (s *Handler) planJobIDToken(ctx context.Context, r *http.Request, form *multipart.Form) (*jobIDTokenPlan, *jobIDTokenError) {
	if form == nil {
		return nil, nil
	}
	if _, asFile := form.File[jobIDTokenField]; asFile {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s must be a plain form field carrying JSON, not a file", jobIDTokenField)
	}
	values, ok := form.Value[jobIDTokenField]
	if !ok {
		return nil, nil
	}
	if len(values) != 1 {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s may be given once; one token is minted per upload", jobIDTokenField)
	}

	if refusal := s.jobIDTokenPolicy(ctx, r); refusal != nil {
		return nil, refusal
	}

	var req jobIDTokenRequest
	dec := json.NewDecoder(strings.NewReader(values[0]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s is not valid JSON of the form {\"name\": ..., \"scopes\": [...], \"lifetime\": seconds}: %v",
			jobIDTokenField, err)
	}
	if dec.More() {
		return nil, idTokenRefusal(http.StatusBadRequest, "%s carries more than one JSON value", jobIDTokenField)
	}

	var uploads []string
	for _, headers := range form.File {
		for _, fh := range headers {
			uploads = append(uploads, fh.Filename)
		}
	}
	return s.planJobIDTokenRequest(ctx, r, req, uploads)
}

// planJobIDTokenRequest checks a request for an IDTOKEN, read from a
// form or made by this server (an annex launch), against the caller's
// own credential, the operator's scopes and lifetime, and the file
// name, which must not be one of uploads. jobIDTokenPolicy is checked
// first, by the caller.
func (s *Handler) planJobIDTokenRequest(ctx context.Context, r *http.Request, req jobIDTokenRequest,
	uploads []string) (*jobIDTokenPlan, *jobIDTokenError) {
	if err := validateJobIDTokenName(req.Name); err != nil {
		return nil, idTokenRefusal(http.StatusBadRequest, "%s name %q: %v", jobIDTokenField, req.Name, err)
	}
	if slices.Contains(uploads, req.Name) {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s name %q is also the name of an uploaded file", jobIDTokenField, req.Name)
	}
	scopes, refusal := s.jobIDTokenScopesFor(ctx, r, req.Scopes)
	if refusal != nil {
		return nil, refusal
	}

	maxLifetime := s.jobIDTokenMaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = DefaultJobIDTokenMaxLifetime
	}
	if req.Lifetime <= 0 {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s lifetime is required, in seconds, and must be positive", jobIDTokenField)
	}
	if req.Lifetime > int64(maxLifetime/time.Second) {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s lifetime %d exceeds this access point's limit of %d seconds (HTTP_API_JOB_IDTOKEN_MAX_LIFETIME)",
			jobIDTokenField, req.Lifetime, int64(maxLifetime/time.Second)).bySetting(knobs.JobIDTokenMaxLifetime.Name())
	}

	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		return nil, idTokenRefusal(http.StatusUnauthorized, "cannot determine the authenticated user")
	}
	if s.placementOutsideUIDDomain(ctx, actor) {
		return nil, idTokenRefusal(http.StatusForbidden,
			"an IDTOKEN cannot be minted into a job of %s, which is not in this access point's domain (%s)", actor, s.uidDomain)
	}
	subject := actor
	if !strings.Contains(subject, "@") {
		if s.uidDomain == "" {
			return nil, idTokenRefusal(http.StatusNotImplemented,
				"this server cannot mint IDTOKENs: UID_DOMAIN is not configured")
		}
		subject += "@" + s.uidDomain
	}

	return &jobIDTokenPlan{
		Name:     req.Name,
		Scopes:   scopes,
		Lifetime: time.Duration(req.Lifetime) * time.Second,
		Subject:  subject,
		Project:  directoryCredential(ctx).project,
	}, nil
}

// directoryLimits is what a directory-assigned account's request
// credential confines it to.
type directoryLimits struct {
	// levels are the levels it holds, when limited.
	levels  []string
	limited bool
	project string
}

// directoryCredential reads the limits of the HTCondor credential this
// request presents to the schedd, for an account a directory assigned
// (withPlacementOwnerScope); for anyone else there are none. The
// credential was minted within what the directory says the account holds,
// and names its project, or is a token of the caller's own that the
// schedd has accepted. No credential holds nothing.
func directoryCredential(ctx context.Context) directoryLimits {
	if !ownerscope.UserScoped(ctx) {
		return directoryLimits{}
	}
	sc, ok := htcondor.GetSecurityConfigFromContext(ctx)
	if !ok || sc.Token == "" {
		return directoryLimits{limited: true}
	}
	var l directoryLimits
	l.levels, l.limited = idTokenScopeLimits(sc.Token)
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(sc.Token, claims); err == nil {
		l.project, _ = claims["project"].(string)
	}
	return l
}

// jobIDTokenPolicy refuses a caller this server will not mint a job's
// IDTOKEN for at all: in multi-AP mode, with the feature off, outside
// HTTP_API_JOB_IDTOKEN_GROUPS, or without a key to sign with.
func (s *Handler) jobIDTokenPolicy(ctx context.Context, r *http.Request) *jobIDTokenError {
	// The signing key is this access point's. In multi-AP mode the job
	// may live on another one, whose schedd would not accept the token.
	if s.multi != nil {
		return idTokenRefusal(http.StatusNotImplemented,
			"%s is not available in multi-AP mode: the token would be signed by this server's "+
				"key, and the job's access point may not trust it", jobIDTokenField)
	}
	if len(s.jobIDTokenScopes) == 0 {
		return idTokenRefusal(http.StatusForbidden,
			"minting an IDTOKEN into a job's sandbox is disabled on this access point; "+
				"the administrator enables it by setting HTTP_API_JOB_IDTOKEN_SCOPES").bySetting(knobs.JobIDTokenScopes.Name())
	}
	if len(s.jobIDTokenGroups) == 0 {
		return idTokenRefusal(http.StatusForbidden,
			"minting an IDTOKEN into a job's sandbox is open to nobody on this access point; "+
				"the administrator names who may in HTTP_API_JOB_IDTOKEN_GROUPS").bySetting(knobs.JobIDTokenGroups.Name())
	}
	if refusal := s.jobIDTokenGroupRefusal(ctx, r); refusal != nil {
		return refusal.bySetting(knobs.JobIDTokenGroups.Name())
	}
	if s.signingKeyPath == "" || s.trustDomain == "" {
		return idTokenRefusal(http.StatusNotImplemented,
			"this server cannot mint IDTOKENs: it has no signing key or TRUST_DOMAIN configured")
	}

	return nil
}

// jobIDTokenEveryone in HTTP_API_JOB_IDTOKEN_GROUPS is every signed-in
// user, spelled as a connector's or a site app's GROUPS spells it.
const jobIDTokenEveryone = "*"

// jobIDTokenGroupRefusal refuses a caller outside HTTP_API_JOB_IDTOKEN_GROUPS.
//
// Membership comes from the caller's sign-in session when the request
// carries one for the same user, and otherwise from this machine's
// account database (liveGroupsFor). When neither can say, the request
// is refused: this setting exists to confine the feature to people the
// operator chose, and "could not ask" is not one of them. The refusal
// does not name the groups, as a connector's does not.
func (s *Handler) jobIDTokenGroupRefusal(ctx context.Context, r *http.Request) *jobIDTokenError {
	if slices.Contains(s.jobIDTokenGroups, jobIDTokenEveryone) {
		return nil
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		return idTokenRefusal(http.StatusUnauthorized, "cannot determine the authenticated user")
	}
	groups, answered := s.requestGroups(ctx, r, actor)
	if !answered {
		return idTokenRefusal(http.StatusForbidden,
			"minting an IDTOKEN into a job's sandbox is limited to certain groups, and this server "+
				"cannot read yours from this request; sign in to the web interface and try again")
	}
	if !groupListMatches(s.jobIDTokenGroups, groups) {
		return idTokenRefusal(http.StatusForbidden,
			"minting an IDTOKEN into a job's sandbox is not available to you on this access point")
	}
	return nil
}

// requestGroups are the groups of actor, the request's authenticated
// caller: its sign-in session's when the request carries one for the
// same user, else this machine's account database's (liveGroupsFor).
// answered is false when neither can say.
func (s *Handler) requestGroups(ctx context.Context, r *http.Request, actor string) (groups []string, answered bool) {
	if session, ok := s.getSessionFromRequest(r); ok && session.Username == actor {
		return session.Groups, true
	}
	return s.liveGroupsFor(ctx, actor)
}

// validateJobIDTokenName refuses anything but a plain file name in the
// top of the sandbox.
func validateJobIDTokenName(name string) error {
	if name == "" {
		return fmt.Errorf("a file name is required")
	}
	if strings.Contains(name, "/") || name == "." || name == ".." {
		return fmt.Errorf("must be a plain file name, without a directory")
	}
	return validateTarEntryName(name)
}

// jobIDTokenScopesFor checks the requested levels: each must be one the
// operator allows and one the caller's own credential holds. It returns
// them upper-cased and de-duplicated, in the order asked.
func (s *Handler) jobIDTokenScopesFor(ctx context.Context, r *http.Request, requested []string) ([]string, *jobIDTokenError) {
	if len(requested) == 0 {
		return nil, idTokenRefusal(http.StatusBadRequest,
			"%s scopes must name at least one authorization level", jobIDTokenField)
	}
	var levels []string
	for _, raw := range requested {
		level := strings.ToUpper(strings.TrimSpace(raw))
		if !authzLevelPattern.MatchString(level) {
			return nil, idTokenRefusal(http.StatusBadRequest,
				"%s scope %q is not an HTCondor authorization level", jobIDTokenField, raw)
		}
		if !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	for _, level := range levels {
		if !slices.Contains(s.jobIDTokenScopes, level) {
			return nil, idTokenRefusal(http.StatusForbidden,
				"%s scope %s is not one this access point grants (HTTP_API_JOB_IDTOKEN_SCOPES allows %s)",
				jobIDTokenField, level, strings.Join(s.jobIDTokenScopes, ", ")).bySetting(knobs.JobIDTokenScopes.Name())
		}
	}
	if held, bounded := s.callerAuthzBound(ctx, r); bounded {
		for _, level := range levels {
			if !slices.Contains(held, level) {
				return nil, idTokenRefusal(http.StatusForbidden,
					"%s scope %s exceeds the credential this request was made with, which holds %s",
					jobIDTokenField, level, describeLevels(held))
			}
		}
	}
	// A directory says which of READ and WRITE an account holds, and
	// nothing of the other levels: those are the operator's to grant, by
	// HTTP_API_JOB_IDTOKEN_SCOPES and _GROUPS, however the user signed in.
	if dir := directoryCredential(ctx); dir.limited {
		for _, level := range levels {
			if len(dir.levels) > 0 && !slices.Contains(placementJobLevels, level) {
				continue
			}
			if !slices.Contains(dir.levels, level) {
				return nil, idTokenRefusal(http.StatusForbidden,
					"%s scope %s exceeds what your account holds here, which is %s",
					jobIDTokenField, level, describeLevels(dir.levels))
			}
		}
	}
	return levels, nil
}

func describeLevels(levels []string) string {
	if len(levels) == 0 {
		return "no HTCondor authorization"
	}
	return strings.Join(levels, ", ")
}

// callerAuthzBound reports the HTCondor authorization levels the
// request's own credential is limited to, and whether it is limited at
// all. A token minted on the caller's behalf may not exceed them.
//
// A scoped credential -- an API key, an OAuth2 grant this server issued
// -- holds what its scopes map to, the way its schedd credential is
// limited (grantAdmitsCondor). A forwarded HTCondor IDTOKEN holds its own
// scope claim, or everything its subject may do when it has none. A
// browser session or trusted user header is the user, and is not
// limited. A bearer that is none of these holds nothing.
func (s *Handler) callerAuthzBound(ctx context.Context, r *http.Request) ([]string, bool) {
	if set, scoped := scopedCredential(ctx); scoped {
		scopes := make([]string, 0, len(set))
		for scope := range set {
			scopes = append(scopes, scope)
		}
		return scopedCredentialAuthz(scopes), true
	}
	bearer, err := extractBearerToken(r)
	if err != nil {
		return nil, false
	}
	if apikey.LooksLikeKey(bearer) {
		// An API key always arrives scoped; one that did not is refused.
		return nil, true
	}
	return idTokenScopeLimits(bearer)
}

// scopedCredentialAuthz is the levels a scoped credential holds, decided
// as grantAdmitsCondor decides them: its condor:/* scopes when it has
// any; otherwise mcp:write for READ and WRITE and mcp:read for READ.
func scopedCredentialAuthz(scopes []string) []string {
	if hasCondorScopes(scopes) {
		levels := mapCondorScopesToAuthz(scopes)
		slices.Sort(levels)
		return levels
	}
	switch {
	case slices.Contains(scopes, "mcp:write"):
		return []string{"READ", "WRITE"}
	case slices.Contains(scopes, "mcp:read"):
		return []string{"READ"}
	}
	return nil
}

// idTokenScopeLimits reads the condor:/* levels in a JWT's scope claim,
// and whether the claim limits the token at all. It reads the claim
// without verifying the signature, which is safe only because the answer
// can only narrow: the schedd has already accepted this credential for
// the request, and a token without the claim is one HTCondor itself
// treats as unlimited. A bearer that is not a JWT is limited to nothing.
func idTokenScopeLimits(token string) ([]string, bool) {
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err != nil {
		return nil, true
	}
	raw, present := claims["scope"]
	if !present {
		return nil, false
	}
	scope, ok := raw.(string)
	if !ok {
		return nil, true
	}
	var levels []string
	for _, entry := range strings.Fields(scope) {
		if level, ok := strings.CutPrefix(entry, "condor:/"); ok {
			levels = append(levels, strings.ToUpper(level))
		}
	}
	return levels, true
}

// ownJobAdsForIDToken fetches the ads an IDTOKEN would be spooled into,
// confined to the caller's own jobs whatever the caller may otherwise
// reach: a token for the caller must not land in a sandbox somebody else
// can read.
func (s *Handler) ownJobAdsForIDToken(ctx context.Context, target spool.Target) ([]*classad.ClassAd, *jobIDTokenError) {
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	own := func(c string) (string, error) { return scopeToActor(ctx, actor, c) }
	if !target.AllProcs {
		ad, err := fetchProcAdForSpool(ctx, s.scheddFor(ctx), target.Cluster, target.Proc, own)
		if err != nil {
			return nil, idTokenRefusal(http.StatusInternalServerError, "Query failed: %v", err)
		}
		if ad == nil {
			return nil, idTokenRefusal(http.StatusForbidden,
				"an IDTOKEN can be added only to a job of your own; job %d.%d is not one", target.Cluster, target.Proc)
		}
		return []*classad.ClassAd{ad}, nil
	}
	ads, err := fetchProcAdsAwaitingInput(ctx, s.scheddFor(ctx), target.Cluster, s.spoolLimits().MaxProcs, own)
	if err != nil {
		return nil, idTokenRefusal(http.StatusInternalServerError, "Query failed: %v", err)
	}
	if len(ads) == 0 {
		return nil, idTokenRefusal(http.StatusConflict,
			"no proc of cluster %d of yours is awaiting input, so there is nowhere to put an IDTOKEN", target.Cluster)
	}
	return ads, nil
}

// checkJobIDTokenAllowSet refuses a token name some job would not accept.
// The schedd drops a tar entry outside a job's allow-set without a word,
// so the token would vanish and the pilot fail on the execute side.
func checkJobIDTokenAllowSet(name string, ads []*classad.ClassAd) *jobIDTokenError {
	var missing []string
	for _, ad := range ads {
		if slices.Contains(htcondor.SpoolInputAllowSet(ad), name) {
			continue
		}
		cluster, _ := ad.EvaluateAttrInt("ClusterId")
		proc, _ := ad.EvaluateAttrInt("ProcId")
		missing = append(missing, fmt.Sprintf("%d.%d", cluster, proc))
	}
	if len(missing) == 0 {
		return nil
	}
	return idTokenRefusal(http.StatusBadRequest,
		"%s name %q is not among the input files of job(s) %s; add it to transfer_input_files, "+
			"or the schedd discards it", jobIDTokenField, name, strings.Join(missing, ", "))
}

// mintJobIDToken signs the token a plan describes, and records that it
// did: who, which job, which file, which levels, for how long, and the
// token's jti. Never the token. The token ends no later than the
// account's provisional access, and an account whose access has ended
// gets none (errProvisionalEnded).
func (s *Handler) mintJobIDToken(plan *jobIDTokenPlan, jobID string) (*jobIDToken, error) {
	kind := plan.Kind
	if kind == "" {
		kind = jobIDTokenKind
	}
	now := time.Now()
	exp, err := s.provisionalCap(context.Background(), plan.Subject, now.Add(plan.Lifetime))
	if err != nil {
		return nil, err
	}
	token, err := generateMCPAccessJWTWithClaims(
		filepath.Dir(s.signingKeyPath),
		filepath.Base(s.signingKeyPath),
		plan.Subject,
		s.trustDomain,
		now.Unix(),
		exp.Unix(),
		plan.Scopes,
		placementProjectClaim(plan.Project),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to mint an IDTOKEN for %s", plan.Subject)
	}
	jti := ""
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(token, claims); err == nil {
		jti, _ = claims["jti"].(string)
	}
	s.logger.Info(logging.DestinationSecurity, "Minted an IDTOKEN for a job",
		"kind", kind,
		"user", plan.Subject,
		"job_id", jobID,
		"file", plan.Name,
		"scopes", plan.Scopes,
		"project", plan.Project,
		"lifetime_seconds", int64(exp.Sub(now)/time.Second),
		"expires_at", exp.UTC().Format(time.RFC3339),
		"jti", jti,
	)
	e := audit.NewAppEvent(audit.AppTokenIssued, plan.Subject)
	e.Outcome = audit.OutcomeSuccess
	e.Target = plan.Subject
	e.Subject = jobID
	e.Details = map[string]any{
		"Kind":    kind,
		"File":    plan.Name,
		"Scopes":  append([]string(nil), plan.Scopes...),
		"Expires": exp.Unix(),
		"Jti":     jti,
	}
	s.recordApp(context.Background(), e)
	return &jobIDToken{
		Name:      plan.Name,
		Scopes:    plan.Scopes,
		ExpiresAt: time.Unix(exp.Unix(), 0),
		JTI:       jti,
		token:     token,
	}, nil
}
