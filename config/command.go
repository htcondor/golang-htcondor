package config

import (
	"errors"
	"os/exec"
	"sync/atomic"
)

// CommandStarter starts the process for a configuration command: an
// `include command : ...` line, its `include ifexist command` and
// `include : ... |` forms, and a LOCAL_CONFIG_FILE entry ending in `|`. It
// must behave like cmd.Start: on success the caller reads the output and
// calls cmd.Wait.
type CommandStarter func(cmd *exec.Cmd) error

var commandStarter atomic.Pointer[CommandStarter]

// ErrCommandNeedsStarter is returned for a configuration command read by a
// process that runs with a non-root effective uid while root is its real or
// saved uid, when no CommandStarter is installed.
var ErrCommandNeedsStarter = errors.New("config: this process has a non-root effective uid and a root real or saved uid; " +
	"configuration commands need a starter (see SetCommandStarter)")

// SetCommandStarter installs the function that starts every configuration
// command's process. Passing nil removes it.
//
// droppriv.Manager.Start installs one that starts the command as the condor
// account (droppriv.Manager.StartAsCondor), and droppriv.Manager.Stop
// removes it. A process that changes its uids some other way should install
// its own.
//
// With no starter installed, a command starts with cmd.Start, as the current
// user. The exception is a process whose effective uid is not root while its
// real or saved uid is root: there the command is refused with
// ErrCommandNeedsStarter.
func SetCommandStarter(start CommandStarter) {
	if start == nil {
		commandStarter.Store(nil)
		return
	}
	commandStarter.Store(&start)
}

// startCommand starts cmd with the installed CommandStarter, if any.
func startCommand(cmd *exec.Cmd) error {
	if start := commandStarter.Load(); start != nil {
		return (*start)(cmd)
	}
	if droppedFromRoot() {
		return ErrCommandNeedsStarter
	}
	return cmd.Start()
}

// droppedFromRoot reports whether the process runs with a non-root effective
// uid while root is its real or saved uid. A variable so tests can set it.
var droppedFromRoot = uidsDroppedFromRoot
