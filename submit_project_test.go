package htcondor

import (
	"context"
	"errors"
	"testing"

	"github.com/htcondor/golang-htcondor/internal/testnet"
)

func TestSubmitProjectStampsEveryJob(t *testing.T) {
	for _, raw := range []string{
		"executable = /bin/true\nqueue 3\n",
		"executable = /bin/true\n+ProjectName = \"lab\"\nqueue 3\n",
		"executable = /bin/true\nproject_name = LAB\nqueue 3\n",
		"executable = /bin/true\nuse_oauth_services = box\nqueue 3\n",
	} {
		result := submitProcAds(t, raw)
		if err := stampSubmitProject(WithSubmitProject(context.Background(), "Lab"), result); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if len(result.ProcAds) != 3 {
			t.Fatalf("%q: %d procs, want 3", raw, len(result.ProcAds))
		}
		for i, ad := range result.ProcAds {
			if got, _ := ad.EvaluateAttrString(attrProjectName); got != "Lab" {
				t.Errorf("%q: proc %d: ProjectName = %q, want Lab", raw, i, got)
			}
		}
	}
}

func TestSubmitProjectRefusesJobsOutsideIt(t *testing.T) {
	for _, raw := range []string{
		"executable = /bin/true\n+ProjectName = \"other\"\nqueue\n",
		"executable = /bin/true\nMY.ProjectName = \"other\"\nqueue\n",
		"executable = /bin/true\nproject_name = other\nqueue\n",
		"executable = /bin/true\np = other\n+ProjectName = \"$(p)\"\nqueue\n",
		"executable = /bin/true\n+ProjectName = \"$(p)\"\nqueue p in (lab other)\n",
		"executable = /bin/true\n+ProjectName = undefined\nqueue\n",
		"executable = /bin/true\nuniverse = scheduler\nqueue\n",
		"executable = /bin/true\nuniverse = local\nqueue\n",
		"executable = /bin/true\nuse_oauth_services = htcondor_ap\nqueue\n",
		"executable = /bin/true\nuse_oauth_services = box, HTCondor_AP\nqueue\n",
		"executable = /bin/true\na = htcondor\nuse_oauth_services = $(a)_ap\nqueue\n",
		"executable = /bin/true\nuse_oauth_services = $(s)\nqueue s in (box htcondor_ap)\n",
		"executable = /bin/true\n+OAuthServicesNeeded = \"htcondor*ap\"\nqueue\n",
		"executable = /bin/true\n+OAuthServicesNeeded = strcat(\"htcondor\", \"_ap\")\nqueue\n",
		"executable = /bin/true\n+OAuthServicesNeeded = undefined\nqueue\n",
	} {
		result := submitProcAds(t, raw)
		err := stampSubmitProject(WithSubmitProject(context.Background(), "lab"), result)
		if !errors.Is(err, ErrOutsideProject) {
			t.Errorf("%q: err = %v, want ErrOutsideProject", raw, err)
		}
	}
}

func TestSubmitWithoutAProjectLimitIsUnchanged(t *testing.T) {
	result := submitProcAds(t, "executable = /bin/true\nuniverse = scheduler\n+ProjectName = \"other\"\nqueue\n")
	if err := stampSubmitProject(WithSubmitProject(context.Background(), ""), result); err != nil {
		t.Fatal(err)
	}
	if got, _ := result.ProcAds[0].EvaluateAttrString(attrProjectName); got != "other" {
		t.Errorf("ProjectName = %q, want other", got)
	}
}

func TestEditsUnderAProjectLimitKeepTheProject(t *testing.T) {
	s := NewSchedd("ap", testnet.HangUpAddr(t))
	ctx := WithSubmitProject(context.Background(), "lab")
	attrs := map[string]string{"projectname": `"other"`}
	if _, err := s.EditJobs(ctx, "true", attrs, &EditJobOptions{Force: true}); !errors.Is(err, ErrOutsideProject) {
		t.Errorf("EditJobs: err = %v, want ErrOutsideProject", err)
	}
	if err := s.EditJob(ctx, 1, 0, attrs, nil); !errors.Is(err, ErrOutsideProject) {
		t.Errorf("EditJob: err = %v, want ErrOutsideProject", err)
	}
	if err := checkEditProject(ctx, map[string]string{"oauthservicesneeded": `"htcondor_ap"`}); !errors.Is(err, ErrOutsideProject) {
		t.Errorf("an edit of the OAuth services: err = %v, want ErrOutsideProject", err)
	}
	if err := checkEditProject(ctx, map[string]string{"RequestMemory": "1"}); err != nil {
		t.Errorf("an unrelated edit was refused: %v", err)
	}
	if err := checkEditProject(context.Background(), attrs); err != nil {
		t.Errorf("an edit with no limit was refused: %v", err)
	}
}
