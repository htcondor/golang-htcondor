//go:build linux

package droppriv

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/config"
)

// statusInclude is a configuration line whose command reports the credentials
// it ran with, as STATUS_<field> parameters copied from /proc/self/status.
const statusInclude = `include command : awk -F: '/^(Uid|Gid|Groups|CapEff|CapPrm|CapAmb):/ { print "STATUS_" $1 " = " $2 }' /proc/self/status` + "\n"

// includeCommandStatus reads statusInclude and returns the command's status
// fields keyed by name, as childStatus does.
func includeCommandStatus(t *testing.T) map[string]string {
	t.Helper()
	cfg, err := config.NewFromReader(strings.NewReader(statusInclude))
	if err != nil {
		t.Fatalf("reading the include command: %v", err)
	}
	status := map[string]string{}
	for _, name := range []string{"Uid", "Gid", "Groups", "CapEff", "CapPrm", "CapAmb"} {
		v, ok := cfg.Get("STATUS_" + name)
		if !ok && name != "Groups" {
			t.Fatalf("the include command reported no %s line", name)
		}
		status[name] = strings.TrimSpace(v)
	}
	return status
}

// TestIncludeCommandAfterDropRunsAsCondor reads configuration the way a daemon
// does on reconfig: after the drop, with root still its real and saved uid. The
// include command must run entirely as condor. Before the drop, and after Stop,
// the process is fully root and the command runs as root, as condor_config_val
// run by root does.
func TestIncludeCommandAfterDropRunsAsCondor(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("test requires root privileges")
	}
	condor := condorAccount(t)

	assertRoot := func(t *testing.T, status map[string]string) {
		t.Helper()
		if ids := strings.Fields(status["Uid"]); len(ids) != 4 || strings.Join(ids, " ") != "0 0 0 0" {
			t.Errorf("Uid: %q, want all 0", status["Uid"])
		}
	}
	t.Run("before the drop", func(t *testing.T) {
		assertRoot(t, includeCommandStatus(t))
	})

	dropper, err := NewManager(Config{Enabled: true, CondorIDs: &condor})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := dropper.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			if err := dropper.Stop(); err != nil {
				t.Errorf("Stop: %v", err)
			}
		}
	})
	if os.Geteuid() != int(condor.UID) || os.Getuid() != 0 {
		t.Fatalf("after Start: uid=%d euid=%d, want uid 0 euid %d", os.Getuid(), os.Geteuid(), condor.UID)
	}

	t.Run("after the drop", func(t *testing.T) {
		assertChildIsCondor(t, includeCommandStatus(t), condor)
		if os.Geteuid() != int(condor.UID) || os.Getuid() != 0 {
			t.Errorf("parent after the include: uid=%d euid=%d, want uid 0 euid %d", os.Getuid(), os.Geteuid(), condor.UID)
		}
	})

	t.Run("after the drop with no starter", func(t *testing.T) {
		config.SetCommandStarter(nil)
		defer config.SetCommandStarter(dropper.StartAsCondor)
		_, err := config.NewFromReader(strings.NewReader(statusInclude))
		if !errors.Is(err, config.ErrCommandNeedsStarter) {
			t.Errorf("reading the include command: %v, want ErrCommandNeedsStarter", err)
		}
	})

	if err := dropper.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped = true
	t.Run("after Stop", func(t *testing.T) {
		assertRoot(t, includeCommandStatus(t))
	})
}
