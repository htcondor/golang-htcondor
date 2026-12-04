// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build unix

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// lockUnsupported reports whether flock failed because the filesystem
// cannot lock (some Lustre and NFS mounts), rather than because the
// lock is held.
func lockUnsupported(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP) ||
		errors.Is(err, syscall.ENOLCK) || errors.Is(err, syscall.EINVAL)
}

// PIDLock is a running agent's hold on its pid file.
type PIDLock struct {
	f   *os.File
	pid int
}

// Lock takes this host's pid file for the calling process, which is
// about to run the agent. It returns ErrAlreadyRunning when another
// agent holds it.
func (d *Daemon) Lock() (*PIDLock, error) {
	if err := os.MkdirAll(d.Dir, 0o700); err != nil {
		return nil, err
	}
	path := d.PIDPath()
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // our own state file
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !lockUnsupported(err) {
			_ = f.Close()
			return nil, fmt.Errorf("%w (pid %d)", ErrAlreadyRunning, readPID(path))
		}
		// No locks here: fall back on the pid and what runs as it.
		if pid := readPID(path); pid > 0 && pid != os.Getpid() && d.alive(pid) {
			_ = f.Close()
			return nil, fmt.Errorf("%w (pid %d)", ErrAlreadyRunning, pid)
		}
	}
	pid := os.Getpid()
	err = f.Truncate(0)
	if err == nil {
		_, err = f.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0)
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("writing %s: %w", path, err)
	}
	return &PIDLock{f: f, pid: pid}, nil
}

// Release empties the pid file and lets it go. The file stays: removing
// a lock file races with the next agent opening it.
func (l *PIDLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	if readPID(l.f.Name()) == l.pid {
		_ = l.f.Truncate(0)
	}
	_ = l.f.Close()
	l.f = nil
}

// Running reports the pid of the agent running on this host, if one is.
func (d *Daemon) Running() (int, bool) {
	path := d.PIDPath()
	f, err := os.Open(path) //nolint:gosec // our own state file
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	pid := readPID(path)
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	switch {
	case err == nil:
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return 0, false
	case lockUnsupported(err):
		return pid, pid > 0 && d.alive(pid)
	default:
		return pid, true
	}
}

// alive reports whether pid is a process of this user's that runs this
// agent.
func (d *Daemon) alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	cmd, ok := processCommand(pid)
	if !ok {
		return true // cannot tell; the process exists and is ours to signal
	}
	return d.isAgentCommand(cmd)
}

func (d *Daemon) isAgentCommand(cmd string) bool {
	if !strings.Contains(" "+cmd+" ", " run ") {
		return false
	}
	return strings.Contains(cmd, filepath.Base(d.Exe)) || strings.Contains(cmd, "site-agent")
}

// processCommand returns pid's command line.
func processCommand(pid int) (string, bool) {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", " ")), true
	}
	ps, err := exec.LookPath("ps")
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, ps, "-o", "command=", "-p", strconv.Itoa(pid)).Output() //nolint:gosec // fixed command
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// Start runs the agent in the background, in its own session, with its
// output appended to its log. With ifNotRunning, an agent already
// running here is success; otherwise it is ErrAlreadyRunning. env is
// added to the agent's environment.
func (d *Daemon) Start(ifNotRunning bool, env []string, out io.Writer) error {
	if pid, ok := d.Running(); ok {
		if ifNotRunning {
			_, _ = fmt.Fprintf(out, "The agent is already running (pid %d).\n", pid)
			return nil
		}
		return fmt.Errorf("%w (pid %d); stop it first with: %s stop", ErrAlreadyRunning, pid, commandName)
	}
	if err := os.MkdirAll(d.Dir, 0o700); err != nil {
		return err
	}
	logf, err := os.OpenFile(d.LogPath(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // our own log
	if err != nil {
		return fmt.Errorf("opening the agent's log: %w", err)
	}
	defer func() { _ = logf.Close() }()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer func() { _ = devnull.Close() }()

	cmd := exec.Command(d.Exe, d.Args...) //nolint:gosec,noctx // our own binary; it must outlive this process
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = devnull
	cmd.Stdout = logf
	cmd.Stderr = logf
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	// A session of its own: the agent outlives the login shell and
	// its hangup.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the agent: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	check := d.StartCheck
	if check <= 0 {
		check = 3 * time.Second
	}
	select {
	case err := <-exited:
		msg := "the agent stopped right after it started"
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
		return fmt.Errorf("%s. The end of its log, %s:\n%s", msg, d.LogPath(), tail(d.LogPath(), 15))
	case <-time.After(check):
	}
	_, _ = fmt.Fprintf(out, "The agent is running in the background (pid %d). Its log is %s.\n", cmd.Process.Pid, d.LogPath())
	return nil
}

// Stop sends the running agent SIGTERM, and SIGKILL if it has not
// stopped after StopTimeout.
func (d *Daemon) Stop(out io.Writer) error {
	pid, ok := d.Running()
	if !ok {
		_, _ = fmt.Fprintln(out, "The agent is not running on this host.")
		return nil
	}
	if pid <= 1 {
		return errors.New("an agent holds the pid file but has not written its pid; try again in a moment")
	}
	if cmd, known := processCommand(pid); known && !d.isAgentCommand(cmd) {
		return fmt.Errorf("pid %d in %s is not the agent (%q); not stopping it", pid, d.PIDPath(), cmd)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		return fmt.Errorf("stopping pid %d: %w", pid, err)
	}
	timeout := d.StopTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if d.waitStopped(pid, timeout) {
		_, _ = fmt.Fprintf(out, "The agent (pid %d) stopped.\n", pid)
		return nil
	}
	_, _ = fmt.Fprintf(out, "The agent (pid %d) did not stop within %s; killing it.\n", pid, timeout)
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if d.waitStopped(pid, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("the agent (pid %d) is still running after SIGKILL", pid)
}

func (d *Daemon) waitStopped(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p, ok := d.Running(); !ok || p != pid {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// execSelf replaces this process with the program at path.
func execSelf(path string, argv, env []string) error {
	return syscall.Exec(path, argv, env) //nolint:gosec // our own new build, checked against the manifest
}
