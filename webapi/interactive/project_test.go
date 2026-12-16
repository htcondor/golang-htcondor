package interactive

import (
	"context"
	"strings"
	"testing"

	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A caller limited to a project sees and uses only its sessions in that
// project. Another session of the same user reads as one that does not
// exist, and goes on living.
func TestSessionsOfAProjectLimitedCaller(t *testing.T) {
	schedd := newFakeSchedd()
	mgr, shell := testManager(t, schedd, Options{})
	inLab := mustCreate(t, mgr, schedd, alice, "lab-work")
	other := mustCreate(t, mgr, schedd, alice, "other-work")
	none := mustCreate(t, mgr, schedd, alice, "no-project")
	inLab.project, other.project = "Lab", "other"
	for _, j := range []*fakeJob{inLab, other, none} {
		schedd.setStatus(j, jobStatusRunning)
	}
	free := context.Background()
	lab := ownerscope.WithProject(free, "lab")

	infos, err := mgr.List(lab, alice)
	if err != nil || len(infos) != 1 || infos[0].Name != "lab-work" {
		t.Errorf("List = %+v, %v; want only lab-work", infos, err)
	}
	if infos, err = mgr.List(free, alice); err != nil || len(infos) != 3 {
		t.Errorf("List with no limit = %+v, %v; want all three", infos, err)
	}
	if _, err := mgr.Exec(lab, alice, "lab-work", ExecRequest{Command: "true"}); err != nil {
		t.Errorf("Exec in the project's session: %v", err)
	}

	for _, name := range []string{"other-work", "no-project"} {
		ran := len(shell.ran())
		if _, err := mgr.Exec(lab, alice, name, ExecRequest{Command: "true"}); err == nil || !strings.Contains(err.Error(), "no interactive session named") {
			t.Errorf("Exec in %s: err = %v", name, err)
		}
		if _, err := mgr.Stop(lab, alice, name); err == nil || !strings.Contains(err.Error(), "no interactive session named") {
			t.Errorf("Stop of %s: err = %v", name, err)
		}
		if got, err := mgr.Find(lab, alice, name); err != nil || got != nil {
			t.Errorf("Find(%s) = %+v, %v", name, got, err)
		}
		if len(shell.ran()) != ran {
			t.Errorf("a command ran in %s", name)
		}
		if mgr.sessionFor(alice.Owner, name) == nil {
			t.Errorf("%s was forgotten, so nothing renews its lease", name)
		}
		_, err := mgr.Create(lab, alice, CreateSpec{Name: name})
		if err == nil || !strings.Contains(err.Error(), "outside project lab") {
			t.Errorf("Create over %s: err = %v", name, err)
		} else if strings.Contains(err.Error(), "job 1") {
			t.Errorf("Create over %s names the other job: %v", name, err)
		}
	}
	if removed := schedd.removedJobs(); len(removed) != 0 {
		t.Errorf("removed %v", removed)
	}
	if _, err := mgr.Stop(lab, alice, "lab-work"); err != nil {
		t.Errorf("Stop of the project's session: %v", err)
	}
}
