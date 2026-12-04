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

//go:build !unix

package agent

import (
	"errors"
	"io"
)

var errNoDaemon = errors.New("running the agent in the background needs a Unix system; run it in the foreground with the run command")

// PIDLock is a running agent's hold on its pid file.
type PIDLock struct{}

// Lock is a no-op where there is no background agent.
func (d *Daemon) Lock() (*PIDLock, error) { return &PIDLock{}, nil }

// Release is a no-op.
func (l *PIDLock) Release() {}

// Running reports no background agent.
func (d *Daemon) Running() (int, bool) { return 0, false }

// Start is not supported here.
func (d *Daemon) Start(bool, []string, io.Writer) error { return errNoDaemon }

// Stop is not supported here.
func (d *Daemon) Stop(io.Writer) error { return errNoDaemon }

// execSelf cannot replace the process here; the agent exits and is
// started again with its new build.
func execSelf(string, []string, []string) error {
	return errors.New("restarting in place needs a Unix system; start the agent again")
}
