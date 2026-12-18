package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

func historyAd(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	ad, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return ad
}

func TestLeftQueueMessageSaysWhereTheOutputWent(t *testing.T) {
	for _, tc := range []struct {
		name, ad string
		want     []string
		not      []string
	}{
		{
			name: "submitted from a shell",
			ad:   `[JobStatus = 4; Iwd = "/home/alice/run1"]`,
			want: []string{"Job 12.0 finished and left the queue", "not spooled", "/home/alice/run1 on the access point"},
			not:  []string{"get_job_output"},
		},
		{
			name: "submitted from a shell, no Iwd",
			ad:   `[JobStatus = 4]`,
			want: []string{"its working directory on the access point"},
		},
		{
			name: "spooled",
			ad:   `[JobStatus = 4; Iwd = "/var/lib/condor/spool/12/0/cluster12.proc0.subproc0"; SUBMIT_Iwd = "/home/alice"]`,
			want: []string{"It was spooled", "10 days", "leave_in_queue"},
			not:  []string{"/home/alice", "/var/lib/condor/spool"},
		},
		{
			name: "removed",
			ad:   `[JobStatus = 3; SUBMIT_Iwd = "/home/alice"]`,
			want: []string{"was removed and has left the queue"},
		},
		{
			name: "a DAG node",
			ad:   `[JobStatus = 4; DAGManJobId = 7; Iwd = "/var/lib/condor/spool/7/0/cluster7.proc0.subproc0"]`,
			want: []string{"node of the DAGMan workflow 7", `get_job_output with job_id="7.0"`},
			not:  []string{"not spooled", "/var/lib/condor/spool"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := leftQueueMessage("12.0", historyAd(t, tc.ad))
			for _, w := range tc.want {
				if !strings.Contains(msg, w) {
					t.Errorf("message lacks %q:\n%s", w, msg)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(msg, n) {
					t.Errorf("message has %q:\n%s", n, msg)
				}
			}
		})
	}
}

func TestNotRunYetMessage(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status, universe int64
		want             string
	}{
		{"idle", 1, 5, "has not started yet"},
		{"running", 2, 5, "tail_job_output"},
		{"running DAGMan manager", 2, 7, ""},
		{"completed", 4, 5, ""},
		{"held", 5, 5, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := notRunYetMessage("3.0", tc.status, tc.universe)
			if tc.want == "" {
				if msg != "" {
					t.Errorf("want no message, got %q", msg)
				}
				return
			}
			if !strings.Contains(msg, tc.want) {
				t.Errorf("message %q lacks %q", msg, tc.want)
			}
		})
	}
}

// An agent reads the description before it calls the tool, so that is
// where it has to learn that the job must still be in the queue.
func TestOutputToolsSayTheJobMustBeInTheQueue(t *testing.T) {
	s := uploadURLServer(t)
	want := map[string]bool{"get_job_stdout": false, "get_job_stderr": false,
		"get_job_output": false, "create_output_download_url": false}
	for _, tool := range s.toolsFor(context.Background()) {
		if _, ok := want[tool.Name]; !ok {
			continue
		}
		want[tool.Name] = true
		for _, phrase := range []string{"while the job is in the queue", "spooled", "condor_submit", "DAG"} {
			if !strings.Contains(tool.Description, phrase) {
				t.Errorf("%s description lacks %q", tool.Name, phrase)
			}
		}
	}
	for name, seen := range want {
		if !seen {
			t.Errorf("%s is not in the tool catalogue", name)
		}
	}
}
