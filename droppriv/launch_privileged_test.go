//go:build linux

package droppriv

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// TestStartAsUserDropsToNobody verifies that, running as root, StartAsUser actually launches the
// child as the target user (nobody) -- not as root -- while the parent process stays root.
func TestStartAsUserDropsToNobody(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test requires root privileges")
	}
	target, err := LookupUser(context.Background(), "nobody")
	if err != nil {
		t.Skipf("could not resolve nobody: %v", err)
	}
	uid, err := runIDU(t, "nobody")
	if err != nil {
		t.Fatalf("StartAsUser(nobody): %v", err)
	}
	if uid == "0" {
		t.Fatal("child ran as root, not nobody")
	}
	if uid != strconv.Itoa(int(target.UID)) {
		t.Errorf("child uid = %s, want nobody %d", uid, target.UID)
	}
	// The parent (this process) must remain root -- the elevation is thread-local and restored.
	if os.Geteuid() != 0 {
		t.Errorf("parent euid = %d after launch, want 0 (elevation leaked)", os.Geteuid())
	}
}

// childStatus starts `cat /proc/self/status` via m.StartAsCondor and returns the child's
// status lines keyed by field name ("Uid", "Gid", "Groups", "CapEff", ...).
func childStatus(t *testing.T, m *Manager) map[string]string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "cat", "/proc/self/status")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := m.StartAsCondor(cmd); err != nil {
		t.Fatalf("StartAsCondor: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(out.String(), "\n") {
		if name, value, ok := strings.Cut(line, ":"); ok {
			fields[name] = strings.TrimSpace(value)
		}
	}
	return fields
}

// condorAccount resolves the condor account the privileged StartAsCondor tests launch as.
func condorAccount(t *testing.T) Identity {
	t.Helper()
	info, err := LookupUser(context.Background(), "condor")
	if err != nil {
		t.Skipf("no condor account: %v", err)
	}
	if info.UID == 0 || info.GID == 0 {
		t.Skipf("condor account is %d.%d", info.UID, info.GID)
	}
	return Identity{UID: info.UID, GID: info.GID, Name: info.Username}
}

// assertChildIsCondor checks that every uid and gid the kernel reports for the child --
// real, effective, saved and filesystem -- is the condor account's, that the child has
// no supplementary groups, and that it holds no capabilities.
func assertChildIsCondor(t *testing.T, status map[string]string, condor Identity) {
	t.Helper()
	for _, field := range []struct {
		name string
		want uint32
	}{{"Uid", condor.UID}, {"Gid", condor.GID}} {
		ids := strings.Fields(status[field.name])
		if len(ids) != 4 {
			t.Fatalf("%s line = %q, want four ids", field.name, status[field.name])
		}
		for _, id := range ids {
			if id != strconv.FormatUint(uint64(field.want), 10) {
				t.Errorf("%s: %s, want all %d", field.name, status[field.name], field.want)
				break
			}
		}
	}
	if groups := status["Groups"]; groups != "" {
		t.Errorf("Groups: %q, want none", groups)
	}
	for _, name := range []string{"CapEff", "CapPrm", "CapAmb"} {
		if v, ok := status[name]; !ok || strings.Trim(v, "0") != "" {
			t.Errorf("%s: %q, want 0", name, v)
		}
	}
}

// TestStartAsCondorFromDroppedDaemon runs the way a daemon does: the process has dropped
// its effective ids to condor and keeps root as its real and saved uid. The child must run
// entirely as condor, whether or not the manager it is started through is the one that
// dropped, and the parent's credentials must be unchanged afterwards.
func TestStartAsCondorFromDroppedDaemon(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test requires root privileges")
	}
	condor := condorAccount(t)

	dropper, err := NewManager(Config{Enabled: true, CondorIDs: &condor})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := dropper.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := dropper.Stop(); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
	if os.Geteuid() != int(condor.UID) || os.Getuid() != 0 {
		t.Fatalf("after Start: uid=%d euid=%d, want uid 0 euid %d", os.Getuid(), os.Geteuid(), condor.UID)
	}

	// A manager that is not enabled, as DefaultManager is when the daemon package did
	// the drop, must launch as condor all the same.
	other, err := NewManager(Config{CondorUser: condor.Name})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	for name, m := range map[string]*Manager{"dropping manager": dropper, "other manager": other} {
		t.Run(name, func(t *testing.T) {
			assertChildIsCondor(t, childStatus(t, m), condor)
			if os.Geteuid() != int(condor.UID) || os.Getuid() != 0 {
				t.Errorf("parent after launch: uid=%d euid=%d, want uid 0 euid %d", os.Getuid(), os.Geteuid(), condor.UID)
			}
		})
	}
}

// TestStartAsCondorFromRoot: a process still fully root starts the child as condor too.
func TestStartAsCondorFromRoot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test requires root privileges")
	}
	condor := condorAccount(t)
	m, err := NewManager(Config{CondorIDs: &condor})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	assertChildIsCondor(t, childStatus(t, m), condor)
	if os.Geteuid() != 0 {
		t.Errorf("parent euid = %d after launch, want 0", os.Geteuid())
	}
}

// TestStartAsCondorRefusesRootAccount: when the condor account resolves to root (say it
// does not exist and the process is root), a privileged process does not start the child.
func TestStartAsCondorRefusesRootAccount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test requires root privileges")
	}
	for _, id := range []Identity{{UID: 0, GID: 0}, {UID: 65534, GID: 0}, {UID: 0, GID: 65534}} {
		m := &Manager{defaultIdentity: id}
		cmd := exec.CommandContext(context.Background(), "true")
		if err := m.StartAsCondor(cmd); !errors.Is(err, ErrCondorIsRoot) {
			t.Errorf("condor=%d.%d: err = %v, want ErrCondorIsRoot", id.UID, id.GID, err)
		}
		if cmd.Process != nil {
			_ = cmd.Wait()
			t.Errorf("condor=%d.%d: child was started", id.UID, id.GID)
		}
	}
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Errorf("parent euid=%d egid=%d after refusal, want 0", os.Geteuid(), os.Getegid())
	}
}
