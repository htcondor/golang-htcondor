package sshgateway

import (
	"testing"

	"golang.org/x/crypto/ssh"
)

// Server.Environment replaces the shell and wraps commands, and leaves a
// subsystem to the job's own sshd. A client that asked for a terminal gets
// the job's own shell where the replacement could not have one.
func TestEnvironmentSession(t *testing.T) {
	shell := func(e *environmentSession) error { return e.Shell() }
	shellOnPty := func(e *environmentSession) error {
		if err := e.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err != nil {
			return err
		}
		return e.Shell()
	}
	for name, tt := range map[string]struct {
		do       func(*environmentSession) error
		terminal bool
		want     string
	}{
		"shell":                  {shell, false, "exec: login"},
		"shell on a terminal":    {shellOnPty, true, "exec: login"},
		"shell without terminal": {shellOnPty, false, "shell"},
		"command":                {func(e *environmentSession) error { return e.Start("condor_q") }, false, "exec: env; condor_q"},
		"subsystem":              {func(e *environmentSession) error { return e.RequestSubsystem("sftp") }, false, "subsystem: sftp"},
	} {
		sess := newFakeSession()
		e := &environmentSession{
			JobSession:  sess,
			env:         &JobEnvironment{Login: "login", Command: func(c string) string { return "env; " + c }},
			hasTerminal: func() bool { return tt.terminal },
		}
		if err := tt.do(e); err != nil {
			t.Fatal(err)
		}
		if got := sess.snapshot(); got.started != tt.want {
			t.Errorf("%s: started %q, want %q", name, got.started, tt.want)
		}
	}
}
