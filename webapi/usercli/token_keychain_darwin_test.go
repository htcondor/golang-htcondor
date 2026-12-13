//go:build darwin

package usercli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestSecurityCLIKeychain drives the real security(1) against a keychain
// file of its own, never the login keychain. Opt-in, because a locked or
// unusual keychain setup can raise a GUI dialog that blocks the test.
func TestSecurityCLIKeychain(t *testing.T) {
	if os.Getenv("HTCONDOR_API_TEST_KEYCHAIN") == "" {
		t.Skip("set HTCONDOR_API_TEST_KEYCHAIN=1 to run against a scratch keychain")
	}
	path := filepath.Join(t.TempDir(), "test.keychain-db")
	const pw = "test-keychain-password"
	security := func(args ...string) {
		t.Helper()
		//nolint:gosec,noctx // G204: security(1) on the test's own scratch keychain
		if out, err := exec.Command(securityBinary, args...).CombinedOutput(); err != nil {
			t.Fatalf("security %s: %v: %s", args[0], err, out)
		}
	}
	security("create-keychain", "-p", pw, path)
	//nolint:gosec,noctx // G204: security(1) on the test's own scratch keychain
	t.Cleanup(func() { _ = exec.Command(securityBinary, "delete-keychain", path).Run() })
	security("unlock-keychain", "-p", pw, path)

	kc := securityCLI{keychainPath: path}
	src := &keychainSource{kc: kc}
	var ref keyRef
	key, err := src.newKey(&ref)
	if err != nil {
		t.Fatalf("newKey: %v", err)
	}
	got, err := src.unlock(ref, func(k []byte) bool { return string(k) == string(key) })
	if err != nil || string(got) != string(key) {
		t.Fatalf("unlock: %v", err)
	}
	src.forget(ref)
	if _, err := kc.get(keychainAccount(ref.KeyID)); !errors.Is(err, errKeychainItemNotFound) {
		t.Fatalf("after forget, get = %v, want not found", err)
	}
	if err := kc.remove(keychainAccount(ref.KeyID)); err != nil {
		t.Fatalf("removing a missing item: %v", err)
	}
}
