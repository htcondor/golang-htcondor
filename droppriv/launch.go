package droppriv

import (
	"errors"
	"os/exec"
	"strings"
)

// ErrCondorIsRoot is returned by StartAsCondor when the configured condor account is
// uid 0 or gid 0: starting the child "as condor" would start it as root.
var ErrCondorIsRoot = errors.New("condor account resolves to root")

// StartAsUser starts cmd with the child process running as userName (its uid/gid) -- so a daemon
// can launch a supervised subprocess under an unprivileged account (e.g. "nobody"). It reuses
// the package's per-thread root elevation: only the forking thread briefly regains root, just
// long enough for the child to setuid to the target user, then the thread's credentials are
// restored. The rest of the process never runs as root.
//
// It starts cmd as the current user (no drop) when userName is "" or when the process is not
// privileged to change the child's user (a development/unprivileged run). "root" and "condor"
// are rejected (validateUsername) -- use StartAsCondor for the condor account.
//
// The caller sets everything else on cmd (Args, Env, Stdin/out/err, Dir) as usual; StartAsUser
// only sets SysProcAttr.Credential. cmd.Wait is the caller's responsibility.
func (m *Manager) StartAsUser(userName string, cmd *exec.Cmd) error {
	if strings.TrimSpace(userName) == "" {
		return cmd.Start()
	}
	if err := validateUsername(userName); err != nil {
		return err
	}
	target, err := m.resolveUser(userName)
	if err != nil {
		return err
	}
	return startAsUser(target, cmd)
}

// StartAsUser is the package-level helper delegating to the default Manager.
func StartAsUser(userName string, cmd *exec.Cmd) error {
	return DefaultManager().StartAsUser(userName, cmd)
}

// StartAsCondor starts cmd with the child process running entirely as the condor service
// account: the manager's configured identity (CONDOR_IDS, else CONDOR_USER, else "condor"),
// the same account RunAsCondor switches to. The child's real, effective and saved uid and
// gid are all the condor account's, it has no supplementary groups, and it has no
// capabilities.
//
// Use it for helper programs a daemon runs. A daemon that has dropped privileges the
// HTCondor way keeps root as its real and saved uid; a child started with a plain
// cmd.Start inherits them and runs with real uid root. StartAsCondor briefly elevates the
// forking thread, as StartAsUser does, so the child can set all three ids.
//
// When the process is not privileged to change the child's user, cmd starts as the current
// user, as with StartAsUser. Unlike RunAsCondor it does not depend on the manager being
// enabled: a daemon's privilege drop is often made by a different Manager than the one
// this is called on.
//
// It returns ErrCondorIsRoot, without starting cmd, if the process is privileged and the
// condor account resolves to uid or gid 0 (for example, the account does not exist and the
// process is root). It also refuses a cmd whose SysProcAttr carries ambient capabilities. It sets only
// SysProcAttr.Credential; cmd.Wait is the caller's responsibility.
func (m *Manager) StartAsCondor(cmd *exec.Cmd) error {
	if err := checkNoAmbientCaps(cmd); err != nil {
		return err
	}
	return startAsCondor(m.defaultIdentity, cmd)
}

// StartAsCondor is the package-level helper delegating to the default Manager.
func StartAsCondor(cmd *exec.Cmd) error {
	return DefaultManager().StartAsCondor(cmd)
}
