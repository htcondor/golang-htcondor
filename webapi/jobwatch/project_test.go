package jobwatch

import (
	"context"
	"testing"

	"github.com/PelicanPlatform/classad/classad"

	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
)

// A watch registered by a caller limited to a project follows only that
// project's jobs, after a restart too, and such a caller sees and cancels
// only those watches.
func TestProjectLimitedWatch(t *testing.T) {
	s := testStore(t)
	free := context.Background()
	lab := ownerscope.WithProject(free, "lab")
	reg := func(ctx context.Context) *Watch {
		t.Helper()
		w, err := New("alice", "test", "ClusterId == 42 || true", EventDone, "", ModeAny)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Register(ctx, w, 0)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	open, limited := reg(free), reg(lab)
	if open.ID == limited.ID {
		t.Fatal("a limited caller was handed an unlimited watch")
	}
	if again := reg(lab); again.ID != limited.ID {
		t.Error("the same limited watch was registered twice")
	}

	ad := func(project string) *classad.ClassAd {
		a := classad.New()
		a.InsertAttr("ClusterId", 42)
		a.InsertAttr("ProcId", 0)
		a.InsertAttr("JobStatus", 4)
		a.InsertAttr("JobStartDate", 100)
		a.InsertAttr("CompletionDate", 200)
		a.InsertAttr("ExitCode", 0)
		if project != "" {
			a.InsertAttrString("ProjectName", project)
		}
		return a
	}
	live, err := NewStore(s.db).Live(free)
	if err != nil || len(live) != 2 {
		t.Fatalf("Live = %d, %v", len(live), err)
	}
	for _, w := range live {
		for project, want := range map[string]bool{"Lab": true, "other": w.ID == open.ID, "": w.ID == open.ID} {
			if got := w.Evaluate(Snapshot{History: []*classad.ClassAd{ad(project)}}).Selected == 1; got != want {
				t.Errorf("watch limited to %q selects a job in %q: %v, want %v", w.Project, project, got, want)
			}
		}
	}

	seen, err := s.ForOwner(lab, "alice", nil)
	if err != nil || len(seen) != 1 || seen[0].ID != limited.ID {
		t.Errorf("a limited caller sees %d watches, %v", len(seen), err)
	}
	if all, err := s.ForOwner(free, "alice", nil); err != nil || len(all) != 2 {
		t.Errorf("an unlimited caller sees %d watches, %v", len(all), err)
	}
	if ok, err := s.Cancel(lab, "alice", open.ID); err != nil || ok {
		t.Errorf("a limited caller cancelled another watch: %v, %v", ok, err)
	}
	if ok, err := s.Cancel(lab, "alice", limited.ID); err != nil || !ok {
		t.Errorf("a limited caller could not cancel its own: %v, %v", ok, err)
	}
}
