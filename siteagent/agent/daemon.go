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

package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Daemon starts, stops and reports on the background agent on this
// host.
//
// The state directory is usually in a home directory that every login
// node shares, so the pid file is named for the host: an agent on
// login01 is not mistaken for one on login02. The running agent holds
// a lock on its pid file for its whole life, where the filesystem
// supports locks; that, not the pid alone, says it is running.
type Daemon struct {
	// Dir is the state directory.
	Dir string
	// Exe is the agent binary to run.
	Exe string
	// Args are the arguments that run the agent in the foreground.
	Args []string
	// StopTimeout is how long Stop waits after SIGTERM before it
	// sends SIGKILL.
	StopTimeout time.Duration
	// StartCheck is how long Start watches the new agent for an early
	// exit.
	StartCheck time.Duration
}

// LogPath is the agent's log.
func (d *Daemon) LogPath() string { return filepath.Join(d.Dir, "agent.log") }

// hostTag is this host's short name, for the per-host state files.
func hostTag() string {
	h, _ := os.Hostname()
	h = cleanHost(h)
	if h == "" {
		h = "localhost"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// PIDPath is this host's pid file.
func (d *Daemon) PIDPath() string { return filepath.Join(d.Dir, "agent."+hostTag()+".pid") }

// StatusPath is the file where this host's agent says how each server
// it serves is doing.
func (d *Daemon) StatusPath() string { return statusPath(d.Dir) }

// ErrAlreadyRunning means an agent is running on this host already.
var ErrAlreadyRunning = errors.New("an agent is already running on this host")

func readPID(path string) int {
	b, err := os.ReadFile(path) //nolint:gosec // our own state file
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(string(bytes.TrimSpace(b)))
	if err != nil || pid <= 1 {
		return 0
	}
	return pid
}

// tail returns the last n lines of the file at path.
func tail(path string, n int) string {
	b, err := os.ReadFile(path) //nolint:gosec // our own log
	if err != nil {
		return ""
	}
	if len(b) > 64<<10 {
		b = b[len(b)-64<<10:]
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
