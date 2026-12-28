package sandbox

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"testing"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/droppriv"
)

// ownedJobAd returns a job ad in a fresh Iwd whose owner is the current
// user, so that CreateOutputSandboxTar reads as the owner without a
// droppriv manager.
func ownedJobAd(t *testing.T) (*classad.ClassAd, string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not a job owner")
	}
	u, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	iwd := t.TempDir()
	ad := classad.New()
	_ = ad.Set("Iwd", iwd)
	_ = ad.Set("Owner", u.Username)
	return ad, iwd
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		createTestFile(t, p, content, 0o640)
	}
}

func outputTar(t *testing.T, ad *classad.ClassAd) map[string]tarFileInfo {
	t.Helper()
	var buf bytes.Buffer
	if err := CreateOutputSandboxTar(context.Background(), ad, &buf); err != nil {
		t.Fatalf("CreateOutputSandboxTar: %v", err)
	}
	return readTarContents(t, &buf)
}

func wantEntries(t *testing.T, got map[string]tarFileInfo, want map[string]string) {
	t.Helper()
	var names []string
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(got) != len(want) {
		t.Errorf("tarball has %v, want %d entries", names, len(want))
	}
	for name, content := range want {
		f, ok := got[name]
		if !ok {
			t.Errorf("tarball lacks %q; has %v", name, names)
			continue
		}
		if f.Content != content {
			t.Errorf("%s = %q, want %q", name, f.Content, content)
		}
	}
}

func TestOutputSandboxReadsListedFilesAndStdout(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "out.txt, results/data.json, missing.txt")
	_ = ad.Set("Out", "job.out")
	_ = ad.Set("Err", "/dev/null")
	writeFiles(t, iwd, map[string]string{
		"out.txt":   "out",
		"data.json": "flattened into Iwd",
		"job.out":   "stdout",
		"other.txt": "not output",
	})

	wantEntries(t, outputTar(t, ad), map[string]string{
		"out.txt":   "out",
		"data.json": "flattened into Iwd",
		"job.out":   "stdout",
	})
}

func TestOutputSandboxFollowsRemaps(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	elsewhere := t.TempDir()
	_ = ad.Set("TransferOutput", "a.txt,b.txt,c.txt,d.txt")
	_ = ad.Set("TransferOutputRemaps",
		"a.txt=renamed/a2.txt;b.txt="+filepath.Join(elsewhere, "b2.txt")+";c.txt=osdf:///ns/c.txt")
	writeFiles(t, iwd, map[string]string{
		"renamed/a2.txt": "a",
		"a.txt":          "stale, not where a.txt went",
		"c.txt":          "stale, c.txt went to a URL",
		"d.txt":          "d",
	})
	writeFiles(t, elsewhere, map[string]string{"b2.txt": "b"})

	wantEntries(t, outputTar(t, ad), map[string]string{
		"renamed/a2.txt": "a",
		"b2.txt":         "b",
		"d.txt":          "d",
	})
}

func TestOutputSandboxReadsSubmitRemaps(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "a.txt")
	_ = ad.Set("SUBMIT_TransferOutputRemaps", `"a.txt=moved.txt"`)
	writeFiles(t, iwd, map[string]string{"moved.txt": "a"})

	wantEntries(t, outputTar(t, ad), map[string]string{"moved.txt": "a"})
}

func TestOutputSandboxRemapsADirectoryPrefix(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "results/x.txt")
	_ = ad.Set("PreserveRelativePaths", true)
	_ = ad.Set("TransferOutputRemaps", "results=kept")
	writeFiles(t, iwd, map[string]string{"kept/x.txt": "x"})

	wantEntries(t, outputTar(t, ad), map[string]string{"kept/x.txt": "x"})
}

func TestOutputSandboxPreservesRelativePaths(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "results/data.json,../escape.txt")
	_ = ad.Set("PreserveRelativePaths", true)
	writeFiles(t, iwd, map[string]string{"results/data.json": "nested"})
	writeFiles(t, filepath.Dir(iwd), map[string]string{"escape.txt": "outside Iwd"})
	t.Cleanup(func() { _ = os.Remove(filepath.Join(filepath.Dir(iwd), "escape.txt")) })

	wantEntries(t, outputTar(t, ad), map[string]string{"results/data.json": "nested"})
}

func TestOutputSandboxWalksListedDirectories(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "outdir")
	writeFiles(t, iwd, map[string]string{
		"outdir/x.txt":     "x",
		"outdir/sub/y.txt": "y",
	})
	secret := filepath.Join(t.TempDir(), "secret")
	createTestFile(t, secret, "not in the job's output", 0o600)
	if err := os.Symlink(secret, filepath.Join(iwd, "outdir", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(iwd, "outdir"), filepath.Join(iwd, "outdir", "sub", "loop")); err != nil {
		t.Fatal(err)
	}

	wantEntries(t, outputTar(t, ad), map[string]string{
		"outdir/x.txt":     "x",
		"outdir/sub/y.txt": "y",
	})
}

func TestOutputSandboxWithoutTransferOutputReadsStdioAndRemapTargets(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("Out", "job.out")
	_ = ad.Set("Err", "job.err")
	_ = ad.Set("TransferErr", false)
	_ = ad.Set("TransferOutputRemaps", "result.dat=results/result.dat")
	writeFiles(t, iwd, map[string]string{
		"job.out":            "stdout",
		"job.err":            "stderr stayed on the execute node",
		"results/result.dat": "r",
		"unlisted.txt":       "unknown to the ad",
	})

	wantEntries(t, outputTar(t, ad), map[string]string{
		"job.out":            "stdout",
		"results/result.dat": "r",
	})
}

func TestOutputSandboxKeepsTheFirstOfTwoNames(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	elsewhere := t.TempDir()
	_ = ad.Set("Out", "job.out")
	_ = ad.Set("TransferOutput", "job.out,x.txt")
	_ = ad.Set("TransferOutputRemaps", "x.txt="+filepath.Join(elsewhere, "job.out"))
	writeFiles(t, iwd, map[string]string{"job.out": "stdout"})
	writeFiles(t, elsewhere, map[string]string{"job.out": "same base name"})

	wantEntries(t, outputTar(t, ad), map[string]string{"job.out": "stdout"})
}

func TestOutputSandboxRefusesToReadAsAnotherAccount(t *testing.T) {
	if u, err := user.Current(); err == nil && u.Username == "nobody" {
		t.Skip("the test needs an owner other than the current user")
	}
	if droppriv.DefaultManager().Enabled() {
		t.Skip("an enabled manager reads as the owner")
	}
	iwd := t.TempDir()
	writeFiles(t, iwd, map[string]string{"out.txt": "out"})
	ad := classad.New()
	_ = ad.Set("Iwd", iwd)
	_ = ad.Set("Owner", "nobody")
	_ = ad.Set("TransferOutput", "out.txt")

	var buf bytes.Buffer
	err := CreateOutputSandboxTar(context.Background(), ad, &buf)
	if !errors.Is(err, ErrNotOwner) {
		t.Fatalf("err = %v, want ErrNotOwner", err)
	}
	if buf.Len() != 0 {
		t.Errorf("wrote %d bytes before refusing", buf.Len())
	}
}

func TestOutputSandboxRequiresAnAbsoluteIwd(t *testing.T) {
	ad, _ := ownedJobAd(t)
	_ = ad.Set("Iwd", "relative/dir")
	if err := CreateOutputSandboxTar(context.Background(), ad, &bytes.Buffer{}); err == nil {
		t.Fatal("a relative Iwd was accepted")
	}
}

func TestOutputSandboxStopsWhenCancelled(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "out.txt")
	writeFiles(t, iwd, map[string]string{"out.txt": "out"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := CreateOutputSandboxTar(ctx, ad, &bytes.Buffer{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestOutputSandboxReadsSpooledOutputFilesWithoutTransferOutput(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("Out", "job.out")
	_ = ad.Set("SpooledOutputFiles", "a.txt,outdir,b.txt")
	_ = ad.Set("TransferOutputRemaps", "b.txt=renamed/b.txt")
	writeFiles(t, iwd, map[string]string{
		"job.out":       "stdout",
		"a.txt":         "a",
		"outdir/c.txt":  "c",
		"renamed/b.txt": "b",
		"unlisted.txt":  "not sent back by the job",
		"script.sh":     "the job's input",
		"renamed/x.txt": "next to a remap target",
	})

	wantEntries(t, outputTar(t, ad), map[string]string{
		"job.out":       "stdout",
		"a.txt":         "a",
		"outdir/c.txt":  "c",
		"renamed/b.txt": "b",
	})
}

// An empty SpooledOutputFiles says only stdout and stderr came back, so
// a remap target on disk is not this job's output.
func TestOutputSandboxTrustsAnEmptySpooledOutputFiles(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("Out", "job.out")
	_ = ad.Set("SpooledOutputFiles", "")
	_ = ad.Set("TransferOutputRemaps", "r.dat=results/r.dat")
	writeFiles(t, iwd, map[string]string{
		"job.out":       "stdout",
		"results/r.dat": "from some other run",
	})

	wantEntries(t, outputTar(t, ad), map[string]string{"job.out": "stdout"})
}

func TestOutputSandboxPrefersTransferOutputToSpooledOutputFiles(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	_ = ad.Set("TransferOutput", "results/data.json")
	_ = ad.Set("PreserveRelativePaths", true)
	_ = ad.Set("SpooledOutputFiles", "other.txt")
	writeFiles(t, iwd, map[string]string{
		"results/data.json": "nested",
		"other.txt":         "other",
	})

	wantEntries(t, outputTar(t, ad), map[string]string{"results/data.json": "nested"})
}

func TestOutputSandboxIgnoresSpooledNamesOutsideIwd(t *testing.T) {
	ad, iwd := ownedJobAd(t)
	outside := filepath.Join(t.TempDir(), "abs.txt")
	createTestFile(t, outside, "absolute", 0o600)
	writeFiles(t, filepath.Dir(iwd), map[string]string{"up.txt": "parent"})
	t.Cleanup(func() { _ = os.Remove(filepath.Join(filepath.Dir(iwd), "up.txt")) })
	writeFiles(t, iwd, map[string]string{"ok.txt": "ok"})
	_ = ad.Set("SpooledOutputFiles", "../up.txt,"+outside+",ok.txt")

	wantEntries(t, outputTar(t, ad), map[string]string{"ok.txt": "ok"})
}
