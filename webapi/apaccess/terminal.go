package apaccess

import (
	"context"
	"io"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	// terminalProbe prints terminalFound where a command has a terminal
	// and LoginCommand would find its script.
	terminalProbe = awaitLogin +
		`if [ -r ` + dirInJob + `/login" ] && [ -t 0 ] && (: < /dev/tty) 2>/dev/null; then echo ` + terminalFound + `; fi`
	terminalFound = "htcondor-ap-terminal"

	// terminalTimeout bounds the probe, its wait for the script included.
	terminalTimeout = 20 * time.Second
)

// TerminalSession is the part of an SSH session in a job HasTerminal uses.
type TerminalSession interface {
	RequestPty(term string, h, w int, modes ssh.TerminalModes) error
	StdoutPipe() (io.Reader, error)
	Start(cmd string) error
	Close() error
}

// HasTerminal reports whether LoginCommand can be given a terminal in this
// job. HTCondor gives one to a container job's shell and not to a command
// run in its container, and a site can put any job in a container, so this
// asks the job. It uses sess up and closes it; a failure is no.
func HasTerminal(ctx context.Context, sess TerminalSession) bool {
	ctx, cancel := context.WithTimeout(ctx, terminalTimeout)
	defer cancel()
	// Closing it is also what ends the read below.
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer func() {
		if stop() {
			_ = sess.Close()
		}
	}()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return false
	}
	if err := sess.RequestPty("dumb", 24, 80, ssh.TerminalModes{}); err != nil {
		return false
	}
	if err := sess.Start(terminalProbe); err != nil {
		return false
	}
	out, _ := io.ReadAll(io.LimitReader(stdout, 64<<10))
	return strings.Contains(string(out), terminalFound)
}
