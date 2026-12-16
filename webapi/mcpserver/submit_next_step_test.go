package mcpserver

import (
	"reflect"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestSubmitNextStep checks the advice names the tool the job is waiting
// for, and release_job only when it is the right one.
func TestSubmitNextStep(t *testing.T) {
	s := &Server{}
	const release = "call release_job"
	for _, tc := range []struct {
		name                string
		needsUpload, onHold bool
		want, not           []string
	}{
		{"upload", true, false,
			[]string{"held", "Upload env.tar.gz, run.sh with", `upload_job_input(job_id="7.0")`, "do not " + release}, []string{"create_input_upload_url"}},
		{"upload, then held", true, true,
			[]string{`upload_job_input(job_id="7.0")`, "until you " + release}, []string{"do not " + release}},
		{"held", false, true, []string{"hold = true", "Call release_job"}, []string{"upload"}},
		{"ready", false, false, []string{"Nothing to upload"}, []string{"release_job", "upload_job_input"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := s.submitNextStep(tc.needsUpload, tc.onHold, `job_id="7.0"`, []string{"env.tar.gz", "run.sh"}, false)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q does not contain %q", got, w)
				}
			}
			for _, n := range tc.not {
				if strings.Contains(got, n) {
					t.Errorf("%q contains %q", got, n)
				}
			}
		})
	}
}

// TestAbsoluteInputs checks which entries the note is about, and that a
// queue over many files does not make it long.
func TestAbsoluteInputs(t *testing.T) {
	var ads []*classad.ClassAd
	for _, in := range []string{
		"/home/u/b.dat, rel.dat, https://example.org/x",
		"/home/u/b.dat,/home/u/a.dat",
		"",
	} {
		ad := classad.New()
		if err := ad.Set("TransferInput", in); err != nil {
			t.Fatal(err)
		}
		ads = append(ads, ad)
	}
	want := []string{"/home/u/a.dat", "/home/u/b.dat"}
	if got := absoluteInputs(ads); !reflect.DeepEqual(got, want) {
		t.Errorf("absoluteInputs = %q, want %q", got, want)
	}

	if got := absoluteInputNote(nil); got != "" {
		t.Errorf("no absolute paths, but a note: %q", got)
	}
	got := absoluteInputNote([]string{"/1", "/2", "/3", "/4", "/5", "/6", "/7"})
	if !strings.Contains(got, "/5 and 2 more") || strings.Contains(got, "/6") {
		t.Errorf("the note does not stop at %d paths: %q", maxAbsoluteInputsNamed, got)
	}
}
