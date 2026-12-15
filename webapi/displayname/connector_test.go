package displayname_test

import (
	"strings"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/displayname"
	"github.com/htcondor/golang-htcondor/webapi/interactive"
)

// Every REST create runs the connector rewrite over the whole submit
// file, the display name's line included. A name the rewrite would act
// on is refused; one that merely looks close passes through as written.
func TestConnectorRewriteLeavesTheNameAlone(t *testing.T) {
	for _, raw := range []string{
		"notes on google+gdrive://1AbCdEf/data.csv",
		`google+gdrive://i/a?" + Owner + google+gdrive://j/b+?"`,
		"x+gdrive2://id/file.txt",
	} {
		if name, err := displayname.Check(raw); err == nil {
			t.Errorf("Check(%q) = %q, want a refusal", raw, name)
		}
	}

	for _, raw := range []string{
		"gdrive://abc/def",
		"google drive: data.csv",
		"+gdrive://x/y",
		"$+gdrive://id/file.txt",
	} {
		name, err := displayname.Check(raw)
		if err != nil {
			t.Fatalf("Check(%q): %v", raw, err)
		}
		submit := interactive.BuildSubmitFile(interactive.SubmitArgs{
			BatchName:   "interactive-terminal-x",
			DisplayName: name,
		})
		rewritten, refs, err := connectors.SplitSpoolInputs(submit)
		if err != nil {
			t.Fatalf("connector rewrite refused %q: %v", name, err)
		}
		if len(refs) != 0 || rewritten != submit {
			t.Fatalf("connector rewrite changed %q (%d refs)", name, len(refs))
		}
		sf, err := htcondor.ParseSubmitFile(strings.NewReader(rewritten))
		if err != nil {
			t.Fatal(err)
		}
		ad, err := sf.MakeJobAd(htcondor.JobID{Cluster: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := displayname.FromAd(ad); got != name {
			t.Errorf("%q is stored as %q", name, got)
		}
		if _, ok := ad.Lookup(connectors.InputAttribute); ok {
			t.Errorf("%q gave the job %s", name, connectors.InputAttribute)
		}
	}
}
