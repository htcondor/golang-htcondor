package httpserver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/apaccess"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/knobs"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A job's credential for its own access point.
//
// A job that names apaccess.Service among its OAuth services gets an
// IDTOKEN for its owner, at READ and WRITE on this access point. This
// server mints the token and stores it in the credd; HTCondor delivers
// it, and delivers each replacement, as it does any OAuth credential.
//
// One token serves all of an owner's jobs, because the credd keeps one
// credential per owner and service. It is replaced at half its life for
// as long as the owner has a job in the queue that asks for it: one
// submission therefore keeps its owner's token current for as long as it
// is queued, however short the credential it was made with.
//
// Only for an owner who asked through this server, where what the caller's
// credential allows was checked (job_ap_token_accounts). The queue says
// whose a job is and not how it was submitted. Which tokens are current is
// not kept across a restart: the first pass replaces them all.

const (
	// DefaultJobAPTokenLifetime is how long the token is valid when
	// HTTP_API_JOB_AP_TOKEN_LIFETIME is unset.
	DefaultJobAPTokenLifetime = 2 * time.Hour

	// MinJobAPTokenLifetime is the shortest it may be. Half of it has to
	// outlast a pass of the refresher and then a SEC_CREDENTIAL_REFRESH
	// at the execute node, five minutes each by default.
	MinJobAPTokenLifetime = 30 * time.Minute

	// jobAPTokenInterval is how often the refresher looks at the queue,
	// and jobAPTokenRetry how soon it looks again after it could not.
	jobAPTokenInterval = 5 * time.Minute
	jobAPTokenRetry    = 30 * time.Second

	// jobAPTokenTimeout bounds one store in the credd, or one query.
	jobAPTokenTimeout = 30 * time.Second

	// jobAPTokenForget is how long after last asking an owner with no job
	// left is forgotten.
	jobAPTokenForget = 24 * time.Hour

	// jobAPTokenHeld is how long a held job keeps its owner's token
	// current. Once it is released, the next pass takes it up again.
	jobAPTokenHeld = 24 * time.Hour

	// jobAPShellTimeout bounds asking whether a job is set up for its
	// shells to use the access point, which every shell waits for.
	jobAPShellTimeout = 5 * time.Second

	// jobAPSettingsTTL is how long the schedd's name and collectors are
	// reused.
	jobAPSettingsTTL = 5 * time.Minute
)

// jobAPTokenLevels are what condor_submit, condor_q and condor_rm need.
var jobAPTokenLevels = []string{"READ", "WRITE"}

var (
	errJobAPTokenOff = errors.New("jobs are not given credentials for this access point")
	// errJobAPTokenDirectory is for an account a directory assigned. What
	// it may do, for which project and until when, is the directory's to
	// say at each sign-in, and a token renewed from the queue would
	// outlast the answer.
	errJobAPTokenDirectory = errors.New("accounts assigned by a directory cannot have one")
	errJobAPTokenShared    = errors.New("the account's name is also in use in another domain")
)

// jobAPTokens is what this server remembers of the tokens it stored.
type jobAPTokens struct {
	// locks serializes the work for one owner.
	locks connectorLocks

	mu     sync.Mutex
	stored map[string]jobAPTokenStored // by user@domain

	settings   apaccess.Settings
	settingsAt time.Time
}

type jobAPTokenStored struct{ at, expires time.Time }

func (t *jobAPTokens) get(account string) (jobAPTokenStored, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.stored[account]
	return st, ok
}

func (t *jobAPTokens) put(account string, st jobAPTokenStored) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stored == nil {
		t.stored = map[string]jobAPTokenStored{}
	}
	t.stored[account] = st
}

// keep forgets every account not in accounts whose token has expired.
func (t *jobAPTokens) keep(accounts map[string]bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for a, st := range t.stored {
		if !accounts[a] && now.After(st.expires) {
			delete(t.stored, a)
		}
	}
}

// due reports whether the token is past half its life.
func (st jobAPTokenStored) due(now time.Time) bool {
	return !now.Before(st.at.Add(st.expires.Sub(st.at) / 2))
}

// jobAPTokenLifetimeOrDefault applies the default and the floor.
func jobAPTokenLifetimeOrDefault(d time.Duration) time.Duration {
	switch {
	case d <= 0:
		return DefaultJobAPTokenLifetime
	case d < MinJobAPTokenLifetime:
		return MinJobAPTokenLifetime
	}
	return d
}

// jobAPTokenUnusable says why HTTP_API_JOB_AP_TOKEN cannot take effect on
// this server, or "".
func (s *Handler) jobAPTokenUnusable() string {
	switch {
	case s.multi != nil:
		return "it is not available in multi-AP mode"
	case s.signingKeyPath == "" || s.trustDomain == "":
		return "this server has no signing key or TRUST_DOMAIN to issue tokens with"
	case s.uidDomain == "":
		return "this server has no UID_DOMAIN"
	}
	return ""
}

func (s *Handler) jobAPTokenEnabled() bool {
	return s.jobAPToken && s.jobAPTokenUnusable() == ""
}

// jobAPAccount is owner as user@UID_DOMAIN, when it is an account this
// server mints such a token for: one of the access point's own, and not
// one HTCondor itself runs as.
func (s *Handler) jobAPAccount(owner string) (string, error) {
	name, domain, qualified := strings.Cut(owner, "@")
	if name == "" {
		return "", errors.New("there is no authenticated user")
	}
	if qualified && !strings.EqualFold(domain, s.uidDomain) {
		return "", fmt.Errorf("%s is not an account of %s", owner, s.uidDomain)
	}
	if strings.EqualFold(name, "root") || strings.EqualFold(name, "condor") {
		return "", fmt.Errorf("the account %s cannot have one", name)
	}
	return name + "@" + s.uidDomain, nil
}

// ensureJobAPToken makes sure the credd holds a current token for the
// context's user. A failure is the caller's to report: the job that asked
// would be held without one.
func (s *Handler) ensureJobAPToken(ctx context.Context) error {
	if !s.jobAPTokenEnabled() {
		return errJobAPTokenOff
	}
	if ownerscope.UserScoped(ctx) {
		return errJobAPTokenDirectory
	}
	if project := ownerscope.Project(ctx); project != "" {
		return fmt.Errorf("%w, %s: its jobs cannot have one", htcondor.ErrOutsideProject, project)
	}
	account, err := s.jobAPAccount(htcondor.GetAuthenticatedUserFromContext(ctx))
	if err != nil {
		return err
	}
	if err := s.storeJobAPToken(ctx, account); err != nil {
		return err
	}
	if s.db == nil {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO job_ap_token_accounts (account, asked_at) VALUES (?, ?)
		ON CONFLICT(account) DO UPDATE SET asked_at = excluded.asked_at`, account, time.Now().Unix()); err != nil {
		return fmt.Errorf("recording that it is to be renewed: %w", err)
	}
	return nil
}

// jobAPTokenAccounts are the accounts that asked through this server, and
// when each last did. Without a database that is what this process has
// stored.
func (s *Handler) jobAPTokenAccounts(ctx context.Context) (map[string]time.Time, error) {
	asked := map[string]time.Time{}
	if s.db == nil {
		s.jobAPTokens.mu.Lock()
		defer s.jobAPTokens.mu.Unlock()
		for account, st := range s.jobAPTokens.stored {
			asked[account] = st.at
		}
		return asked, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT account, asked_at FROM job_ap_token_accounts`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var account string
		var at int64
		if err := rows.Scan(&account, &at); err != nil {
			return nil, err
		}
		asked[account] = time.Unix(at, 0)
	}
	return asked, rows.Err()
}

// userRecordQuerier reads the schedd's user records.
type userRecordQuerier interface {
	QueryUserRecords(ctx context.Context, opts *htcondor.UserRecordQueryOptions) ([]htcondor.UserRecord, error)
}

// checkJobAPAccount asks the schedd whether account may have a token: not
// when it is disabled, and not when another account has the same name in
// another domain. The credd files an owner's credentials by name alone, so
// those two have one between them.
func (s *Handler) checkJobAPAccount(ctx context.Context, account string) error {
	if s.isPlacementAccount(ctx, account) {
		return errJobAPTokenDirectory
	}
	name, _, _ := strings.Cut(account, "@")
	if shared, err := s.placementAccountNamed(ctx, name); err != nil {
		return err
	} else if shared {
		return errJobAPTokenShared
	}
	var records userRecordQuerier
	if rc := s.placementOnboard.records; rc != nil {
		records = rc
	} else if schedd := s.getSchedd(); schedd != nil {
		records = schedd
	} else {
		return errors.New("no schedd is configured")
	}
	found, err := records.QueryUserRecords(htcondor.WithDaemonCredential(ctx, "checking an account before giving its jobs a credential"),
		&htcondor.UserRecordQueryOptions{
			Constraint: "splitUserName(User)[0] == " + htcondor.QuoteClassAdString(name),
			Projection: []string{"User", "Enabled", "DisableReason"},
		})
	if err != nil {
		return fmt.Errorf("reading the schedd's user records: %w", err)
	}
	for i := range found {
		if _, domain, qualified := strings.Cut(found[i].User, "@"); qualified && !strings.EqualFold(domain, s.uidDomain) {
			return errJobAPTokenShared
		}
		if found[i].IsDisabled() {
			if why := found[i].DisableReason; why != "" {
				return fmt.Errorf("the account is disabled: %s", why)
			}
			return errors.New("the account is disabled")
		}
	}
	return nil
}

// placementAccountNamed reports whether an account a directory assigned has
// this name, in whatever domain. Such an account need not have submitted
// yet, and then the schedd has no record of it.
func (s *Handler) placementAccountNamed(ctx context.Context, name string) (bool, error) {
	if s.db == nil {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM placement_oauth_subjects
		WHERE lower(substr(subject, 1, ?)) = lower(?)`, len([]rune(name))+1, name+"@").Scan(&n)
	if err != nil {
		return false, fmt.Errorf("reading the directory's accounts: %w", err)
	}
	return n > 0, nil
}

// storeJobAPToken mints a token for account and stores it in the credd,
// unless the one this server last stored is there and not past half its
// life.
func (s *Handler) storeJobAPToken(ctx context.Context, account string) error {
	ctx, cancel := context.WithTimeout(ctx, jobAPTokenTimeout)
	defer cancel()
	unlock, err := s.jobAPTokens.locks.lock(ctx, account, connectors.ID{})
	if err != nil {
		return err
	}
	defer unlock()

	credd := s.getCredd()
	if credd == nil || !s.creddAvailable.Load() {
		return errCreddUnavailable
	}
	actCtx, err := s.actAsOwner(ctx, account, creddAuthz, creddActLifetime)
	if err != nil {
		return err
	}
	now := time.Now()
	if st, ok := s.jobAPTokens.get(account); ok && !st.due(now) {
		// The credd removes an owner's credentials some time after their
		// last job leaves, and the owner can.
		if status, err := credd.GetServiceCredStatus(actCtx, htcondor.CredTypeOAuth, apaccess.Service, "", ""); err == nil && status.Exists {
			return nil
		}
	}
	if err := s.checkJobAPAccount(ctx, account); err != nil {
		return err
	}
	project, err := s.tokenProject(ctx, account, "")
	if err != nil {
		return err
	}
	token, err := s.mintJobIDToken(&jobIDTokenPlan{
		Kind:     jobAPTokenKind,
		Name:     apaccess.CredentialFile,
		Scopes:   jobAPTokenLevels,
		Lifetime: s.jobAPTokenLifetime,
		Subject:  account,
		Project:  project,
	}, "")
	if err != nil {
		return err
	}
	// The bare token, so that the directory it is delivered to is one
	// HTCondor's tools read tokens from. NeedRefresh=false: this server
	// replaces it, and no credmon should look at it.
	noRefresh := false
	if err := credd.PutServiceCred(actCtx, htcondor.CredTypeOAuth, []byte(token.token+"\n"),
		apaccess.Service, "", "", &noRefresh); err != nil {
		return fmt.Errorf("storing the token in the credd: %w", err)
	}
	s.jobAPTokens.put(account, jobAPTokenStored{at: now, expires: token.ExpiresAt})
	return nil
}

// prepareJobAPToken is the step every submission takes: a submit file that
// asks for the credential has it stored first. Where the feature is off,
// the name is left to mean whatever the access point makes of it.
func (s *Handler) prepareJobAPToken(ctx context.Context, submitFile string) error {
	if !s.jobAPTokenEnabled() || !apaccess.Requested(submitFile) {
		return nil
	}
	if err := s.ensureJobAPToken(ctx); err != nil {
		return fmt.Errorf("the job asks for a credential for this access point (%s), which could not be supplied: %w",
			apaccess.Service, err)
	}
	return nil
}

// jobAPSession readies a session this server is about to start to use the
// access point, and says how its tools will find it. With false the
// session starts as it would without the feature: a shell that cannot
// submit is better than no shell.
func (s *Handler) jobAPSession(ctx context.Context) (apaccess.Settings, bool) {
	if !s.jobAPTokenEnabled() {
		return apaccess.Settings{}, false
	}
	settings, err := s.jobAPSettings(ctx)
	if err == nil {
		err = s.ensureJobAPToken(ctx)
	}
	if err != nil {
		s.logger.Warn(logging.DestinationHTTP, "Starting a session that cannot submit to this access point",
			"user", htcondor.GetAuthenticatedUserFromContext(ctx), "error", err)
		return apaccess.Settings{}, false
	}
	return settings, true
}

// jobAPSettings reads the schedd's name and collectors, or reuses them.
func (s *Handler) jobAPSettings(ctx context.Context) (apaccess.Settings, error) {
	t := &s.jobAPTokens
	t.mu.Lock()
	settings, at := t.settings, t.settingsAt
	t.mu.Unlock()
	if !at.IsZero() && time.Since(at) < jobAPSettingsTTL {
		return settings, nil
	}
	name, collector, aerr := s.annexSchedd(ctx)
	if aerr != nil {
		return apaccess.Settings{}, aerr
	}
	settings = apaccess.Settings{Schedd: name, Collector: collector, UIDDomain: s.uidDomain}
	if !settings.Valid() {
		return apaccess.Settings{}, errors.New("the schedd's advertised name or collector is not usable")
	}
	t.mu.Lock()
	t.settings, t.settingsAt = settings, time.Now()
	t.mu.Unlock()
	return settings, nil
}

// jobHasAPShell reports whether a job is a session whose script set it up
// to use this access point. Any error is no: its shell is then the plain
// one.
func (s *Handler) jobHasAPShell(ctx context.Context, cluster, proc int) bool {
	if !s.jobAPTokenEnabled() {
		return false
	}
	schedd := s.scheddFor(ctx)
	if schedd == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, jobAPShellTimeout)
	defer cancel()
	ads, _, err := schedd.QueryWithOptions(ctx,
		fmt.Sprintf("ClusterId == %d && ProcId == %d", cluster, proc),
		&htcondor.QueryOptions{Projection: []string{apaccess.SessionAttr}, Limit: 1})
	if err != nil || len(ads) == 0 {
		return false
	}
	marked, ok := ads[0].EvaluateAttrBool(apaccess.SessionAttr)
	return ok && marked
}

// startJobAPTokens runs the refresher.
func (s *Handler) startJobAPTokens(ctx context.Context) {
	if !s.jobAPToken {
		return
	}
	if why := s.jobAPTokenUnusable(); why != "" {
		s.logger.Error(logging.DestinationHTTP, "Jobs will not be given credentials for this access point: "+why,
			"parameter", knobs.JobAPToken.Name())
		return
	}
	s.logger.Info(logging.DestinationHTTP, "Jobs can ask for a credential for this access point",
		"service", apaccess.Service, "lifetime", s.jobAPTokenLifetime.String())
	s.background(func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		failing := "" // what the last pass was logged as failing with
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			next := jobAPTokenInterval
			switch err := s.refreshJobAPTokens(ctx); {
			case err != nil:
				next = jobAPTokenRetry
				if ctx.Err() == nil && err.Error() != failing {
					failing = err.Error()
					s.logger.Warn(logging.DestinationHTTP, "Could not renew jobs' credentials for this access point; trying until it works",
						"error", err)
				}
			case failing != "":
				failing = ""
				s.logger.Info(logging.DestinationHTTP, "Jobs' credentials for this access point are being renewed again")
			}
			timer.Reset(next)
		}
	})
}

// jobAPTokenConstraint selects the jobs that ask for the token.
func jobAPTokenConstraint() string {
	return fmt.Sprintf("stringListIMember(%s, OAuthServicesNeeded) && JobStatus != 3 && JobStatus != 4",
		htcondor.QuoteClassAdString(apaccess.Service))
}

// jobAPTokenUsers are the owners of those jobs: true where one of them
// keeps the token current, false where all have been held too long to.
func jobAPTokenUsers(ads []*classad.ClassAd, now time.Time) map[string]bool {
	users := map[string]bool{}
	for _, ad := range ads {
		user, ok := ad.EvaluateAttrString("User")
		if !ok {
			continue
		}
		status, _ := ad.EvaluateAttrInt("JobStatus")
		since, _ := ad.EvaluateAttrInt("EnteredCurrentStatus")
		users[user] = users[user] || status != jobStatusHeld || now.Sub(time.Unix(since, 0)) < jobAPTokenHeld
	}
	return users
}

// refreshJobAPTokens is one pass: every owner with a job that asks for the
// token has one that is not past half its life. The error is for a pass
// that could not be made; one owner's failure is logged, and tried again
// on the next.
func (s *Handler) refreshJobAPTokens(ctx context.Context) error {
	if s.getCredd() == nil || !s.creddAvailable.Load() {
		return errCreddUnavailable
	}
	schedd := s.getSchedd()
	if schedd == nil {
		return errors.New("no schedd is configured")
	}
	qctx, cancel := context.WithTimeout(ctx, jobAPTokenTimeout)
	defer cancel()
	ads, _, err := schedd.QueryWithOptions(
		htcondor.WithDaemonCredential(qctx, "renewing jobs' access point credentials"),
		jobAPTokenConstraint(), &htcondor.QueryOptions{
			Projection: []string{"User", "JobStatus", "EnteredCurrentStatus"}, Limit: -1})
	if err != nil {
		return fmt.Errorf("reading the queue: %w", err)
	}
	return s.renewJobAPTokens(ctx, jobAPTokenUsers(ads, time.Now()))
}

// renewJobAPTokens replaces the tokens that are due, of those users who
// asked through this server, and forgets accounts with no job left. users
// is jobAPTokenUsers.
func (s *Handler) renewJobAPTokens(ctx context.Context, users map[string]bool) error {
	asked, err := s.jobAPTokenAccounts(ctx)
	if err != nil {
		return fmt.Errorf("reading who asked: %w", err)
	}
	accounts := map[string]bool{}
	for user, current := range users {
		account, err := s.jobAPAccount(user)
		if err != nil {
			s.logger.Debug(logging.DestinationHTTP, "Not renewing a job's credential for this access point",
				"user", user, "reason", err)
			continue
		}
		if _, ok := asked[account]; !ok {
			s.logger.Debug(logging.DestinationHTTP, "Not renewing a job's credential for this access point",
				"user", user, "reason", "it was not asked for through this server")
			continue
		}
		accounts[account] = accounts[account] || current
	}
	for account, current := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !current {
			continue
		}
		if err := s.storeJobAPToken(ctx, account); err != nil {
			s.logger.Warn(logging.DestinationHTTP, "Could not renew a user's credential for this access point",
				"user", account, "error", err)
		}
	}
	now := time.Now()
	s.jobAPTokens.keep(accounts, now)
	for account, at := range asked {
		if _, queued := accounts[account]; queued || s.db == nil || now.Sub(at) < jobAPTokenForget {
			continue
		}
		// asked_at again, for a submit since the list was read.
		if _, err := s.db.ExecContext(ctx, `DELETE FROM job_ap_token_accounts WHERE account = ? AND asked_at = ?`,
			account, at.Unix()); err != nil {
			return fmt.Errorf("forgetting %s: %w", account, err)
		}
	}
	return nil
}
