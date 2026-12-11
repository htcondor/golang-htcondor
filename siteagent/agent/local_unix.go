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
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// hostProcs are the host's real processes.
type hostProcs struct{}

// localLaunch backgrounds the wrapper and prints its pid. The shell is
// a session leader (Setsid) and exits at once, so the job is never the
// agent's child: no zombie waits on the agent, and the job outlives the
// agent's restarts and self-updates, which exec a new build in place.
// Its process group, the shell's pid, is the session's.
const localLaunch = `"$0" </dev/null >"$1" 2>"$2" & echo $!`

func (hostProcs) start(dir string, env []string) (pid, pgid int, ticks uint64, err error) {
	cmd := exec.Command("/bin/sh", "-c", localLaunch, //nolint:gosec,noctx // a fixed script that returns at once; the paths are its arguments
		filepath.Join(dir, siteagent.WrapperName),
		filepath.Join(dir, localOutName),
		filepath.Join(dir, localErrName))
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return 0, 0, 0, fmt.Errorf("starting the job's wrapper: %w: %s", err, msg)
		}
		return 0, 0, 0, fmt.Errorf("starting the job's wrapper: %w", err)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		return 0, 0, 0, fmt.Errorf("starting the job's wrapper: the shell printed %q, not its pid", strings.TrimSpace(string(out)))
	}
	ticks, _ = procStart(pid)
	return pid, cmd.Process.Pid, ticks, nil
}

// procStat reads a process's state and start time from /proc: ok is
// false where there is no /proc, or no such process.
func procStat(pid int) (state byte, ticks uint64, ok bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	// The command name, in parentheses, may hold spaces and parentheses:
	// the fields after it start after the last ')'.
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(string(raw[i+1:]))
	// f[0] is field 3 (state); starttime is field 22.
	if len(f) < 20 || len(f[0]) != 1 {
		return 0, 0, false
	}
	ticks, err = strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return f[0][0], ticks, true
}

// procStart is when a process started, as /proc says (clock ticks
// since boot) or, without /proc, the kernel's process table: what tells
// a job's process from a later one given the same pid.
func procStart(pid int) (uint64, bool) {
	if _, ticks, ok := procStat(pid); ok {
		return ticks, true
	}
	return sysctlStart(pid)
}

// alive reports whether the process pid that started at ticks runs.
// Where start times can be read, a job with none (its process gone
// before it could be read) is gone: any process with its pid is another.
func (hostProcs) alive(pid int, ticks uint64) bool {
	if pid <= 1 {
		return false
	}
	if state, now, ok := procStat(pid); ok {
		return state != 'Z' && state != 'X' && ticks != 0 && now == ticks
	}
	if _, err := os.Stat("/proc/self/stat"); err == nil {
		return false // /proc is there, and the process is not
	}
	if started, ok := sysctlStart(pid); ok {
		return ticks != 0 && started == ticks
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (hostProcs) signal(pgid int, sig syscall.Signal) error {
	if pgid <= 1 {
		return fmt.Errorf("process group %d is not a job's", pgid)
	}
	return syscall.Kill(-pgid, sig)
}

// rss sums the resident memory of session sid's processes, from /proc.
func (hostProcs) rss(sid int) int64 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	page := int64(os.Getpagesize())
	var total int64
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		i := bytes.LastIndexByte(raw, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(raw[i+1:]))
		// f[3] is field 6 (session); f[21] is field 24 (rss, in pages).
		if len(f) < 22 || f[3] != strconv.Itoa(sid) {
			continue
		}
		if pages, err := strconv.ParseInt(f[21], 10, 64); err == nil && pid > 0 {
			total += pages * page
		}
	}
	return total
}
