package mcpserver

import (
	"reflect"
	"strings"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

// TestJobFileNames checks that a committed job's files are named as
// get_job_output names them: by base name, leaving out the discarded ones.
func TestJobFileNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		ad   string
		want []jobFile
	}{
		{"absolute output, log already reduced by the schedd",
			`[Out = "/home/u/a.out"; Err = "logs/a.err"; UserLog = "a.log"]`,
			[]jobFile{{"output", "a.out"}, {"error", "a.err"}, {"log", "a.log"}}},
		{"discarded streams", `[Out = "/dev/null"; Err = ""; UserLog = "a.log"]`,
			[]jobFile{{"log", "a.log"}}},
		{"nothing kept", `[Out = "/dev/null"; Err = "/dev/null"]`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ad, err := classad.Parse(tc.ad)
			if err != nil {
				t.Fatal(err)
			}
			if got := jobFileNames(ad); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("jobFileNames = %v, want %v", got, tc.want)
			}
		})
	}
	if got := jobFileNames(nil); got != nil {
		t.Errorf("a job that could not be read back gave files: %v", got)
	}
}

// TestFormatJobFiles checks the log's location is explained only for a job
// that has a log.
func TestFormatJobFiles(t *testing.T) {
	const where = "spool directory"
	with := formatJobFiles("7.0", []jobFile{{"output", "a.out"}, {"log", "a.log"}})
	for _, want := range []string{"job 7.0", "- output: a.out", "- log: a.log", where} {
		if !strings.Contains(with, want) {
			t.Errorf("%q does not contain %q", with, want)
		}
	}
	if without := formatJobFiles("7.0", []jobFile{{"output", "a.out"}}); strings.Contains(without, where) {
		t.Errorf("a job with no log is told where its log is: %q", without)
	}
}
