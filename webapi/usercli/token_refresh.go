package usercli

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Unattended renewal.
//
// "token refresh" renews access tokens through their stored refresh tokens
// and never by anything else: no browser, no passphrase prompt, and with
// --quiet no output at all. It runs where nobody is watching -- before
// every HTCondor tool, from user_config ("token autorefresh"), and before
// every ssh connection, inside "ssh refresh" -- so its no-op path reads
// one file, and a renewal that failed is not retried for a while.

const (
	// accessRenewBefore is how much life an access token must have left
	// to be used as it is.
	accessRenewBefore = 10 * time.Minute
	// unattendedBackoff is how long a failed unattended renewal waits
	// before the next try. Without it an unreachable access point would
	// stall every condor_q and every ssh for the length of a timeout.
	unattendedBackoff = 5 * time.Minute
	// unattendedHTTPTimeout replaces httpTimeout for unattended runs.
	unattendedHTTPTimeout = 10 * time.Second
	// refreshLockWait is how long a renewal waits for another one to
	// finish. Two renewals at once would spend the same refresh token,
	// and a server that rotates them revokes the grant on reuse.
	refreshLockWait = 15 * time.Second
	// unattendedEnv is set by the unattended commands. One that finds it
	// set does nothing, so a configuration that runs one from inside
	// another cannot recurse.
	unattendedEnv = "HTCONDOR_API_UNATTENDED"
)

var errNoPrompt = errors.New("the token store is protected by a passphrase, and unattended renewal never asks for one; " +
	"run 'htcondor-api token fetch' to unlock it")

// signInNeeded is the error for a domain nothing stored can renew.
func signInNeeded(domain string) error {
	return fmt.Errorf("no refresh token is stored for %s; sign in with 'htcondor-api token fetch'", domain)
}

func printTokenRefreshHelp() {
	fmt.Print(`USAGE:
    htcondor-api token refresh [--quiet] [<trust-domain>...]

DESCRIPTION:
    Renew access tokens that expire within ten minutes, through their stored
    refresh tokens. Without arguments, renews every stored token that can be
    renewed.

    It never opens a browser and never asks for a passphrase, so it is safe
    to run unattended: from cron, or before every HTCondor tool (see
    'htcondor-api token autorefresh'). A token store protected by a
    passphrase can be renewed only while its key is cached, which on Linux
    is about a day after 'htcondor-api token fetch' last asked for it.

OPTIONS:
    --quiet     Print nothing, and exit 0 whatever happens. After a failed
                renewal, do not try again for five minutes.

    --help, -h  Show this help message

SEE ALSO:
    htcondor-api token fetch        Get an access token, signing in if needed
    htcondor-api token autorefresh  Run this before every HTCondor tool
`)
}

func runTokenRefresh(args []string) error {
	fs := flag.NewFlagSet("token refresh", flag.ContinueOnError)
	quiet := fs.Bool("quiet", false, "")
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	domains, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		printTokenRefreshHelp()
		return nil
	}
	if os.Getenv(unattendedEnv) != "" {
		return nil
	}
	_ = os.Setenv(unattendedEnv, "1")

	out := io.Writer(os.Stdout)
	if *quiet {
		out = io.Discard
		httpTimeout = unattendedHTTPTimeout
	}
	err = refreshTokens(out, domains, *quiet, time.Now())
	if *quiet {
		return nil
	}
	return err
}

// refreshTokens renews the named domains, or every renewable one, and
// reports each on out.
func refreshTokens(out io.Writer, domains []string, backoff bool, now time.Time) error {
	path, err := getTokenStorePath()
	if err != nil {
		return err
	}
	store, err := openTokenStore(path)
	if err != nil {
		return err
	}
	entries := map[string]tokenIndexEntry{}
	for _, e := range store.index() {
		entries[e.TrustDomain] = e
	}
	if len(domains) == 0 {
		for _, e := range store.index() {
			if e.HasRefreshToken {
				domains = append(domains, e.TrustDomain)
			}
		}
		if len(domains) == 0 {
			_, err := fmt.Fprintf(out, "No stored token can be renewed (%s).\n", path)
			return err
		}
	}

	var failed []string
	for _, d := range domains {
		e, ok := entries[d]
		if !ok {
			failed = append(failed, d)
			_, _ = fmt.Fprintf(out, "%s: %v\n", d, signInNeeded(d))
			continue
		}
		if freshFor(e, accessRenewBefore, now) {
			_, _ = fmt.Fprintf(out, "%s: good until %s\n", d, e.ExpiresAt.Local().Format(time.DateTime))
			continue
		}
		info, err := renewAccessToken(d, backoff)
		if err != nil {
			failed = append(failed, d)
			_, _ = fmt.Fprintf(out, "%s: %v\n", d, err)
			continue
		}
		_, _ = fmt.Fprintf(out, "%s: renewed, good until %s\n", d, info.ExpiresAt.Local().Format(time.DateTime))
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not renew %s", strings.Join(failed, ", "))
	}
	return nil
}

// freshFor reports whether an index entry's access token has more than d
// left at now.
func freshFor(e tokenIndexEntry, d time.Duration, now time.Time) bool {
	return !e.ExpiresAt.IsZero() && e.ExpiresAt.After(now.Add(d))
}

func indexEntry(store *tokenStore, domain string) (tokenIndexEntry, bool) {
	for _, e := range store.index() {
		if e.TrustDomain == domain {
			return e, true
		}
	}
	return tokenIndexEntry{}, false
}

// readAccessToken reads the access token "token fetch" saved for domain.
func readAccessToken(domain string) (string, error) {
	path, err := getAccessTokenPath(domain)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: our own file in the user's token directory
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return token, nil
}

// accessTokenFor returns an access token for domain with a few minutes
// left, renewing it without a person if it must.
func accessTokenFor(domain string, backoff bool, now time.Time) (string, error) {
	path, err := getTokenStorePath()
	if err != nil {
		return "", err
	}
	store, err := openTokenStore(path)
	if err != nil {
		return "", err
	}
	if e, ok := indexEntry(store, domain); ok {
		if freshFor(e, accessRenewBefore, now) {
			if token, err := readAccessToken(domain); err == nil {
				return token, nil
			}
		}
		info, err := renewAccessToken(domain, backoff)
		if err != nil {
			return "", err
		}
		return info.AccessToken, nil
	}
	// Not one "token fetch" stored: a token put in the token directory
	// some other way still serves.
	if token, err := checkExistingToken(domain); err == nil {
		return token, nil
	}
	return "", signInNeeded(domain)
}

// renewAccessToken renews domain's access token through its refresh
// token, under the store's lock, without prompting. With backoff, a
// renewal that failed recently is not tried again yet.
func renewAccessToken(domain string, backoff bool) (*TokenInfo, error) {
	path, err := getTokenStorePath()
	if err != nil {
		return nil, err
	}
	unlock, err := lockFile(path+".lock", refreshLockWait)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Read again under the lock: another process may have renewed it
	// while this one waited.
	store, err := openTokenStore(path)
	if err != nil {
		return nil, err
	}
	e, ok := indexEntry(store, domain)
	if !ok || !e.HasRefreshToken {
		return nil, signInNeeded(domain)
	}
	if freshFor(e, accessRenewBefore, time.Now()) {
		if token, err := readAccessToken(domain); err == nil {
			return &TokenInfo{TrustDomain: domain, AccessToken: token, ExpiresAt: e.ExpiresAt, IssuerURL: e.IssuerURL}, nil
		}
	}
	failures := loadRefreshFailures()
	if f, ok := failures[domain]; ok && backoff && time.Since(f.At) < unattendedBackoff {
		return nil, fmt.Errorf("renewal failed at %s (%s); next try after %s",
			f.At.Local().Format(time.TimeOnly), f.Error, f.At.Add(unattendedBackoff).Local().Format(time.TimeOnly))
	}

	info, err := renewLocked(store, domain)
	if err != nil {
		failures[domain] = refreshFailure{At: time.Now(), Error: err.Error()}
	} else {
		delete(failures, domain)
	}
	saveRefreshFailures(failures)
	return info, err
}

func renewLocked(store *tokenStore, domain string) (*TokenInfo, error) {
	store.noPrompt = true
	if err := store.prepare(); err != nil {
		return nil, err
	}
	info := store.tokens[domain]
	if info == nil || info.RefreshToken == "" {
		return nil, signInNeeded(domain)
	}
	renewed, err := refreshToken(info)
	if err != nil {
		return nil, err
	}
	if err := saveAccessToken(renewed); err != nil {
		return nil, fmt.Errorf("saving the access token: %w", err)
	}
	store.put(renewed)
	if err := store.save(); err != nil {
		return nil, fmt.Errorf("saving the refresh token: %w", err)
	}
	return renewed, nil
}

// refreshFailure is the last failed renewal of one trust domain.
type refreshFailure struct {
	At    time.Time `json:"at"`
	Error string    `json:"error"`
}

func refreshFailuresPath() (string, error) {
	path, err := getTokenStorePath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "refresh-failures.json"), nil
}

// loadRefreshFailures reads the failure record. A missing or unreadable
// one is empty: it only ever delays a retry.
func loadRefreshFailures() map[string]refreshFailure {
	failures := map[string]refreshFailure{}
	path, err := refreshFailuresPath()
	if err != nil {
		return failures
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: our own file in the user's home
	if err != nil {
		return failures
	}
	_ = json.Unmarshal(data, &failures)
	return failures
}

// saveRefreshFailures writes the record, removing it when it is empty.
// Best effort, like loadRefreshFailures.
func saveRefreshFailures(failures map[string]refreshFailure) {
	path, err := refreshFailuresPath()
	if err != nil {
		return
	}
	if len(failures) == 0 {
		_ = os.Remove(path)
		return
	}
	data, err := json.Marshal(failures)
	if err != nil {
		return
	}
	_ = writeFileAtomic(path, data)
}
