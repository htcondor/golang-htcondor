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

// A real Slurm for tests: slurmctld and slurmd under the test's
// directory, as the test's own user, carried over from htgoose's
// harness. Tests that use it run only when SITE_AGENT_REQUIRE_SLURM is set,
// as CI's "Site agent (real Slurm)" job sets it in its own container, and
// skip everywhere else, Slurm installed or not (see freePort). With it
// set, a host without Slurm fails rather than skips, so a skip cannot pass
// for a success.
//
// What it leaves out, on purpose:
//
//   - slurmdbd: AccountingStorageType=accounting_storage/none, so sacct
//     answers "accounting storage is disabled", as at a site that keeps
//     no accounting. The agent must judge jobs' ends without it.
//   - munge: AuthType=auth/none, which lets an unprivileged user run
//     the pair.
//   - cgroups: proctrack/linuxproc and task/none. slurmd 23.x loads a
//     cgroup plugin even so; cgroup/v1 with a mount point under the
//     test directory satisfies it without touching /sys/fs/cgroup.
//
// Known to work with Slurm 22.05 (Debian bookworm). Slurm 23.11.4
// (Ubuntu 24.04) starts, but leaves every job pending with reason
// InvalidAccount when there is no accounting storage.

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// requireSlurmEnv opts in to the real-Slurm tests, and turns a missing
// Slurm into a failure.
const requireSlurmEnv = "SITE_AGENT_REQUIRE_SLURM"

// miniSlurm is one Slurm cluster under a test directory.
type miniSlurm struct {
	Name     string
	Dir      string
	ConfPath string
	NodeName string

	ctld, d *exec.Cmd
	mu      sync.Mutex
	output  bytes.Buffer
}

func (ms *miniSlurm) Write(p []byte) (int, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.output.Write(p)
}

// Output is what the daemons wrote, for failure messages.
func (ms *miniSlurm) Output() string {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	out := ms.output.String()
	for _, f := range []string{"slurmctld.log", "slurmd.log"} {
		if b, err := os.ReadFile(filepath.Join(ms.Dir, "log", f)); err == nil { //nolint:gosec // the test's own log
			out += "\n--- " + f + "\n" + string(b)
		}
	}
	return out
}

// freePort picks a port for slurm.conf. The Slurm daemons bind the ports
// named there themselves, and Slurm cannot use port 0 or a socket handed
// to it, so this port is released before slurmctld or slurmd binds it.
// That is why these tests run only in CI's real-Slurm job, in its own
// container network.
func freePort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("picking a port: %v", err)
	}
	defer func() { _ = ln.Close() }()
	return ln.Addr().(*net.TCPAddr).Port
}

// startMiniSlurm starts slurmctld and slurmd with one node of cpus and
// memoryMB, and points SLURM_CONF at them for the rest of the test. It
// skips unless SITE_AGENT_REQUIRE_SLURM is set.
func startMiniSlurm(t *testing.T, name string, cpus, memoryMB int) *miniSlurm {
	t.Helper()
	if os.Getenv(requireSlurmEnv) == "" {
		t.Skipf("runs only with %s=1, as in CI's real-Slurm container: the Slurm daemons bind the ports slurm.conf names (see freePort)", requireSlurmEnv)
	}
	for _, bin := range []string{"slurmctld", "slurmd", "sbatch", "squeue", "scontrol", "scancel", "sacct"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is not on PATH, and %s is set, which requires Slurm", bin, requireSlurmEnv)
		}
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	// slurmctld runs only on the host SlurmctldHost names.
	host, _, _ = strings.Cut(host, ".")

	dir := filepath.Join(t.TempDir(), "slurm-"+name)
	for _, sub := range []string{"state", "log", "spool", "run", "cgroup"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil { //nolint:gosec // daemons read these
			t.Fatal(err)
		}
	}
	ctldPort, dPort := freePort(t), freePort(t)
	node := "minislurm-" + name
	conf := fmt.Sprintf(`# A test cluster: see minislurm_test.go.
ClusterName=%[1]s
SlurmctldHost=%[2]s(127.0.0.1)
SlurmctldPort=%[3]d
SlurmdPort=%[4]d
AuthType=auth/none
CredType=cred/none
StateSaveLocation=%[5]s/state
SlurmctldPidFile=%[5]s/run/slurmctld.pid
SlurmdPidFile=%[5]s/run/slurmd.pid
SlurmctldLogFile=%[5]s/log/slurmctld.log
SlurmdLogFile=%[5]s/log/slurmd.log
SlurmdSpoolDir=%[5]s/spool
SlurmUser=%[6]s
SlurmdUser=%[6]s
ProctrackType=proctrack/linuxproc
TaskPlugin=task/none
SchedulerType=sched/backfill
SelectType=select/cons_tres
SelectTypeParameters=CR_CPU_Memory
SwitchType=switch/none
MpiDefault=none
JobAcctGatherType=jobacct_gather/none
AccountingStorageType=accounting_storage/none
PriorityType=priority/basic
MinJobAge=3600
SlurmdParameters=config_overrides
ReturnToService=2
NodeName=%[7]s NodeAddr=127.0.0.1 Port=%[4]d CPUs=%[8]d RealMemory=%[9]d State=UNKNOWN
PartitionName=debug Nodes=%[7]s Default=YES MaxTime=INFINITE State=UP
`, name, host, ctldPort, dPort, dir, u.Username, node, cpus, memoryMB)
	confPath := filepath.Join(dir, "slurm.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil { //nolint:gosec // daemons read it
		t.Fatal(err)
	}
	cg := fmt.Sprintf("CgroupPlugin=cgroup/v1\nCgroupMountpoint=%s/cgroup\n", dir)
	if err := os.WriteFile(filepath.Join(dir, "cgroup.conf"), []byte(cg), 0o644); err != nil { //nolint:gosec // daemons read it
		t.Fatal(err)
	}
	t.Setenv("SLURM_CONF", confPath)

	ms := &miniSlurm{Name: name, Dir: dir, ConfPath: confPath, NodeName: node}
	t.Cleanup(ms.stop)
	start := func(args ...string) *exec.Cmd {
		cmd := exec.Command(args[0], args[1:]...) //nolint:gosec,noctx // the daemons outlive no test; stop() ends them
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Stdout, cmd.Stderr = io.Writer(ms), io.Writer(ms)
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting %s: %v", args[0], err)
		}
		return cmd
	}
	// -D: in the foreground; -c: no saved state; -i: ignore what state
	// cannot be read.
	ms.ctld = start("slurmctld", "-D", "-c", "-i", "-f", confPath)
	ms.d = start("slurmd", "-D", "-N", node, "-f", confPath)

	deadline := time.Now().Add(60 * time.Second)
	for {
		out, _ := exec.Command("scontrol", "show", "node", node).CombinedOutput() //nolint:gosec,noctx // the test's node; bounded by Slurm's own timeout
		if bytes.Contains(out, []byte("State=IDLE")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the node never became IDLE:\n%s\n%s", out, ms.Output())
		}
		time.Sleep(500 * time.Millisecond)
	}
	return ms
}

func (ms *miniSlurm) stop() {
	cmds := []*exec.Cmd{ms.d, ms.ctld}
	for _, cmd := range cmds {
		if cmd != nil && cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
	}
	for _, cmd := range cmds {
		if cmd == nil || cmd.Process == nil {
			continue
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
		}
	}
}
