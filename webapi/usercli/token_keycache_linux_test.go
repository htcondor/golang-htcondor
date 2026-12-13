//go:build linux

package usercli

import (
	"bytes"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func requireKernelKeyring(t *testing.T) {
	t.Helper()
	probe, err := unix.AddKey("user", "htcondor-api:test-probe", []byte("probe"), unix.KEY_SPEC_SESSION_KEYRING)
	if err != nil {
		t.Skipf("kernel keyring unavailable: %v", err)
	}
	_, _ = unix.KeyctlInt(unix.KEYCTL_INVALIDATE, probe, 0, 0, 0)
}

func TestKernelKeyCache(t *testing.T) {
	requireKernelKeyring(t)
	id, err := newKeyID()
	if err != nil {
		t.Fatal(err)
	}
	c := kernelKeyCache{}
	key := bytes.Repeat([]byte{7}, 32)
	c.put(id, key)
	t.Cleanup(func() { c.drop(id) })
	if got := c.get(id); !bytes.Equal(got, key) {
		t.Fatalf("get = %x, want %x", got, key)
	}
	c.drop(id)
	if got := c.get(id); got != nil {
		t.Fatal("key still cached after drop")
	}
	if got := c.get("0123456789abcdef0123456789abcdef"); got != nil {
		t.Fatal("get of an unknown id returned a key")
	}
}

func TestKernelKeyCacheExpires(t *testing.T) {
	requireKernelKeyring(t)
	saved := keyCacheTimeoutSeconds
	keyCacheTimeoutSeconds = 1
	t.Cleanup(func() { keyCacheTimeoutSeconds = saved })

	id, err := newKeyID()
	if err != nil {
		t.Fatal(err)
	}
	c := kernelKeyCache{}
	c.put(id, bytes.Repeat([]byte{9}, 32))
	t.Cleanup(func() { c.drop(id) })
	if c.get(id) == nil {
		t.Fatal("key not cached")
	}
	time.Sleep(2500 * time.Millisecond)
	if c.get(id) != nil {
		t.Fatal("cached key outlived its timeout")
	}
}
