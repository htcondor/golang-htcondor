//go:build linux

package usercli

import (
	"golang.org/x/sys/unix"
)

// kernelKeyCache keeps the derived store key in the kernel session keyring,
// so one passphrase entry serves every run in the login session until the
// key times out. Where the keyring is unavailable (a seccomp profile that
// blocks keyctl, for one) it silently caches nothing.
type kernelKeyCache struct{}

// About a day, the lifetime Pelican gives its cached credential password.
// A variable so a test can watch a key expire.
var keyCacheTimeoutSeconds = 100000

func platformKeyCache() keyCache { return kernelKeyCache{} }

func keyCacheDescription(keyID string) string { return "htcondor-api:token-store:" + keyID }

func (kernelKeyCache) find(keyID string) (int, bool) {
	id, err := unix.KeyctlSearch(unix.KEY_SPEC_SESSION_KEYRING, "user", keyCacheDescription(keyID), 0)
	return id, err == nil
}

func (c kernelKeyCache) get(keyID string) []byte {
	id, ok := c.find(keyID)
	if !ok {
		return nil
	}
	buf := make([]byte, 64)
	n, err := unix.KeyctlBuffer(unix.KEYCTL_READ, id, buf, 0)
	if err != nil || n != 32 {
		return nil
	}
	return buf[:n]
}

func (kernelKeyCache) put(keyID string, key []byte) {
	id, err := unix.AddKey("user", keyCacheDescription(keyID), key, unix.KEY_SPEC_SESSION_KEYRING)
	if err != nil {
		return
	}
	if _, err := unix.KeyctlInt(unix.KEYCTL_SET_TIMEOUT, id, keyCacheTimeoutSeconds, 0, 0); err != nil {
		// A key that cannot expire is not one to leave behind.
		_, _ = unix.KeyctlInt(unix.KEYCTL_INVALIDATE, id, 0, 0, 0)
	}
}

func (c kernelKeyCache) drop(keyID string) {
	if id, ok := c.find(keyID); ok {
		_, _ = unix.KeyctlInt(unix.KEYCTL_INVALIDATE, id, 0, 0, 0)
	}
}
