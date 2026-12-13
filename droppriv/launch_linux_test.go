//go:build linux

package droppriv

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
)

// A child started as condor must not carry capabilities, so a cmd that asks for ambient
// ones is refused rather than started.
func TestStartAsCondorRefusesAmbientCaps(t *testing.T) {
	m := &Manager{defaultIdentity: Identity{UID: 65534, GID: 65534}}
	cmd := exec.CommandContext(context.Background(), "true")
	cmd.SysProcAttr = &syscall.SysProcAttr{AmbientCaps: []uintptr{0}}
	if err := m.StartAsCondor(cmd); err == nil {
		t.Error("StartAsCondor accepted a cmd with ambient capabilities")
	}
	if cmd.Process != nil {
		_ = cmd.Wait()
		t.Error("StartAsCondor started a cmd with ambient capabilities")
	}
}
