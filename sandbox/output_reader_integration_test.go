//go:build integration

package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// TestOutputReaderMatchesWhatTheShadowWrote runs non-spooled jobs on a
// real pool and checks that CreateOutputSandboxTar, given each job's
// history ad, returns exactly the files the shadow wrote back into Iwd:
// everything new or changed there after the job, except the user log.
func TestOutputReaderMatchesWhatTheShadowWrote(t *testing.T) {
	t.Parallel()
	harness := htcondor.SetupCondorHarness(t)
	if err := harness.WaitForDaemons(); err != nil {
		t.Fatalf("Daemons failed to start: %v", err)
	}
	scheddLocation := getScheddAddress(t, harness)
	schedd := htcondor.NewSchedd(scheddLocation.Name, scheddLocation.Address)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	cases := []struct {
		name    string
		submit  string // extra submit lines
		script  string
		before  map[string]string // files in Iwd before the job
		want    []string          // names the tarball must include
		spooled bool              // the ad must carry SpooledOutputFiles
	}{{
		name: "all output files",
		script: "echo a > a.txt\nmkdir -p sub\necho b > sub/b.txt\n" +
			"echo out\necho err >&2\n",
		before:  map[string]string{"unrelated.txt": "already here"},
		want:    []string{"a.txt", "job.out", "job.err"},
		spooled: true,
	}, {
		name: "listed and remapped",
		submit: "transfer_output_files = out.txt, results/data.json\n" +
			"transfer_output_remaps = \"out.txt=renamed/out2.txt\"\n",
		script: "echo o > out.txt\nmkdir -p results\necho '{}' > results/data.json\n" +
			"echo not listed > extra.txt\n",
		before: map[string]string{"renamed/.keep": ""},
		want:   []string{"renamed/out2.txt", "data.json", "job.out"},
	}, {
		name: "relative paths and a directory",
		submit: "preserve_relative_paths = true\n" +
			"transfer_output_files = results/data.json, outdir\n",
		script: "mkdir -p results outdir/deep\necho '{}' > results/data.json\n" +
			"echo x > outdir/x.txt\necho y > outdir/deep/y.txt\n",
		want: []string{"results/data.json", "outdir/x.txt", "outdir/deep/y.txt"},
	}}

	type running struct {
		iwd     string
		cluster string
		before  map[string]string
	}
	jobs := make([]running, len(cases))
	for i, c := range cases {
		iwd := t.TempDir()
		for name, content := range c.before {
			p := filepath.Join(iwd, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Fatal(err)
			}
			createFile(t, p, content)
		}
		script := filepath.Join(iwd, "job.sh")
		createFile(t, script, "#!/bin/sh\n"+c.script)
		if err := os.Chmod(script, 0o755); err != nil { //nolint:gosec // the job's executable
			t.Fatal(err)
		}
		submit := fmt.Sprintf(`
universe = vanilla
executable = %s
initialdir = %s
output = job.out
error = job.err
log = job.log
should_transfer_files = YES
when_to_transfer_output = ON_EXIT
request_memory = 64
%s
queue
`, script, iwd, c.submit)
		before := snapshotDir(t, iwd)
		cluster, err := schedd.Submit(ctx, submit)
		if err != nil {
			harness.PrintScheddLog()
			t.Fatalf("%s: submit: %v", c.name, err)
		}
		jobs[i] = running{iwd: iwd, cluster: cluster, before: before}
	}

	for i, c := range cases {
		j := jobs[i]
		t.Run(c.name, func(t *testing.T) {
			if err := waitForJobCompletion(ctx, schedd, j.cluster); err != nil {
				reason := ""
				if ads, _, qerr := schedd.QueryWithOptions(ctx, fmt.Sprintf("ClusterId == %s", j.cluster), nil); qerr == nil && len(ads) > 0 {
					reason, _ = ads[0].EvaluateAttrString("HoldReason")
				}
				harness.PrintScheddLog()
				t.Fatalf("job %s.0 did not complete: %v (HoldReason %q)", j.cluster, err, reason)
			}
			hist, err := schedd.QueryHistory(ctx, fmt.Sprintf("ClusterId == %s && ProcId == 0", j.cluster), outputReaderAttrs)
			if err != nil || len(hist) == 0 {
				t.Fatalf("history for %s.0: %v (%d ads)", j.cluster, err, len(hist))
			}
			ad := hist[0]
			spooled, hasSpooled := ad.EvaluateAttrString("SpooledOutputFiles")
			t.Logf("SpooledOutputFiles = %q (present %v)", spooled, hasSpooled)
			if c.spooled && !hasSpooled {
				t.Fatalf("the ad has no SpooledOutputFiles")
			}

			var buf bytes.Buffer
			if err := CreateOutputSandboxTar(ctx, ad, &buf); err != nil {
				t.Fatalf("CreateOutputSandboxTar: %v", err)
			}
			got := readTarFiles(t, &buf)

			written := map[string]string{}
			for name, content := range snapshotDir(t, j.iwd) {
				if old, ok := j.before[name]; ok && old == content {
					continue
				}
				if name == "job.log" {
					continue
				}
				written[name] = content
			}
			if !reflect.DeepEqual(got, written) {
				t.Errorf("tarball has %v\nthe shadow wrote %v", sortedKeys(got), sortedKeys(written))
			}
			for _, name := range c.want {
				if _, ok := got[name]; !ok {
					t.Errorf("tarball lacks %s: %v", name, sortedKeys(got))
				}
			}
		})
	}
}

// outputReaderAttrs are the job attributes CreateOutputSandboxTar reads.
var outputReaderAttrs = []string{
	"Iwd", "Owner", "OsUser", "Out", "Err", "TransferOut", "TransferErr",
	"TransferOutput", "TransferOutputRemaps", "SUBMIT_TransferOutputRemaps",
	"PreserveRelativePaths", "SpooledOutputFiles",
}

// snapshotDir maps each regular file under dir, by slash-separated path
// relative to dir, to its contents.
func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p) //nolint:gosec // test directory
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return files
}
