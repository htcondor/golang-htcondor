//go:build integration

package htcondor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

// escapeSubmitAttrs are custom attributes whose string values carry
// backslashes and escape-like sequences, each with the string the job ad
// must hold. condor_submit reads a submit-file value in old ClassAd syntax,
// where a backslash is an ordinary character except before a double quote,
// and the schedd stores those characters as they are.
var escapeSubmitAttrs = []struct {
	attr, submit, want string
}{
	{"EscPath", `"C:\temp"`, `C:\temp`},
	{"EscQuote", `"a\"b"`, `a"b`},
	{"EscTrailing", `"C:\"`, `C:\`},
	{"EscNewlineTab", `"x\ny\tz"`, `x\ny\tz`},
	{"EscUnicode", `"\u00e9 é"`, `\u00e9 é`},
	{"EscDouble", `"a\\b"`, `a\\b`},
	{"EscDoubleTrailing", `"a\\"`, `a\\`},
	{"EscBackslashQuote", `"a\\\"b"`, `a\\"b`},
}

func escapeSubmitFile() string {
	var b strings.Builder
	b.WriteString("executable = /bin/true\ntransfer_executable = false\nhold = true\n")
	for _, a := range escapeSubmitAttrs {
		fmt.Fprintf(&b, "MY.%s = %s\n", a.attr, a.submit)
	}
	// An expression with a backslash in a nested string literal.
	b.WriteString("MY.EscExpr = strcat(\"p\\q\", \"r\")\n")
	b.WriteString("queue\n")
	return b.String()
}

// TestSubmitStringEscapesMatchCondorSubmit submits one submit file through
// condor_submit, Schedd.Submit and Schedd.SubmitRemote, and checks the
// three jobs hold the same text for every attribute, and the strings
// condor_submit would store.
func TestSubmitStringEscapesMatchCondorSubmit(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	if _, err := exec.LookPath("condor_master"); err != nil {
		t.Skip("condor_master not found in PATH")
	}
	if !condorSubmitAvailable() {
		t.Skip("condor_submit not found in PATH")
	}

	harness := SetupCondorHarness(t)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("Daemons failed to start: %v", err)
	}
	location, err := NewCollector(harness.GetCollectorAddr()).LocateDaemon(context.Background(), "Schedd", "")
	if err != nil {
		t.Fatalf("Failed to locate schedd: %v", err)
	}
	schedd := NewSchedd(location.Name, location.Address)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	submitFile := escapeSubmitFile()

	// condor_submit, the reference.
	dir := t.TempDir()
	path := filepath.Join(dir, "esc.sub")
	if err := os.WriteFile(path, []byte(submitFile), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "condor_submit", "-terse", path)
	cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+harness.GetConfigFile())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("condor_submit: %v\n%s", err, out)
	}
	refCluster, err := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(out), ".", 2)[0]))
	if err != nil {
		t.Fatalf("condor_submit -terse output %q: %v", out, err)
	}

	goCluster, err := schedd.Submit(ctx, submitFile)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	spoolCluster, _, err := schedd.SubmitRemote(ctx, submitFile)
	if err != nil {
		t.Fatalf("SubmitRemote: %v", err)
	}

	projection := []string{"EscExpr"}
	for _, a := range escapeSubmitAttrs {
		projection = append(projection, a.attr)
	}
	jobAd := func(cluster string) *classad.ClassAd {
		t.Helper()
		ads, err := schedd.Query(ctx, "ClusterId == "+cluster, projection)
		if err != nil || len(ads) != 1 {
			t.Fatalf("query cluster %s: %d ads, %v", cluster, len(ads), err)
		}
		return ads[0]
	}
	ref := jobAd(strconv.Itoa(refCluster))

	for _, a := range escapeSubmitAttrs {
		got, ok := ref.EvaluateAttrString(a.attr)
		if !ok || got != a.want {
			t.Errorf("condor_submit stored %s = %q, want %q", a.attr, got, a.want)
		}
	}

	for name, cluster := range map[string]string{"Submit": goCluster, "SubmitRemote": strconv.Itoa(spoolCluster)} {
		t.Run(name, func(t *testing.T) {
			ad := jobAd(cluster)
			for _, attr := range projection {
				want, _ := ref.Lookup(attr)
				got, ok := ad.Lookup(attr)
				if !ok {
					t.Errorf("%s missing", attr)
					continue
				}
				if got.UnparseOld() != want.UnparseOld() {
					t.Errorf("%s = %s, condor_submit stored %s", attr, got.UnparseOld(), want.UnparseOld())
				}
			}
		})
	}

	// An edit's value is sent as written, in old syntax, as condor_qedit
	// sends it; EditJobAttributes sends a string value as it is.
	t.Run("Edit", func(t *testing.T) {
		if err := schedd.EditJob(ctx, refCluster, 0, map[string]string{"EscEdit": `"D:\data\"`}, nil); err != nil {
			t.Fatalf("EditJob: %v", err)
		}
		values := classad.New()
		values.InsertAttrString("EscEditAd", `E:\x\"y\`)
		if err := schedd.EditJobAttributes(ctx, refCluster, 0, values, nil); err != nil {
			t.Fatalf("EditJobAttributes: %v", err)
		}
		ads, err := schedd.Query(ctx, fmt.Sprintf("ClusterId == %d", refCluster), []string{"EscEdit", "EscEditAd"})
		if err != nil || len(ads) != 1 {
			t.Fatalf("query: %d ads, %v", len(ads), err)
		}
		for attr, want := range map[string]string{"EscEdit": `D:\data\`, "EscEditAd": `E:\x\"y\`} {
			if got, _ := ads[0].EvaluateAttrString(attr); got != want {
				t.Errorf("%s = %q, want %q", attr, got, want)
			}
		}
	})
}
