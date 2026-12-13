package usercli

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// The token store holds what "token fetch" needs to get a new access token
// without a browser: the refresh token and the OAuth2 client registration.
// The access token itself is not in it; that goes to the HTCondor token
// directory, where condor tools read it.
//
// On disk the store is one JSON object:
//
//	{"header": {...}, "nonce": "...", "ciphertext": "..."}
//
// The header is in the clear so "token list" can work without the key; it
// names the protection and the key, and indexes the trust domains held (no
// secrets). The ciphertext is AES-256-GCM over the token map, with the
// header's exact bytes as additional data, so an edited header is caught at
// the next unlock. A store protected by "none" carries the token map in a
// "tokens" member instead of a ciphertext.

const tokenStoreVersion = 1

// tokenProtection is how the token store's contents are protected.
type tokenProtection string

const (
	protectionNone       tokenProtection = "none"
	protectionPassphrase tokenProtection = "passphrase"
	protectionKeychain   tokenProtection = "keychain"
)

func parseProtection(s string) (tokenProtection, error) {
	switch p := tokenProtection(s); p {
	case protectionNone, protectionPassphrase, protectionKeychain:
		return p, nil
	}
	return "", fmt.Errorf("unknown protection %q (want keychain, passphrase or none)", s)
}

func (p tokenProtection) describe() string {
	switch p {
	case protectionNone:
		return "not encrypted"
	case protectionPassphrase:
		return "encrypted, passphrase"
	case protectionKeychain:
		return "encrypted, key in macOS Keychain"
	}
	return string(p)
}

// tokenIndexEntry is the clear-text description of one stored token. It
// holds nothing that would let anyone use the token.
type tokenIndexEntry struct {
	TrustDomain     string    `json:"trust_domain"`
	IssuerURL       string    `json:"issuer_url"`
	ExpiresAt       time.Time `json:"access_token_expires_at"`
	Scopes          []string  `json:"scopes,omitempty"`
	HasRefreshToken bool      `json:"has_refresh_token"`
}

// kdfParams are the argon2id parameters that turn a passphrase into the
// store's key.
type kdfParams struct {
	Algorithm string `json:"algorithm"`
	Salt      []byte `json:"salt"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint8  `json:"threads"`
}

type tokenStoreHeader struct {
	Version    int               `json:"version"`
	Protection tokenProtection   `json:"protection"`
	KeyID      string            `json:"key_id,omitempty"`
	KDF        *kdfParams        `json:"kdf,omitempty"`
	Index      []tokenIndexEntry `json:"index"`
}

type tokenStoreFile struct {
	Header     json.RawMessage       `json:"header"`
	Nonce      []byte                `json:"nonce,omitempty"`
	Ciphertext []byte                `json:"ciphertext,omitempty"`
	Tokens     map[string]*TokenInfo `json:"tokens,omitempty"`
}

// keyRef identifies a store key: its protection and what the key source
// needs to find or re-derive it.
type keyRef struct {
	Protection tokenProtection
	KeyID      string
	KDF        *kdfParams
}

// keySource creates and recovers store keys for one kind of protection.
type keySource interface {
	// newKey makes the key for a store being written for the first time
	// (or re-keyed), filling in what is needed to find it again.
	newKey(ref *keyRef) ([]byte, error)
	// unlock recovers the key of an existing store. opens reports whether
	// a candidate key decrypts the store.
	unlock(ref keyRef, opens func([]byte) bool) ([]byte, error)
	// forget discards the key: a Keychain item, a cached key. Best effort.
	forget(ref keyRef)
}

// keySources returns the key source for a protection. A variable so tests
// can substitute sources that neither prompt nor touch the Keychain.
var tokenKeySources = defaultKeySources

var keyIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// tokenStore is an open token store.
type tokenStore struct {
	path   string
	exists bool
	header tokenStoreHeader
	sealed *tokenStoreFile

	// tokens is nil until the store is unlocked.
	tokens map[string]*TokenInfo
	key    []byte
	ref    keyRef

	// requested is the protection asked for on the command line, if any.
	requested tokenProtection
	// noPrompt refuses any prompt for a passphrase: the store is opened
	// only with a key the Keychain or the key cache already holds. Set by
	// the unattended commands, which run where a prompt would hang, or
	// would appear in the middle of another program's output.
	noPrompt bool
	// retired are keys to forget once the store is saved under a new one.
	retired []keyRef

	// legacy holds tokens from the file older versions kept, unencrypted,
	// inside the HTCondor token directory. They join the store at the next
	// save, and the old file is removed.
	legacyPath string
	legacy     map[string]*TokenInfo
}

// openTokenStore reads the store's header and, for an unencrypted store,
// its tokens. An encrypted store stays locked until unlock or prepare.
func openTokenStore(path string) (*tokenStore, error) {
	s := &tokenStore{path: path}
	//nolint:gosec // G304: path is the user's own store under their home directory
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		s.tokens = make(map[string]*TokenInfo)
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading token store: %w", err)
	}
	var f tokenStoreFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("token store %s is not readable: %w", path, err)
	}
	if err := json.Unmarshal(f.Header, &s.header); err != nil {
		return nil, fmt.Errorf("token store %s has an unreadable header: %w", path, err)
	}
	if s.header.Version != tokenStoreVersion {
		return nil, fmt.Errorf("token store %s is version %d; this htcondor-api reads version %d",
			path, s.header.Version, tokenStoreVersion)
	}
	if _, err := parseProtection(string(s.header.Protection)); err != nil {
		return nil, fmt.Errorf("token store %s: %w", path, err)
	}
	s.exists = true
	s.sealed = &f
	s.ref = keyRef{Protection: s.header.Protection, KeyID: s.header.KeyID, KDF: s.header.KDF}
	if s.header.Protection == protectionNone {
		s.tokens = f.Tokens
		if s.tokens == nil {
			s.tokens = make(map[string]*TokenInfo)
		}
		return s, nil
	}
	if !keyIDPattern.MatchString(s.header.KeyID) {
		return nil, fmt.Errorf("token store %s has a malformed key id", path)
	}
	if len(f.Nonce) != 12 || len(f.Ciphertext) == 0 {
		return nil, fmt.Errorf("token store %s is encrypted but has no ciphertext", path)
	}
	return s, nil
}

// withLegacy loads the token file older versions kept at path, if any.
func (s *tokenStore) withLegacy(path string) {
	//nolint:gosec // G304: path is in the user's own token directory
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var old struct {
		Tokens map[string]*TokenInfo `json:"tokens"`
	}
	if err := json.Unmarshal(data, &old); err != nil || len(old.Tokens) == 0 {
		// Not the file this tool wrote; leave it alone.
		return
	}
	s.legacyPath = path
	s.legacy = old.Tokens
}

// index lists what the store holds without unlocking it.
func (s *tokenStore) index() []tokenIndexEntry {
	if s.tokens != nil {
		return buildIndex(s.tokens)
	}
	return s.header.Index
}

// protection is what the store will be protected by when next saved.
func (s *tokenStore) protection() tokenProtection {
	switch {
	case s.requested != "":
		return s.requested
	case s.exists:
		return s.header.Protection
	}
	return defaultProtection()
}

// needsRewrite reports whether the store must be written even when no
// token has changed: to adopt the old file or change protection.
func (s *tokenStore) needsRewrite() bool {
	if s.legacy != nil {
		return true
	}
	return s.exists && s.requested != "" && s.requested != s.header.Protection
}

// unlock decrypts an encrypted store.
func (s *tokenStore) unlock() error {
	if s.tokens != nil {
		return nil
	}
	src, err := s.keySource(s.ref.Protection)
	if err != nil {
		return err
	}
	key, err := src.unlock(s.ref, func(k []byte) bool {
		_, err := s.open(k)
		return err == nil
	})
	if err != nil {
		return fmt.Errorf("unlocking token store %s: %w", s.path, err)
	}
	tokens, err := s.open(key)
	if err != nil {
		return fmt.Errorf("unlocking token store %s: %w", s.path, err)
	}
	s.tokens = tokens
	s.key = key
	return nil
}

func (s *tokenStore) open(key []byte) (map[string]*TokenInfo, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, s.sealed.Nonce, s.sealed.Ciphertext, s.sealed.Header)
	if err != nil {
		return nil, errors.New("the key does not decrypt the store, or the store was modified")
	}
	tokens := make(map[string]*TokenInfo)
	if err := json.Unmarshal(plain, &tokens); err != nil {
		return nil, fmt.Errorf("decrypted token store is not readable: %w", err)
	}
	return tokens, nil
}

// prepare unlocks the store and makes sure a key for the protection it will
// be saved under is in hand. It is where any prompt happens, so a caller
// runs it before work that would be lost if the store could not be saved.
func (s *tokenStore) prepare() error {
	if err := s.unlock(); err != nil {
		return err
	}
	for domain, info := range s.legacy {
		if _, ok := s.tokens[domain]; !ok {
			s.tokens[domain] = info
		}
	}
	// s.ref is the key in hand: the existing store's, or one an earlier
	// prepare made for a store not yet written. Empty for neither.
	target := s.protection()
	if target == s.ref.Protection && (target == protectionNone || s.key != nil) {
		return nil
	}
	if target == protectionNone {
		s.retire()
		s.ref = keyRef{Protection: protectionNone}
		return nil
	}
	src, err := s.keySource(target)
	if err != nil {
		return err
	}
	ref := keyRef{Protection: target}
	key, err := src.newKey(&ref)
	if err != nil {
		return err
	}
	s.retire()
	s.key = key
	s.ref = ref
	return nil
}

// keySource is tokenKeySources, made unable to prompt when the store is
// opened with noPrompt.
func (s *tokenStore) keySource(p tokenProtection) (keySource, error) {
	src, err := tokenKeySources(p)
	if err != nil || !s.noPrompt {
		return src, err
	}
	if ps, ok := src.(*passphraseSource); ok {
		quiet := *ps
		quiet.prompt = func(string) ([]byte, error) { return nil, errNoPrompt }
		return &quiet, nil
	}
	return src, nil
}

func (s *tokenStore) retire() {
	if s.key != nil && s.ref.Protection != protectionNone {
		s.retired = append(s.retired, s.ref)
	}
	s.key = nil
}

// put records a token. The store must have been prepared.
func (s *tokenStore) put(info *TokenInfo) {
	s.tokens[info.TrustDomain] = info
}

// save writes the store, encrypted under its key unless its protection is
// none. A store left empty is removed instead, along with its key.
func (s *tokenStore) save() error {
	if err := s.prepare(); err != nil {
		return err
	}
	if len(s.tokens) == 0 {
		return s.destroy()
	}
	h := tokenStoreHeader{
		Version:    tokenStoreVersion,
		Protection: s.ref.Protection,
		KeyID:      s.ref.KeyID,
		KDF:        s.ref.KDF,
		Index:      buildIndex(s.tokens),
	}
	rawHeader, err := json.Marshal(h)
	if err != nil {
		return err
	}
	f := tokenStoreFile{Header: rawHeader}
	if h.Protection == protectionNone {
		f.Tokens = s.tokens
	} else {
		//nolint:gosec // G117: the client secret is meant to be here; this is the plaintext about to be sealed
		plain, err := json.Marshal(s.tokens)
		if err != nil {
			return err
		}
		gcm, err := newGCM(s.key)
		if err != nil {
			return err
		}
		f.Nonce = make([]byte, gcm.NonceSize())
		if _, err := rand.Read(f.Nonce); err != nil {
			return err
		}
		f.Ciphertext = gcm.Seal(nil, f.Nonce, plain, rawHeader)
	}
	// Compact, never indented: the header's bytes are the ciphertext's
	// additional data and must reach the reader unchanged.
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, append(data, '\n')); err != nil {
		return fmt.Errorf("writing token store: %w", err)
	}
	s.exists = true
	s.header = h
	s.sealed = &f
	s.forgetRetired()
	s.removeLegacy()
	return nil
}

// destroy removes the store file and forgets its key, without needing to
// unlock it.
func (s *tokenStore) destroy() error {
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing token store: %w", err)
	}
	if s.exists || s.key != nil {
		s.retired = append(s.retired, s.ref)
	}
	s.forgetRetired()
	s.removeLegacy()
	s.exists = false
	s.header = tokenStoreHeader{}
	s.sealed = nil
	s.tokens = make(map[string]*TokenInfo)
	s.key = nil
	s.ref = keyRef{}
	return nil
}

func (s *tokenStore) forgetRetired() {
	for _, ref := range s.retired {
		if ref.Protection == protectionNone || ref.Protection == "" {
			continue
		}
		if src, err := tokenKeySources(ref.Protection); err == nil {
			src.forget(ref)
		}
	}
	s.retired = nil
}

func (s *tokenStore) removeLegacy() {
	if s.legacyPath == "" {
		return
	}
	if err := os.Remove(s.legacyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "Warning: could not remove the old token file %s: %v\n", s.legacyPath, err)
		return
	}
	s.legacyPath = ""
	s.legacy = nil
}

func buildIndex(tokens map[string]*TokenInfo) []tokenIndexEntry {
	index := make([]tokenIndexEntry, 0, len(tokens))
	for domain, info := range tokens {
		index = append(index, tokenIndexEntry{
			TrustDomain:     domain,
			IssuerURL:       info.IssuerURL,
			ExpiresAt:       info.ExpiresAt,
			Scopes:          info.Scopes,
			HasRefreshToken: info.RefreshToken != "",
		})
	}
	sort.Slice(index, func(i, j int) bool { return index[i].TrustDomain < index[j].TrustDomain })
	return index
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("store key is %d bytes, want 32", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func newKeyID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// writeFileAtomic replaces path with data, mode 0600, by renaming a
// temporary file over it, so a reader never sees a half-written store.
func writeFileAtomic(path string, data []byte) error {
	return writeFileAtomicMode(path, data, 0o600)
}

// writeFileAtomicMode is writeFileAtomic with the new file's mode.
func writeFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".htcondor-api-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
