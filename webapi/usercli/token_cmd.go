package usercli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"text/tabwriter"
	"time"
)

func printTokenHelp() {
	fmt.Print(`USAGE:
    htcondor-api token <command> [OPTIONS]

COMMANDS:
    fetch <issuer-url>        Get an access token, signing in through a browser if needed
    refresh [<trust-domain>...]
                              Renew access tokens through stored refresh tokens, never
                              signing in or asking for a passphrase
    autorefresh enable|disable|status
                              Run 'refresh' before every HTCondor tool
    list                      List the access points you hold tokens for
    delete <trust-domain>...  Delete the tokens for one or more access points

Run 'htcondor-api token <command> --help' for a command's options.
`)
}

// runTokenCommand runs "htcondor-api token ...".
func runTokenCommand(args []string) error {
	if len(args) == 0 {
		printTokenHelp()
		return errors.New("no token command given")
	}
	switch args[0] {
	case "fetch":
		return runTokenFetch(args[1:])
	case "refresh":
		return runTokenRefresh(args[1:])
	case "autorefresh":
		return runTokenAutorefresh(args[1:])
	case "list":
		return runTokenList(args[1:])
	case "delete":
		return runTokenDelete(args[1:])
	case "help", "-h", "--help":
		printTokenHelp()
		return nil
	}
	return fmt.Errorf("unknown token command %q (want fetch, refresh, autorefresh, list or delete)", args[0])
}

// parseCommandFlags parses flags that may come before or after the
// positional arguments, which the flag package alone does not allow.
func parseCommandFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		if args[0] == "--" {
			return append(positional, args[1:]...), nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

// getTokenStorePath is where the token store lives. It is deliberately not
// in the HTCondor token directory: HTCondor reads every file there as a
// list of tokens.
func getTokenStorePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding your home directory: %w", err)
	}
	return filepath.Join(home, ".condor", "htcondor-api", "tokens.json"), nil
}

// openDefaultTokenStore opens the user's token store, along with the
// unencrypted file earlier versions kept in the token directory.
func openDefaultTokenStore() (*tokenStore, error) {
	path, err := getTokenStorePath()
	if err != nil {
		return nil, err
	}
	store, err := openTokenStore(path)
	if err != nil {
		return nil, err
	}
	if dir, err := getTokenDirectory(); err == nil {
		store.withLegacy(filepath.Join(dir, "token_info"))
	}
	return store, nil
}

func printTokenListHelp() {
	fmt.Print(`USAGE:
    htcondor-api token list

DESCRIPTION:
    List the access points "token fetch" holds tokens for: each one's trust
    domain and issuer, when its access token expires, and whether a refresh
    token is held to renew it without a browser. Listing does not need the
    token store's key, so it never asks for a passphrase.

SEE ALSO:
    htcondor-api token fetch   Get an access token
    htcondor-api token delete  Delete stored tokens
`)
}

func runTokenList(args []string) error {
	fs := flag.NewFlagSet("token list", flag.ContinueOnError)
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	positional, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		printTokenListHelp()
		return nil
	}
	if len(positional) > 0 {
		return fmt.Errorf("token list takes no arguments, got %q", positional[0])
	}

	store, err := openDefaultTokenStore()
	if err != nil {
		return err
	}
	return writeTokenList(os.Stdout, store, time.Now())
}

// errWriter keeps the first write error, so a run of prints is checked once.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) printf(format string, args ...any) {
	if e.err == nil {
		_, e.err = fmt.Fprintf(e.w, format, args...)
	}
}

func writeTokenList(out io.Writer, store *tokenStore, now time.Time) error {
	w := &errWriter{w: out}
	index := store.index()
	if len(index) == 0 && store.legacy == nil {
		w.printf("No stored tokens (%s).\n", store.path)
		return w.err
	}
	if len(index) > 0 {
		w.printf("Token store: %s (%s)\n\n", store.path, store.header.Protection.describe())
		writeTokenTable(w, index, now)
	}
	if store.legacy != nil {
		if len(index) > 0 {
			w.printf("\n")
		}
		w.printf("Not encrypted, in %s (the next 'token fetch' moves these into the token store):\n\n", store.legacyPath)
		writeTokenTable(w, buildIndex(store.legacy), now)
	}
	return w.err
}

func writeTokenTable(w *errWriter, index []tokenIndexEntry, now time.Time) {
	tw := tabwriter.NewWriter(w.w, 0, 0, 2, ' ', 0)
	t := &errWriter{w: tw}
	t.printf("TRUST DOMAIN\tISSUER\tACCESS TOKEN EXPIRES\tREFRESH TOKEN\n")
	for _, e := range index {
		expires := "unknown"
		if !e.ExpiresAt.IsZero() {
			expires = e.ExpiresAt.Local().Format("2006-01-02 15:04 MST")
			if !e.ExpiresAt.After(now) {
				expires += " (expired)"
			}
		}
		refresh := "no"
		if e.HasRefreshToken {
			refresh = "yes"
		}
		t.printf("%s\t%s\t%s\t%s\n", e.TrustDomain, e.IssuerURL, expires, refresh)
	}
	if err := tw.Flush(); t.err == nil {
		t.err = err
	}
	if w.err == nil {
		w.err = t.err
	}
}

func printTokenDeleteHelp() {
	fmt.Print(`USAGE:
    htcondor-api token delete <trust-domain>...
    htcondor-api token delete --all

DESCRIPTION:
    Delete the tokens "token fetch" stored for an access point: its refresh
    token and client registration in the token store, and its access token
    file in the HTCondor token directory. The next "token fetch" for that
    access point signs in through a browser again.

    The trust domain is the name "token list" shows, which is also the name
    of the access token's file.

    Deleting does not revoke anything at the access point; a deleted
    refresh token stays valid there until it expires.

OPTIONS:
    --all       Delete every stored token, the token store itself, and its
                key (the Keychain item on macOS). Does not need the key, so
                it also recovers from a forgotten passphrase.

    --help, -h  Show this help message

SEE ALSO:
    htcondor-api token fetch   Get an access token
    htcondor-api token list    List stored tokens
`)
}

func runTokenDelete(args []string) error {
	fs := flag.NewFlagSet("token delete", flag.ContinueOnError)
	all := fs.Bool("all", false, "")
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	domains, err := parseCommandFlags(fs, args)
	if err != nil {
		return err
	}
	if *help {
		printTokenDeleteHelp()
		return nil
	}
	if *all == (len(domains) > 0) {
		return errors.New("usage: htcondor-api token delete <trust-domain>... | --all")
	}

	store, err := openDefaultTokenStore()
	if err != nil {
		return err
	}
	return deleteTokens(store, domains, *all)
}

func deleteTokens(store *tokenStore, domains []string, all bool) error {
	held := make(map[string]bool)
	for _, e := range store.index() {
		held[e.TrustDomain] = true
	}
	for domain := range store.legacy {
		held[domain] = true
	}

	if all {
		domains = domains[:0]
		for d := range held {
			domains = append(domains, d)
		}
		sort.Strings(domains)
	}

	// Check every name before changing anything.
	accessTokenFiles := make(map[string]string)
	for _, d := range domains {
		path, err := getAccessTokenPath(d)
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); err == nil {
			accessTokenFiles[d] = path
		}
		if !held[d] && accessTokenFiles[d] == "" {
			return fmt.Errorf("no stored token for %q; 'htcondor-api token list' shows what is stored", d)
		}
	}

	remaining := 0
	for d := range held {
		if !slices.Contains(domains, d) {
			remaining++
		}
	}
	if remaining == 0 {
		// Nothing would be left: remove the store without unlocking it.
		if err := store.destroy(); err != nil {
			return err
		}
	} else if anyHeld(domains, held) {
		if err := store.prepare(); err != nil {
			return err
		}
		for _, d := range domains {
			delete(store.tokens, d)
		}
		if err := store.save(); err != nil {
			return err
		}
	}

	for _, d := range domains {
		if path := accessTokenFiles[d]; path != "" {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("removing access token %s: %w", path, err)
			}
		}
		fmt.Printf("Deleted tokens for %s\n", d)
	}
	if all && len(domains) == 0 {
		fmt.Println("No stored tokens.")
	}
	return nil
}

func anyHeld(domains []string, held map[string]bool) bool {
	for _, d := range domains {
		if held[d] {
			return true
		}
	}
	return false
}

// describeStore is one line naming the store and how it is protected.
func describeStore(store *tokenStore) string {
	return fmt.Sprintf("%s (%s)", store.path, store.protection().describe())
}
