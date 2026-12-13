//go:build !linux

package droppriv

import "os/exec"

// startAsUser on non-Linux platforms starts cmd as the current user; setuid-to-user launching
// relies on the Linux privilege model the daemon runs under in production.
func startAsUser(_ Identity, cmd *exec.Cmd) error {
	return cmd.Start()
}

// startAsCondor on non-Linux platforms starts cmd as the current user, like startAsUser.
func startAsCondor(_ Identity, cmd *exec.Cmd) error {
	return cmd.Start()
}

// checkNoAmbientCaps has nothing to check: ambient capabilities are Linux-only.
func checkNoAmbientCaps(_ *exec.Cmd) error {
	return nil
}
