package droppriv

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strconv"
	"testing"
)

// runIDU starts `id -u` as userName via StartAsUser and returns the child's printed uid.
func runIDU(t *testing.T, userName string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "id", "-u")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := StartAsUser(userName, cmd); err != nil {
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out.Bytes())), nil
}

func TestStartAsUserEmptyRunsAsSelf(t *testing.T) {
	uid, err := runIDU(t, "")
	if err != nil {
		t.Fatalf("StartAsUser(\"\"): %v", err)
	}
	if uid != strconv.Itoa(os.Getuid()) {
		t.Errorf("child uid = %s, want self %d", uid, os.Getuid())
	}
}

func TestStartAsUserRejectsPrivilegedNames(t *testing.T) {
	if err := StartAsUser("root", exec.CommandContext(context.Background(), "true")); err == nil {
		t.Error("StartAsUser(\"root\") should be rejected")
	}
	if err := StartAsUser("condor", exec.CommandContext(context.Background(), "true")); err == nil {
		t.Error("StartAsUser(\"condor\") should be rejected")
	}
}

// TestStartAsUserUnprivilegedFallsBackToSelf: when the process can't regain root, a drop request
// is honored best-effort by running the child as the current user (Start still succeeds).
func TestStartAsUserUnprivilegedFallsBackToSelf(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("covered by the privileged test when running as root")
	}
	uid, err := runIDU(t, "nobody")
	if err != nil {
		t.Skipf("could not run child as nobody (user may be absent): %v", err)
	}
	if uid != strconv.Itoa(os.Getuid()) {
		t.Errorf("unprivileged fallback ran child as uid %s, want self %d", uid, os.Getuid())
	}
}

// runIDUAsCondor starts `id -u` via m.StartAsCondor and returns the child's printed uid.
func runIDUAsCondor(t *testing.T, m *Manager) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "id", "-u")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := m.StartAsCondor(cmd); err != nil {
		return "", err
	}
	if err := cmd.Wait(); err != nil {
		return "", err
	}
	return string(bytes.TrimSpace(out.Bytes())), nil
}

// TestStartAsCondorUnprivilegedRunsAsSelf: a process that cannot change users starts the
// child as itself, whatever the condor account resolves to -- including root, which is
// refused only when the process could actually make the child root.
func TestStartAsCondorUnprivilegedRunsAsSelf(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("covered by the privileged tests when running as root")
	}
	for _, id := range []Identity{{UID: 65534, GID: 65534}, {UID: 0, GID: 0}} {
		m := &Manager{defaultIdentity: id, cachedIdentities: map[string]Identity{}}
		uid, err := runIDUAsCondor(t, m)
		if err != nil {
			t.Fatalf("StartAsCondor with condor=%d.%d: %v", id.UID, id.GID, err)
		}
		if uid != strconv.Itoa(os.Getuid()) {
			t.Errorf("condor=%d.%d: child uid = %s, want self %d", id.UID, id.GID, uid, os.Getuid())
		}
	}
}
