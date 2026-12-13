package usercli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ---- fakes ----

type fakeKeychain struct {
	items map[string]string
	// dropWrites makes set report success without storing, as
	// "security -i" can.
	dropWrites bool
}

func (f *fakeKeychain) get(account string) (string, error) {
	v, ok := f.items[account]
	if !ok {
		return "", errKeychainItemNotFound
	}
	return v, nil
}

func (f *fakeKeychain) set(account, secret string) error {
	if !f.dropWrites {
		f.items[account] = secret
	}
	return nil
}

func (f *fakeKeychain) remove(account string) error {
	delete(f.items, account)
	return nil
}

type memKeyCache struct{ keys map[string][]byte }

func (m *memKeyCache) get(id string) []byte    { return m.keys[id] }
func (m *memKeyCache) put(id string, k []byte) { m.keys[id] = append([]byte(nil), k...) }
func (m *memKeyCache) drop(id string)          { delete(m.keys, id) }

// scriptedPrompt answers passphrase prompts from a list; running out is an
// error, which is how a test asserts that no prompt happens.
type scriptedPrompt struct {
	answers []string
	asked   int
}

func (s *scriptedPrompt) next(string) ([]byte, error) {
	s.asked++
	if len(s.answers) == 0 {
		return nil, errors.New("unexpected passphrase prompt")
	}
	a := s.answers[0]
	s.answers = s.answers[1:]
	return []byte(a), nil
}

type fakeKeys struct {
	kc     *fakeKeychain
	cache  *memKeyCache
	prompt *scriptedPrompt
}

// Cheapest parameters validate accepts, so tests stay fast.
var testKDFParams = kdfParams{Algorithm: "argon2id", Time: 1, MemoryKiB: 8 * 1024, Threads: 1}

func useFakeKeys(t *testing.T) *fakeKeys {
	t.Helper()
	f := &fakeKeys{
		kc:     &fakeKeychain{items: map[string]string{}},
		cache:  &memKeyCache{keys: map[string][]byte{}},
		prompt: &scriptedPrompt{},
	}
	saved := tokenKeySources
	tokenKeySources = func(p tokenProtection) (keySource, error) {
		switch p {
		case protectionPassphrase:
			return &passphraseSource{prompt: f.prompt.next, cache: f.cache, params: testKDFParams}, nil
		case protectionKeychain:
			return &keychainSource{kc: f.kc}, nil
		}
		return saved(p)
	}
	t.Cleanup(func() { tokenKeySources = saved })
	return f
}

func sampleToken(domain string) *TokenInfo {
	return &TokenInfo{
		TrustDomain:  domain,
		ClientID:     "client-" + domain,
		ClientSecret: "cs-secret-" + domain,
		AccessToken:  "at-secret-" + domain,
		RefreshToken: "rt-secret-" + domain,
		TokenType:    "bearer",
		ExpiresAt:    time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
		Scopes:       []string{"openid", "condor:/READ"},
		IssuerURL:    "https://" + domain,
	}
}

// newStore writes a store holding the given domains under a protection.
func newStore(t *testing.T, path string, p tokenProtection, domains ...string) {
	t.Helper()
	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	s.requested = p
	if err := s.prepare(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	for _, d := range domains {
		s.put(sampleToken(d))
	}
	if err := s.save(); err != nil {
		t.Fatalf("save: %v", err)
	}
}

func assertNoSecrets(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"rt-secret", "cs-secret", "at-secret"} {
		if bytes.Contains(data, []byte(secret)) {
			t.Errorf("store file contains %q in the clear", secret)
		}
	}
}

// ---- store ----

func TestTokenStoreKeychainRoundTrip(t *testing.T) {
	keys := useFakeKeys(t)
	path := filepath.Join(t.TempDir(), "store", "tokens.json")
	newStore(t, path, protectionKeychain, "ap1.example.edu", "ap2.example.edu")

	assertNoSecrets(t, path)
	if len(keys.kc.items) != 1 {
		t.Fatalf("keychain holds %d items, want 1", len(keys.kc.items))
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("store mode = %v, want 0600", fi.Mode().Perm())
	}
	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Errorf("store directory mode = %v, want 0700", di.Mode().Perm())
	}

	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.tokens != nil {
		t.Fatal("encrypted store is unlocked before unlock()")
	}
	index := s.index()
	if len(index) != 2 || index[0].TrustDomain != "ap1.example.edu" || !index[0].HasRefreshToken {
		t.Fatalf("index without unlock = %+v", index)
	}
	if err := s.unlock(); err != nil {
		t.Fatal(err)
	}
	got := s.tokens["ap2.example.edu"]
	want := sampleToken("ap2.example.edu")
	want.AccessToken = "" // never persisted
	if got == nil || got.RefreshToken != want.RefreshToken || got.ClientSecret != want.ClientSecret ||
		got.AccessToken != "" || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("round trip: got %+v, want %+v", got, want)
	}
}

func TestTokenStoreKeychainWriteNotStored(t *testing.T) {
	keys := useFakeKeys(t)
	keys.kc.dropWrites = true
	s, err := openTokenStore(filepath.Join(t.TempDir(), "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.requested = protectionKeychain
	if err := s.prepare(); err == nil {
		t.Fatal("prepare succeeded although the Keychain did not keep the key")
	}
}

func TestTokenStorePassphrase(t *testing.T) {
	keys := useFakeKeys(t)
	path := filepath.Join(t.TempDir(), "tokens.json")

	keys.prompt.answers = []string{"correct horse", "correct horse"}
	newStore(t, path, protectionPassphrase, "ap.example.edu")
	assertNoSecrets(t, path)
	if keys.prompt.asked != 2 {
		t.Fatalf("new store asked %d times, want 2 (enter, confirm)", keys.prompt.asked)
	}

	// The cached key opens it without asking.
	keys.prompt.asked = 0
	s, _ := openTokenStore(path)
	if err := s.unlock(); err != nil {
		t.Fatalf("unlock from cache: %v", err)
	}
	if keys.prompt.asked != 0 {
		t.Fatalf("asked %d times with a cached key", keys.prompt.asked)
	}

	// With the cache empty: a wrong passphrase, then the right one.
	keys.cache.keys = map[string][]byte{}
	keys.prompt.answers = []string{"wrong", "correct horse"}
	s, _ = openTokenStore(path)
	if err := s.unlock(); err != nil {
		t.Fatalf("unlock after one wrong passphrase: %v", err)
	}
	if len(keys.cache.keys) != 1 {
		t.Fatal("a successful unlock did not cache the key")
	}

	// A stale cached key is dropped and the user is asked.
	for id := range keys.cache.keys {
		keys.cache.keys[id] = bytes.Repeat([]byte{1}, 32)
	}
	keys.prompt.answers = []string{"correct horse"}
	s, _ = openTokenStore(path)
	if err := s.unlock(); err != nil {
		t.Fatalf("unlock with a stale cached key: %v", err)
	}

	// Three wrong answers fail.
	keys.cache.keys = map[string][]byte{}
	keys.prompt.answers = []string{"a", "b", "c", "correct horse"}
	s, _ = openTokenStore(path)
	if err := s.unlock(); err == nil {
		t.Fatal("unlock succeeded after three wrong passphrases")
	}
}

func TestTokenStorePassphraseNewKeyRefusals(t *testing.T) {
	for name, answers := range map[string][]string{
		"mismatch": {"one", "two"},
		"empty":    {""},
	} {
		t.Run(name, func(t *testing.T) {
			keys := useFakeKeys(t)
			keys.prompt.answers = answers
			s, _ := openTokenStore(filepath.Join(t.TempDir(), "tokens.json"))
			s.requested = protectionPassphrase
			if err := s.prepare(); err == nil {
				t.Fatal("prepare accepted the passphrase")
			}
		})
	}
}

func TestTokenStoreDetectsTamperedHeader(t *testing.T) {
	useFakeKeys(t)
	path := filepath.Join(t.TempDir(), "tokens.json")
	newStore(t, path, protectionKeychain, "ap.example.edu")

	data, _ := os.ReadFile(path) //nolint:gosec // the test's own file
	var f tokenStoreFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	f.Header = json.RawMessage(strings.Replace(string(f.Header), "https://ap.example.edu", "https://evil.example.com", 1))
	data, _ = json.Marshal(f)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := openTokenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.unlock(); err == nil {
		t.Fatal("unlock accepted a store whose header was edited")
	}
}

func TestTokenStoreChangeProtection(t *testing.T) {
	keys := useFakeKeys(t)
	path := filepath.Join(t.TempDir(), "tokens.json")
	newStore(t, path, protectionKeychain, "ap.example.edu")

	// keychain -> none: readable without a key, and the Keychain item goes.
	s, _ := openTokenStore(path)
	s.requested = protectionNone
	if !s.needsRewrite() {
		t.Fatal("a protection change does not need a rewrite")
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if len(keys.kc.items) != 0 {
		t.Fatalf("keychain still holds %d items after switching to none", len(keys.kc.items))
	}
	s, _ = openTokenStore(path)
	if s.tokens == nil || s.tokens["ap.example.edu"].RefreshToken != "rt-secret-ap.example.edu" {
		t.Fatal("unencrypted store does not hold the token")
	}

	// none -> passphrase.
	keys.prompt.answers = []string{"pw", "pw"}
	s.requested = protectionPassphrase
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	assertNoSecrets(t, path)
	s, _ = openTokenStore(path)
	if s.header.Protection != protectionPassphrase {
		t.Fatalf("protection = %q", s.header.Protection)
	}

	// Without a request, an existing store keeps its protection.
	s.requested = ""
	if s.needsRewrite() || s.protection() != protectionPassphrase {
		t.Fatal("an existing store does not keep its protection")
	}
}

func TestTokenStoreAdoptsLegacyFile(t *testing.T) {
	useFakeKeys(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "tokens.json")
	newStore(t, path, protectionKeychain, "ap.example.edu")

	legacyPath := filepath.Join(dir, "tokens.d", "token_info")
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	stale := sampleToken("ap.example.edu")
	stale.RefreshToken = "stale"
	legacy, _ := json.Marshal(map[string]any{"tokens": map[string]*TokenInfo{
		"ap.example.edu":  stale,
		"old.example.edu": sampleToken("old.example.edu"),
	}})
	if err := os.WriteFile(legacyPath, legacy, 0o600); err != nil {
		t.Fatal(err)
	}

	s, _ := openTokenStore(path)
	s.withLegacy(legacyPath)
	if !s.needsRewrite() {
		t.Fatal("an old token file does not need a rewrite")
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old token file still exists: %v", err)
	}
	s, _ = openTokenStore(path)
	if err := s.unlock(); err != nil {
		t.Fatal(err)
	}
	if s.tokens["old.example.edu"] == nil {
		t.Fatal("token from the old file was not adopted")
	}
	if s.tokens["ap.example.edu"].RefreshToken != "rt-secret-ap.example.edu" {
		t.Fatal("old file overrode a token already in the store")
	}
}

func TestTokenStoreIgnoresForeignLegacyFile(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "token_info")
	if err := os.WriteFile(legacyPath, []byte("eyJhbGciOi.not.json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := openTokenStore(filepath.Join(dir, "tokens.json"))
	s.withLegacy(legacyPath)
	if s.legacy != nil || s.needsRewrite() {
		t.Fatal("a token_info file this tool did not write was taken for the old store")
	}
}

func TestTokenStoreEmptyIsRemoved(t *testing.T) {
	keys := useFakeKeys(t)
	path := filepath.Join(t.TempDir(), "tokens.json")
	newStore(t, path, protectionKeychain, "ap.example.edu")

	s, _ := openTokenStore(path)
	if err := s.prepare(); err != nil {
		t.Fatal(err)
	}
	delete(s.tokens, "ap.example.edu")
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty store was written instead of removed")
	}
	if len(keys.kc.items) != 0 {
		t.Fatal("removing the store left its Keychain item")
	}
}

func TestTokenStoreRejectsUnknownVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte(`{"header":{"version":2,"protection":"none","index":[]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openTokenStore(path); err == nil {
		t.Fatal("opened a store of an unknown version")
	}
}

func TestKDFParamsValidate(t *testing.T) {
	good := defaultKDFParams
	good.Salt = make([]byte, 16)
	if err := good.validate(); err != nil {
		t.Fatalf("default parameters rejected: %v", err)
	}
	for name, mutate := range map[string]func(*kdfParams){
		"algorithm":   func(k *kdfParams) { k.Algorithm = "pbkdf2" },
		"short salt":  func(k *kdfParams) { k.Salt = k.Salt[:8] },
		"zero time":   func(k *kdfParams) { k.Time = 0 },
		"huge memory": func(k *kdfParams) { k.MemoryKiB = 1 << 30 },
		"no threads":  func(k *kdfParams) { k.Threads = 0 },
	} {
		k := good
		k.Salt = append([]byte(nil), good.Salt...)
		mutate(&k)
		if err := k.validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	var nilParams *kdfParams
	if err := nilParams.validate(); err == nil {
		t.Error("nil parameters accepted")
	}
}

// ---- commands ----

// useTokenHome points the home directory and HTCondor's token directory at
// a temporary directory, returning the token directory.
func useTokenHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	tokensDir := filepath.Join(home, ".condor", "tokens.d")
	cfg := filepath.Join(home, "condor_config")
	if err := os.WriteFile(cfg, []byte("SEC_TOKEN_DIRECTORY = "+tokensDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CONDOR_CONFIG", cfg)
	return tokensDir
}

func writeAccessToken(t *testing.T, tokensDir, domain string) string {
	t.Helper()
	if err := os.MkdirAll(tokensDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(tokensDir, domain)
	if err := os.WriteFile(p, []byte("at\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTokenDelete(t *testing.T) {
	keys := useFakeKeys(t)
	tokensDir := useTokenHome(t)
	storePath, _ := getTokenStorePath()
	newStore(t, storePath, protectionKeychain, "a.example.edu", "b.example.edu")
	atA := writeAccessToken(t, tokensDir, "a.example.edu")
	atB := writeAccessToken(t, tokensDir, "b.example.edu")

	if err := runTokenDelete([]string{"nobody.example.edu"}); err == nil {
		t.Fatal("deleting an unknown trust domain succeeded")
	}
	if err := runTokenDelete(nil); err == nil {
		t.Fatal("delete with no trust domain succeeded")
	}
	if err := runTokenDelete([]string{"--all", "a.example.edu"}); err == nil {
		t.Fatal("delete with both --all and a trust domain succeeded")
	}

	if err := runTokenDelete([]string{"a.example.edu"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(atA); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("access token for the deleted domain is still there")
	}
	if _, err := os.Stat(atB); err != nil {
		t.Fatal("access token for the other domain was removed")
	}
	s, _ := openTokenStore(storePath)
	if idx := s.index(); len(idx) != 1 || idx[0].TrustDomain != "b.example.edu" {
		t.Fatalf("store after delete = %+v", idx)
	}

	// --all needs no key: the prompt and the cache are both empty, and the
	// Keychain item is removed rather than read.
	if err := runTokenDelete([]string{"--all"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("store survived delete --all")
	}
	if _, err := os.Stat(atB); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("access token survived delete --all")
	}
	if len(keys.kc.items) != 0 {
		t.Fatal("Keychain item survived delete --all")
	}
}

func TestTokenDeleteLastNeedsNoPassphrase(t *testing.T) {
	keys := useFakeKeys(t)
	useTokenHome(t)
	storePath, _ := getTokenStorePath()
	keys.prompt.answers = []string{"pw", "pw"}
	newStore(t, storePath, protectionPassphrase, "a.example.edu")
	keys.cache.keys = map[string][]byte{}

	// Deleting the only token removes the store without unlocking it, so it
	// works with the passphrase forgotten.
	if err := runTokenDelete([]string{"a.example.edu"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("store survived deleting its only token")
	}
}

func TestTokenListNeedsNoKey(t *testing.T) {
	keys := useFakeKeys(t)
	useTokenHome(t)
	storePath, _ := getTokenStorePath()
	keys.prompt.answers = []string{"pw", "pw"}
	newStore(t, storePath, protectionPassphrase, "a.example.edu")
	keys.cache.keys = map[string][]byte{}
	keys.prompt.asked = 0

	store, err := openDefaultTokenStore()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := writeTokenList(&out, store, now); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"a.example.edu", "https://a.example.edu", "(expired)", "yes", "passphrase"} {
		if !strings.Contains(text, want) {
			t.Errorf("list output lacks %q:\n%s", want, text)
		}
	}
	if keys.prompt.asked != 0 {
		t.Fatal("list asked for a passphrase")
	}
}

func TestTokenListEmpty(t *testing.T) {
	useTokenHome(t)
	store, err := openDefaultTokenStore()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := writeTokenList(&out, store, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "No stored tokens") {
		t.Fatalf("empty list = %q", out.String())
	}
}

func TestRunTokenCommandRejectsUnknown(t *testing.T) {
	if err := runTokenCommand([]string{"lsit"}); err == nil {
		t.Fatal("unknown token command accepted")
	}
	if err := runTokenList([]string{"extra"}); err == nil {
		t.Fatal("token list accepted an argument")
	}
}

func TestParseTokenFetchArgs(t *testing.T) {
	cfg, p, err := parseTokenFetchArgs([]string{"https://ap.example.edu:8443"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TrustDomain != "ap.example.edu:8443" || p != "" || len(cfg.Scopes) != len(defaultFetchScopes) {
		t.Fatalf("defaults: %+v, protection %q", cfg, p)
	}

	cfg, p, err = parseTokenFetchArgs([]string{"--protect", "none", "https://ap.example.edu", "--scopes=openid,READ", "--trust-domain", "td"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IssuerURL != "https://ap.example.edu" || cfg.TrustDomain != "td" || p != protectionNone ||
		strings.Join(cfg.Scopes, " ") != "openid condor:/READ" {
		t.Fatalf("flags around the issuer: %+v, protection %q", cfg, p)
	}

	cfg, _, err = parseTokenFetchArgs([]string{"https://ap.example.edu", "-h"})
	if err != nil || cfg != nil {
		t.Fatalf("help: cfg %+v, err %v", cfg, err)
	}

	for name, args := range map[string][]string{
		"no issuer":          {},
		"two issuers":        {"https://a", "https://b"},
		"unknown flag":       {"https://a", "--scope", "READ"},
		"missing value":      {"https://a", "--trust-domain"},
		"empty trust domain": {"https://a", "--trust-domain="},
		"empty scopes":       {"https://a", "--scopes", " , "},
		"bad protection":     {"https://a", "--protect", "rot13"},
		"no host":            {"not-a-url"},
	} {
		if _, _, err := parseTokenFetchArgs(args); err == nil {
			t.Errorf("%s: accepted %q", name, args)
		}
	}
}
