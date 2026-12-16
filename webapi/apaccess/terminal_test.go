package apaccess

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeTerminal is a session whose command writes out and, with hang, never
// ends by itself.
type fakeTerminal struct {
	out    string
	hang   bool
	ptyErr error

	pty     bool
	started string
	r       *io.PipeReader
	w       *io.PipeWriter
}

func (f *fakeTerminal) RequestPty(string, int, int, ssh.TerminalModes) error {
	f.pty = true
	return f.ptyErr
}

func (f *fakeTerminal) StdoutPipe() (io.Reader, error) { return f.r, nil }

func (f *fakeTerminal) Start(cmd string) error {
	f.started = cmd
	go func() {
		_, _ = io.WriteString(f.w, f.out)
		if !f.hang {
			_ = f.w.Close()
		}
	}()
	return nil
}

func (f *fakeTerminal) Close() error { return f.w.Close() }

func TestHasTerminal(t *testing.T) {
	for name, tt := range map[string]struct {
		sess fakeTerminal
		want bool
	}{
		"a terminal": {fakeTerminal{out: "a banner\r\n" + terminalFound + "\r\n"}, true},
		"none":       {fakeTerminal{out: "a banner\n"}, false},
		"refused":    {fakeTerminal{out: terminalFound, ptyErr: errors.New("no pty")}, false},
		"silent":     {fakeTerminal{hang: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			// Made here, because Close may come from another goroutine.
			tt.sess.r, tt.sess.w = io.Pipe()
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if got := HasTerminal(ctx, &tt.sess); got != tt.want {
				t.Errorf("HasTerminal = %v, want %v", got, tt.want)
			}
			if !tt.sess.pty {
				t.Error("no terminal was asked for")
			}
			if tt.sess.ptyErr == nil && tt.sess.started != terminalProbe {
				t.Errorf("ran %q", tt.sess.started)
			}
		})
	}
}

// The probe run with no terminal, as a container's command is, says so.
func TestProbeWithoutATerminal(t *testing.T) {
	s := newSandbox(t)
	s.setup()
	if out, _ := s.overSSH(terminalProbe); strings.Contains(out, terminalFound) {
		t.Errorf("found a terminal in a pipe: %q", out)
	}
}

// The probe and the login command on a terminal, which script(1) supplies.
func TestProbeWithATerminal(t *testing.T) {
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script is not installed")
	}
	s := newSandbox(t)
	s.setup()
	s.write("probe.sh", terminalProbe+"\n", 0o600)
	out, _ := s.run("/bin/sh", `if script --version >/dev/null 2>&1; then script -qec '/bin/sh ../probe.sh' /dev/null; `+
		`else script -q /dev/null /bin/sh ../probe.sh; fi </dev/null`)
	if !strings.Contains(out, terminalFound) {
		t.Errorf("no terminal was found: %q", out)
	}
}
