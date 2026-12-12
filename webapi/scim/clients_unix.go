//go:build unix

package scim

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// readClientsFile opens path without following a symbolic link and checks,
// on the open file, that it is a regular file owned by this process's
// effective user or root, with no group or other permissions.
func readClientsFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // G304: the operator's configured clients file
	if err != nil {
		return nil, fmt.Errorf("clients file: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("clients file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("clients file %s is not a regular file", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("clients file %s is accessible to others (mode %o); it must be readable by its owner only", path, perm)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("clients file %s: cannot read its owner", path)
	}
	if euid := os.Geteuid(); int(st.Uid) != euid && st.Uid != 0 {
		return nil, fmt.Errorf("clients file %s is owned by uid %d, not by this daemon (uid %d) or root", path, st.Uid, euid)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxClientsFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("clients file: %w", err)
	}
	if len(data) > maxClientsFileBytes {
		return nil, fmt.Errorf("clients file %s is larger than %d bytes", path, maxClientsFileBytes)
	}
	return data, nil
}
