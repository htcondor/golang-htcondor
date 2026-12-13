package usercli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"

	"golang.org/x/crypto/argon2"
	"golang.org/x/term"
)

// defaultProtection is the protection a new token store gets: the macOS
// Keychain where there is one, a passphrase everywhere else.
func defaultProtection() tokenProtection {
	if platformKeychain() != nil {
		return protectionKeychain
	}
	return protectionPassphrase
}

func defaultKeySources(p tokenProtection) (keySource, error) {
	switch p {
	case protectionPassphrase:
		return &passphraseSource{
			prompt: promptTerminal,
			cache:  platformKeyCache(),
			params: defaultKDFParams,
		}, nil
	case protectionKeychain:
		kc := platformKeychain()
		if kc == nil {
			return nil, errors.New("keychain protection is available only on macOS")
		}
		return &keychainSource{kc: kc}, nil
	}
	return nil, fmt.Errorf("no key source for protection %q", p)
}

// ---- passphrase ----

// RFC 9106's second recommended argon2id setting.
var defaultKDFParams = kdfParams{Algorithm: "argon2id", Time: 3, MemoryKiB: 64 * 1024, Threads: 4}

const passphraseAttempts = 3

var errNoTerminal = errors.New("the token store needs a passphrase and standard input is not a terminal to ask for one; " +
	"to keep tokens for unattended use, store them unencrypted with --protect none")

// keyCache holds a derived key between runs so the passphrase is not asked
// for every time. Linux uses the kernel keyring; elsewhere there is none.
type keyCache interface {
	get(keyID string) []byte
	put(keyID string, key []byte)
	drop(keyID string)
}

type passphraseSource struct {
	prompt func(msg string) ([]byte, error)
	cache  keyCache
	params kdfParams
}

func (p *passphraseSource) newKey(ref *keyRef) ([]byte, error) {
	pass, err := p.prompt("Choose a passphrase to protect your htcondor-api tokens: ")
	if err != nil {
		return nil, err
	}
	if len(pass) == 0 {
		return nil, errors.New("empty passphrase; to store tokens unencrypted, use --protect none")
	}
	again, err := p.prompt("Enter the passphrase again: ")
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(pass, again) {
		return nil, errors.New("the passphrases did not match")
	}
	id, err := newKeyID()
	if err != nil {
		return nil, err
	}
	params := p.params
	params.Salt = make([]byte, 16)
	if _, err := rand.Read(params.Salt); err != nil {
		return nil, err
	}
	key := deriveKey(pass, params)
	ref.KeyID = id
	ref.KDF = &params
	p.cache.put(id, key)
	return key, nil
}

func (p *passphraseSource) unlock(ref keyRef, opens func([]byte) bool) ([]byte, error) {
	if err := ref.KDF.validate(); err != nil {
		return nil, err
	}
	if key := p.cache.get(ref.KeyID); key != nil {
		if opens(key) {
			return key, nil
		}
		p.cache.drop(ref.KeyID)
	}
	for i := 0; i < passphraseAttempts; i++ {
		pass, err := p.prompt("Passphrase for your htcondor-api tokens: ")
		if err != nil {
			return nil, err
		}
		key := deriveKey(pass, *ref.KDF)
		if opens(key) {
			p.cache.put(ref.KeyID, key)
			return key, nil
		}
		fmt.Fprintln(os.Stderr, "That passphrase does not open the token store.")
	}
	return nil, errors.New("incorrect passphrase")
}

func (p *passphraseSource) forget(ref keyRef) {
	p.cache.drop(ref.KeyID)
}

func deriveKey(pass []byte, k kdfParams) []byte {
	return argon2.IDKey(pass, k.Salt, k.Time, k.MemoryKiB, k.Threads, 32)
}

// validate bounds the parameters read from a store file, which anyone who
// can write the file controls, so a planted file cannot make the next
// unlock allocate without limit.
func (k *kdfParams) validate() error {
	switch {
	case k == nil:
		return errors.New("passphrase-protected store has no key-derivation parameters")
	case k.Algorithm != "argon2id":
		return fmt.Errorf("unsupported key derivation %q", k.Algorithm)
	case len(k.Salt) < 16:
		return errors.New("key-derivation salt is too short")
	case k.Time < 1 || k.Time > 16:
		return fmt.Errorf("key-derivation time %d is out of range", k.Time)
	case k.MemoryKiB < 8*1024 || k.MemoryKiB > 1024*1024:
		return fmt.Errorf("key-derivation memory %d KiB is out of range", k.MemoryKiB)
	case k.Threads < 1 || k.Threads > 64:
		return fmt.Errorf("key-derivation threads %d is out of range", k.Threads)
	}
	return nil
}

func promptTerminal(msg string) ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, errNoTerminal
	}
	fmt.Fprint(os.Stderr, msg)
	pass, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	return pass, err
}

// ---- macOS Keychain ----

var errKeychainItemNotFound = errors.New("keychain item not found")

// keychain stores a secret string under an account name.
type keychain interface {
	get(account string) (string, error)
	set(account, secret string) error
	remove(account string) error
}

// keychainSource keeps a random store key in the Keychain. The store file
// records only the key's id, which names the Keychain item.
type keychainSource struct {
	kc keychain
}

func keychainAccount(keyID string) string { return "token-store-" + keyID }

func (k *keychainSource) newKey(ref *keyRef) ([]byte, error) {
	id, err := newKeyID()
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	secret := base64.StdEncoding.EncodeToString(key)
	account := keychainAccount(id)
	if err := k.kc.set(account, secret); err != nil {
		return nil, fmt.Errorf("storing the token store key in the Keychain: %w", err)
	}
	// Read it back: "security -i" can report success for a write that
	// did not happen.
	got, err := k.kc.get(account)
	if err != nil || got != secret {
		return nil, errors.New("storing the token store key in the Keychain failed (is the login keychain locked?)")
	}
	ref.KeyID = id
	return key, nil
}

func (k *keychainSource) unlock(ref keyRef, opens func([]byte) bool) ([]byte, error) {
	secret, err := k.kc.get(keychainAccount(ref.KeyID))
	if errors.Is(err, errKeychainItemNotFound) {
		return nil, errors.New("its key is not in your Keychain; delete the store with 'htcondor-api token delete --all' and fetch again")
	}
	if err != nil {
		return nil, fmt.Errorf("reading its key from the Keychain: %w", err)
	}
	key, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || !opens(key) {
		return nil, errors.New("the key in your Keychain does not open it")
	}
	return key, nil
}

func (k *keychainSource) forget(ref keyRef) {
	_ = k.kc.remove(keychainAccount(ref.KeyID))
}
