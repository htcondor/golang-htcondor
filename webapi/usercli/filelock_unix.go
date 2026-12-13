//go:build unix

package usercli

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// errLocked is returned when another process held the lock throughout.
var errLocked = errors.New("another htcondor-api is working on it")

// lockPollInterval is how often a waiting lockFile tries again. flock
// cannot be given a timeout, and a blocked flock cannot be abandoned.
const lockPollInterval = 100 * time.Millisecond

// lockFile takes an exclusive lock on path, creating it, and waits up to
// wait for another holder to let go. The returned function releases it.
//
// The lock is advisory and dies with the process, so a crashed holder
// never leaves it stuck.
func lockFile(path string, wait time.Duration) (func(), error) {
	//nolint:gosec // G304: a lock file in the user's own directory
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock %s: %w", path, err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("locking %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, errLocked
		}
		time.Sleep(lockPollInterval)
	}
}
