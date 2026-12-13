//go:build !unix

package usercli

import (
	"errors"
	"time"
)

var errLocked = errors.New("another htcondor-api is working on it")

// lockFile does not lock where there is no flock: two refreshes at once
// may both spend the refresh token, and the second may then fail.
func lockFile(_ string, _ time.Duration) (func(), error) {
	return func() {}, nil
}
