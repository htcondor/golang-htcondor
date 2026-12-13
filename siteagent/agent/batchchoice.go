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

// The batch system chosen at enrollment. enroll --batch-system, or the
// person's answer when enroll finds none, is kept in the state
// directory, so the agent enroll starts in the background, keepalive's
// and a self-updated build all send jobs to the same place without
// being told again. --batch-system on run or start overrides it for
// that agent; enroll --batch-system auto forgets it.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// batchChoiceFile holds the chosen batch system, in the state directory.
const batchChoiceFile = "batch-system"

// batchAuto on the command line is no choice: find the batch system.
const batchAuto = "auto"

// batchChoices are what --batch-system takes.
var batchChoices = []string{siteagent.BatchSystemSlurm, siteagent.BatchSystemHTCondor, siteagent.BatchSystemLocal,
	siteagent.BatchSystemKubernetes, batchAuto}

// loadBatchChoice is the batch system chosen at enrollment; "" when
// none was, or the file says something the agent does not know.
func loadBatchChoice(stateDir string) string {
	raw, err := os.ReadFile(filepath.Join(stateDir, batchChoiceFile)) //nolint:gosec // the agent's own state directory
	if err != nil {
		return ""
	}
	v := strings.TrimSpace(string(raw))
	if v == batchAuto || !slices.Contains(batchChoices, v) {
		return ""
	}
	return v
}

// saveBatchChoice keeps choice; "" or auto forgets the one kept.
func saveBatchChoice(stateDir, choice string) error {
	path := filepath.Join(stateDir, batchChoiceFile)
	if choice == "" || choice == batchAuto {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(choice+"\n"), 0o600)
}

// noBatchSystemText explains, before the question, what running jobs
// directly means.
const noBatchSystemText = `
No batch system was found on this host: none of sbatch, condor_submit,
qsub or bsub is on your PATH.

If this machine is yours to use, the agent can run jobs on it directly:
each job, an annex's glidein included, runs here as you, as a process of
its own, when the host has the cores, memory and GPUs it asks for.

If the cluster does have a batch system, its commands are not on your
PATH. Answer no, make them available (module load slurm, or
--slurm-bin-dir DIR), and enroll again.

`

// noBatchSystemNote is said instead when there is no one to ask.
const noBatchSystemNote = `
No batch system was found on this host, so the agent cannot run jobs
here yet. If this machine is yours to run jobs on directly, enroll with
--batch-system local; if the cluster has a batch system, make its
commands available and enroll again.

`

// terminalAsk asks yes-or-no questions on the controlling terminal,
// which is there even when stdin is a pipe (curl ... | sh). It returns
// nil when there is no terminal to ask on.
func terminalAsk() func(question string) (bool, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	_ = tty.Close()
	return func(question string) (bool, error) {
		tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
		if err != nil {
			return false, err
		}
		defer func() { _ = tty.Close() }()
		return askYesNo(tty, tty, question)
	}
}

// askYesNo writes question to out and reads the answer from in: yes or
// y is yes; anything else, an empty line included, is no.
func askYesNo(in io.Reader, out io.Writer, question string) (bool, error) {
	if _, err := fmt.Fprint(out, question); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}
