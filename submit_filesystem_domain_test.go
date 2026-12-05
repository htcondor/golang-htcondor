package htcondor

import (
	"strings"
	"testing"
)

// A job that may run on a shared filesystem gets the submitter's
// FILESYSTEM_DOMAIN from the injected params, as condor_submit stamps its
// own; without params, or for a job that always transfers, none.
func TestSubmitFileSystemDomainFromParams(t *testing.T) {
	for _, c := range []struct {
		stf    string
		params SubmitParams
		want   string
	}{
		{"IF_NEEDED", SubmitParamMap{"FILESYSTEM_DOMAIN": "ap.example.edu"}, "ap.example.edu"},
		{"NO", SubmitParamMap{"FILESYSTEM_DOMAIN": "ap.example.edu"}, "ap.example.edu"},
		{"YES", SubmitParamMap{"FILESYSTEM_DOMAIN": "ap.example.edu"}, ""},
		{"IF_NEEDED", nil, ""},
	} {
		text := "executable = /bin/true\nshould_transfer_files = " + c.stf + "\nqueue\n"
		sf, err := ParseSubmitFileWithOptions(strings.NewReader(text), SubmitParseOptions{Params: c.params})
		if err != nil {
			t.Fatal(err)
		}
		res, err := sf.Submit(1)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := res.ProcAds[0].EvaluateAttrString("FileSystemDomain")
		if got != c.want {
			t.Errorf("%s with %v: FileSystemDomain %q, want %q", c.stf, c.params, got, c.want)
		}
	}
	// The submit file's own outranks it.
	text := "executable = /bin/true\n+FileSystemDomain = \"mine\"\nqueue\n"
	sf, _ := ParseSubmitFileWithOptions(strings.NewReader(text), SubmitParseOptions{Params: SubmitParamMap{"FILESYSTEM_DOMAIN": "ap"}})
	res, err := sf.Submit(1)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := res.ProcAds[0].EvaluateAttrString("FileSystemDomain"); got != "mine" {
		t.Errorf("own FileSystemDomain %q", got)
	}
}
