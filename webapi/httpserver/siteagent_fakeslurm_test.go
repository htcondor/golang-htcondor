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

package httpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeSlurm is a batch system for the agent that runs each job's
// script on this machine, in the background, in the job's directory,
// and answers squeue, sacct and sstat from what the scripts did. A
// minute of walltime lasts minute, so a job can run out of time in a
// test.
type fakeSlurm struct {
	t      *testing.T
	minute time.Duration

	mu    sync.Mutex
	next  int
	jobs  map[string]*fakeBatchJob
	calls []string
	// sbatches are the arguments of every sbatch that queued a job.
	sbatches [][]string
}

type fakeBatchJob struct {
	id     string
	cmd    *exec.Cmd
	state  string // RUNNING, COMPLETED, FAILED, TIMEOUT, CANCELLED
	held   bool
	code   int
	signal int
	start  time.Time
	end    time.Time
	done   chan struct{}
	// why is what ended it, when not the script itself.
	why string
}

func newFakeSlurm(t *testing.T) *fakeSlurm {
	f := &fakeSlurm{t: t, minute: time.Second, next: 1000, jobs: map[string]*fakeBatchJob{}}
	t.Cleanup(f.killAll)
	return f
}

var fakeSlurmCommands = []string{"sbatch", "squeue", "sacct", "sstat", "scancel", "scontrol", "sinfo"}

func (f *fakeSlurm) LookPath(name string) (string, error) {
	if slices.Contains(fakeSlurmCommands, name) {
		return "/fake/bin/" + name, nil
	}
	return "", errors.New(name + ": not found")
}

func (f *fakeSlurm) Run(_ context.Context, path string, args ...string) ([]byte, []byte, error) {
	name := filepath.Base(path)
	f.mu.Lock()
	f.calls = append(f.calls, name)
	f.mu.Unlock()
	switch name {
	case "sbatch":
		return f.sbatch(args)
	case "squeue":
		return f.squeue(args), nil, nil
	case "sacct":
		return f.sacct(args), nil, nil
	case "sstat":
		return f.sstat(args), nil, nil
	case "scancel":
		return f.scancel(args)
	case "scontrol":
		return f.scontrol(args)
	case "sinfo":
		return []byte("normal*|up|2-00:00:00|4|64|256000|(null)\n"), nil, nil
	}
	return nil, []byte(name + ": not supported by the fake"), errors.New("exit status 1")
}

// sbatchArgs are the arguments of every sbatch that queued a job.
func (f *fakeSlurm) sbatchArgs() [][]string { //nolint:unused // read by the integration-tagged annex test
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.sbatches...)
}

func (f *fakeSlurm) callsOf(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

func (f *fakeSlurm) job(id string) *fakeBatchJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id]
}

func (f *fakeSlurm) state(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.jobs[id]; j != nil {
		return j.state
	}
	return ""
}

func option(args []string, name string) string {
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v
		}
	}
	return ""
}

func (f *fakeSlurm) sbatch(args []string) ([]byte, []byte, error) {
	if len(args) == 0 || !slices.Contains(args, "--parsable") {
		return nil, []byte("sbatch: the fake wants --parsable"), errors.New("exit status 1")
	}
	if p := option(args, "--partition"); p == "nosuch" {
		return nil, []byte("sbatch: error: invalid partition specified: nosuch\n"), errors.New("exit status 1")
	}
	script := args[len(args)-1]
	dir := option(args, "--chdir")
	out, err := os.Create(option(args, "--output"))
	if err != nil {
		return nil, []byte(err.Error()), err
	}
	errf, err := os.Create(option(args, "--error"))
	if err != nil {
		_ = out.Close()
		return nil, []byte(err.Error()), err
	}
	// As slurmd does, the job runs a COPY of the script from a spool
	// directory, in the --chdir directory: a script that finds its
	// files through "$0" finds the spool, as it would under Slurm.
	if !filepath.IsAbs(script) {
		script = filepath.Join(dir, script)
	}
	body, err := os.ReadFile(script) //nolint:gosec // the test's own job script
	if err != nil {
		_ = out.Close()
		_ = errf.Close()
		return nil, []byte(err.Error()), err
	}
	spooled := filepath.Join(f.t.TempDir(), "slurm_script")
	if err := os.WriteFile(spooled, body, 0o700); err != nil { //nolint:gosec // a script, as slurmd writes it
		_ = out.Close()
		_ = errf.Close()
		return nil, []byte(err.Error()), err
	}
	// The job outlives the sbatch call; killAll ends what is left.
	cmd := exec.CommandContext(context.Background(), "/bin/sh", spooled) //nolint:gosec // the test's own job script
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, out, errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		_ = errf.Close()
		return nil, []byte(err.Error()), err
	}
	f.mu.Lock()
	f.sbatches = append(f.sbatches, append([]string(nil), args...))
	f.next++
	id := strconv.Itoa(f.next)
	j := &fakeBatchJob{id: id, cmd: cmd, state: "RUNNING", start: time.Now(), done: make(chan struct{})}
	f.jobs[id] = j
	f.mu.Unlock()

	if limit, err := strconv.Atoi(option(args, "--time")); err == nil && limit > 0 {
		go func() {
			select {
			case <-j.done:
			case <-time.After(time.Duration(limit) * f.minute):
				f.kill(j, "TIMEOUT")
			}
		}()
	}
	go func() {
		werr := cmd.Wait()
		_ = out.Close()
		_ = errf.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		j.end = time.Now()
		if j.why != "" {
			j.state, j.signal = j.why, int(syscall.SIGKILL)
		} else {
			var ee *exec.ExitError
			switch {
			case werr == nil:
				j.state = "COMPLETED"
			case errors.As(werr, &ee):
				j.state, j.code = "FAILED", ee.ExitCode()
			default:
				j.state = "FAILED"
			}
		}
		close(j.done)
	}()
	return []byte(id + "\n"), nil, nil
}

// kill ends a running job's processes and records why.
func (f *fakeSlurm) kill(j *fakeBatchJob, why string) {
	f.mu.Lock()
	if j.state != "RUNNING" {
		f.mu.Unlock()
		return
	}
	j.why = why
	f.mu.Unlock()
	_ = syscall.Kill(-j.cmd.Process.Pid, syscall.SIGKILL)
	<-j.done
}

func (f *fakeSlurm) killAll() {
	f.mu.Lock()
	var running []*fakeBatchJob
	for _, j := range f.jobs {
		if j.state == "RUNNING" {
			running = append(running, j)
		}
	}
	f.mu.Unlock()
	for _, j := range running {
		f.kill(j, "CANCELLED")
	}
}

func jobsArg(args []string) []string {
	v := option(args, "--jobs")
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

func (f *fakeSlurm) squeue(args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, id := range jobsArg(args) {
		j := f.jobs[id]
		if j == nil || j.state != "RUNNING" {
			continue
		}
		if j.held {
			fmt.Fprintf(&b, "%s|PENDING|JobHeldUser|\n", id)
			continue
		}
		fmt.Fprintf(&b, "%s|RUNNING|None|fake-node-1\n", id)
	}
	return []byte(b.String())
}

func slurmClock(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
}

func (f *fakeSlurm) sacct(args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, id := range jobsArg(args) {
		j := f.jobs[id]
		if j == nil {
			continue
		}
		end := j.end
		if j.state == "RUNNING" {
			end = time.Now()
		}
		state := j.state
		if state == "CANCELLED" {
			state = "CANCELLED by 1000"
		}
		elapsed := slurmClock(end.Sub(j.start))
		fmt.Fprintf(&b, "%s|%s|%d:%d|%s|00:00:01.250|00:00:00.500||1|1000M|fake-node-1\n",
			id, state, j.code, j.signal, elapsed)
		fmt.Fprintf(&b, "%s.batch|%s|%d:%d|%s|00:00:01.250|00:00:00.500|52428800|1||fake-node-1\n",
			id, state, j.code, j.signal, elapsed)
	}
	return []byte(b.String())
}

func (f *fakeSlurm) sstat(args []string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, id := range jobsArg(args) {
		if j := f.jobs[id]; j != nil && j.state == "RUNNING" {
			fmt.Fprintf(&b, "%s.batch|20971520\n", id)
		}
	}
	return []byte(b.String())
}

func (f *fakeSlurm) scancel(ids []string) ([]byte, []byte, error) {
	var missing []string
	for _, id := range ids {
		j := f.job(id)
		if j == nil {
			missing = append(missing, "scancel: error: Kill job error on job id "+id+": Invalid job id specified")
			continue
		}
		f.kill(j, "CANCELLED")
	}
	if len(missing) > 0 {
		return nil, []byte(strings.Join(missing, "\n")), errors.New("exit status 1")
	}
	return nil, nil, nil
}

func (f *fakeSlurm) scontrol(args []string) ([]byte, []byte, error) {
	if len(args) != 2 || (args[0] != "hold" && args[0] != "release") {
		return nil, []byte("scontrol: the fake does only hold and release"), errors.New("exit status 1")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range strings.Split(args[1], ",") {
		if j := f.jobs[id]; j != nil {
			j.held = args[0] == "hold"
		}
	}
	return nil, nil, nil
}
