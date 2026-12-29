package jobfile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// capture runs StdoutCommand for cmd the way a job's sshd would, and
// returns what it printed, its stderr and its exit status.
func capture(t *testing.T, scratch, cmd, name string, maxBytes int64) (stdout, stderr string, code int) {
	t.Helper()
	wrapped, err := StdoutCommand(cmd, name, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.CommandContext(context.Background(), "/bin/sh", "-c", wrapped) //nolint:gosec // the command under test
	c.Dir = t.TempDir()
	c.Env = []string{"PATH=" + os.Getenv("PATH")}
	if scratch != "" {
		c.Env = append(c.Env, "_CONDOR_SCRATCH_DIR="+scratch)
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err = c.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("running the wrapper: %v", err)
	}
	return out.String(), errb.String(), c.ProcessState.ExitCode()
}

func TestStdoutCommandCapturesToAFile(t *testing.T) {
	scratch := t.TempDir()
	name, err := NewStdoutName(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// A PNG signature on stdout, a line on stderr, and a non-zero exit:
	// the bytes go to the file, stderr and the status come through.
	cmd := `printf '\211PNG\r\n\032\n0000'; echo "on stderr" >&2; exit 3`
	out, stderr, code := capture(t, scratch, cmd, name, 1000)
	if code != 3 {
		t.Errorf("exit status %d, want the command's 3", code)
	}
	if !strings.Contains(stderr, "on stderr") {
		t.Errorf("stderr %q", stderr)
	}
	c, err := ParseCapture(out)
	if err != nil {
		t.Fatalf("ParseCapture(%q): %v", out, err)
	}
	if c.ExitCode != 3 || c.Size != 12 || c.Over {
		t.Errorf("capture %+v", c)
	}
	if Sniff(c.Head) != "image/png" {
		t.Errorf("sniffed %q from %x", Sniff(c.Head), c.Head)
	}
	got, err := os.ReadFile(filepath.Join(scratch, StdoutPath(name))) //nolint:gosec // the test's own temporary directory
	if err != nil || string(got) != "\x89PNG\r\n\x1a\n0000" {
		t.Errorf("file holds %q (%v)", got, err)
	}
	// Nothing of the command's stdout comes back over the connection.
	if strings.Contains(out, "PNG") {
		t.Errorf("stdout leaked into the report: %q", out)
	}
}

func TestStdoutCommandEmptyOutput(t *testing.T) {
	scratch := t.TempDir()
	out, _, code := capture(t, scratch, "true", "00000000000000000001-aa.out", 10)
	c, err := ParseCapture(out)
	if err != nil || code != 0 || c.Size != 0 || len(c.Head) != 0 {
		t.Fatalf("capture %+v, %v, code %d", c, err, code)
	}
}

// Over the limit the command still runs to completion; its output is
// discarded and the overflow reported.
func TestStdoutCommandOverflow(t *testing.T) {
	scratch := t.TempDir()
	ran := filepath.Join(t.TempDir(), "ran")
	name := "00000000000000000001-bb.out"
	out, _, code := capture(t, scratch, "head -c 500 /dev/zero; touch "+ran, name, 100)
	c, err := ParseCapture(out)
	if err != nil || !c.Over || code != 0 {
		t.Fatalf("capture %+v, %v, code %d", c, err, code)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Error("the command did not run to completion")
	}
	if _, err := os.Stat(filepath.Join(scratch, StdoutPath(name))); !os.IsNotExist(err) {
		t.Errorf("the oversized capture was kept: %v", err)
	}
}

// Output past the limit never reaches the disk: while the command is
// still writing, the capture holds at most one byte over the limit
// (the wrapper deletes it afterwards).
func TestStdoutCommandOverflowDoesNotFillTheDisk(t *testing.T) {
	scratch := t.TempDir()
	seen := filepath.Join(t.TempDir(), "seen")
	name := "00000000000000000001-cc.out"
	file := filepath.Join(scratch, StdoutPath(name)) + ".part"
	cmd := "head -c 100000 /dev/zero; sleep 1; wc -c < " + file + " > " + seen + "; exit 7"
	out, _, code := capture(t, scratch, cmd, name, 100)
	c, err := ParseCapture(out)
	if err != nil || !c.Over || c.ExitCode != 7 || code != 7 {
		t.Fatalf("capture %+v, %v, code %d", c, err, code)
	}
	b, err := os.ReadFile(seen) //nolint:gosec // the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err != nil || n > 101 {
		t.Errorf("the capture held %q bytes mid-run, want at most 101", b)
	}
}

// captures lists the finished captures in scratch, sorted.
func captures(t *testing.T, scratch string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(scratch, StdoutDir))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// age sets a capture's modification time.
func age(t *testing.T, scratch, name string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(scratch, StdoutDir, name), when, when); err != nil {
		t.Fatal(err)
	}
}

// At most KeepStdoutFiles captures are kept, the newest by their time
// in the job: the names, which carry the minting server's clock, are
// made here to sort the other way.
func TestStdoutCommandPrunesOldCaptures(t *testing.T) {
	scratch := t.TempDir()
	base := time.Now().Add(-time.Hour)
	var names []string
	for i := 0; i < KeepStdoutFiles+3; i++ {
		name, err := NewStdoutName(base.Add(-time.Duration(i) * time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
		if _, _, code := capture(t, scratch, "echo "+name, name, 1000); code != 0 {
			t.Fatalf("capture %d exited %d", i, code)
		}
		age(t, scratch, name, base.Add(time.Duration(i)*time.Second))
	}
	want := append([]string(nil), names[len(names)-KeepStdoutFiles:]...)
	sort.Strings(want)
	if got := captures(t, scratch); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("kept %v, want the newest %v", got, want)
	}
}

// The earlier captures a job keeps come to no more than the limit for
// one, so with the new one a job holds at most twice the limit.
func TestStdoutCommandPrunesBySize(t *testing.T) {
	scratch := t.TempDir()
	base := time.Now().Add(-time.Hour)
	var names []string
	for i := 0; i < 4; i++ {
		name := fmt.Sprintf("%020d-dd.out", i)
		names = append(names, name)
		if _, _, code := capture(t, scratch, "head -c 60 /dev/zero", name, 100); code != 0 {
			t.Fatalf("capture %d exited %d", i, code)
		}
		age(t, scratch, name, base.Add(time.Duration(i)*time.Second))
	}
	if got := captures(t, scratch); strings.Join(got, ",") != strings.Join(names[2:], ",") {
		t.Fatalf("kept %v, want the newest two %v", got, names[2:])
	}
}

// A capture still being written is never pruned; one abandoned long
// enough ago is.
func TestStdoutCommandSparesCapturesInProgress(t *testing.T) {
	scratch := t.TempDir()
	dir := filepath.Join(scratch, StdoutDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"live.out.part", "dead.out.part"} {
		if err := os.WriteFile(filepath.Join(dir, n), make([]byte, 500), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	age(t, scratch, "dead.out.part", time.Now().Add(-2*time.Hour))
	for i := 0; i < KeepStdoutFiles+1; i++ {
		if _, _, code := capture(t, scratch, "echo hi", fmt.Sprintf("%020d-ee.out", i), 100); code != 0 {
			t.Fatalf("capture %d exited %d", i, code)
		}
	}
	got := strings.Join(captures(t, scratch), ",")
	if !strings.Contains(got, "live.out.part") || strings.Contains(got, "dead.out.part") {
		t.Errorf("captures %s: want the live .part kept and the stale one gone", got)
	}
}

// The cleanup command removes a capture, finished or not, and nothing
// else.
func TestStdoutCleanupCommand(t *testing.T) {
	scratch := t.TempDir()
	dir := filepath.Join(scratch, StdoutDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a.out", "a.out.part", "b.out"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd, err := StdoutCleanupCommand("a.out")
	if err != nil {
		t.Fatal(err)
	}
	c := exec.CommandContext(context.Background(), "/bin/sh", "-c", cmd) //nolint:gosec // the command under test
	c.Env = []string{"_CONDOR_SCRATCH_DIR=" + scratch, "PATH=" + os.Getenv("PATH")}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got := strings.Join(captures(t, scratch), ","); got != "b.out" {
		t.Errorf("left %s", got)
	}
	for _, bad := range []string{"../x.out", "a b.out", "x", ""} {
		if _, err := StdoutCleanupCommand(bad); err == nil {
			t.Errorf("StdoutCleanupCommand(%q) accepted", bad)
		}
	}
}

// With nowhere to put the output the command is not run at all.
func TestStdoutCommandWithNoScratch(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	out, _, code := capture(t, "", "touch "+ran, "00000000000000000001-cc.out", 10)
	if _, err := ParseCapture(out); err == nil || !strings.Contains(err.Error(), "not run") {
		t.Errorf("ParseCapture(%q) = %v", out, err)
	}
	if code != 125 {
		t.Errorf("exit status %d", code)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Error("the command ran with nowhere to put its output")
	}
}

func TestParseCaptureRefusesWhatIsNotAReport(t *testing.T) {
	if _, err := ParseCapture("motd\n"); !errors.Is(err, ErrNoCapture) {
		t.Errorf("a missing report: %v", err)
	}
	for _, bad := range []string{"HTCSTDOUT OK x 1\n", "HTCSTDOUT OK 0 -1\n", "HTCSTDOUT OK 0 1 zz\n", "HTCSTDOUT WHAT\n",
		"HTCSTDOUT OVER x\n", "HTCSTDOUT OVER 0 500\n"} {
		if _, err := ParseCapture(bad); err == nil || errors.Is(err, ErrNoCapture) {
			t.Errorf("ParseCapture(%q) = %v", bad, err)
		}
	}
}

func TestTypeFromHint(t *testing.T) {
	for hint, want := range map[string]string{
		"png": "image/png", "JPG": "image/jpeg", "image/jpeg": "image/jpeg", "gif": "image/gif",
		"webp": "image/webp", "text": textPlain, "text/plain; charset=utf-8": textPlain,
		"json": "application/json", "binary": octetStream,
	} {
		got, err := TypeFromHint(hint)
		if err != nil || got != want {
			t.Errorf("TypeFromHint(%q) = %q, %v; want %q", hint, got, err, want)
		}
	}
	for _, hint := range []string{"text/html", "image/svg+xml", "application/xml", "html", "pdf"} {
		if _, err := TypeFromHint(hint); err == nil {
			t.Errorf("TypeFromHint(%q) was accepted", hint)
		}
	}
}

func TestSniff(t *testing.T) {
	for name, c := range map[string]struct {
		head []byte
		want string
	}{
		"png":  {[]byte("\x89PNG\r\n\x1a\n...."), "image/png"},
		"jpeg": {[]byte("\xff\xd8\xff\xe0...."), "image/jpeg"},
		"gif":  {[]byte("GIF89a...."), "image/gif"},
		"text": {[]byte("hello\nworld\n"), textPlain},
		"json": {[]byte("  {\"a\": 1}"), "application/json"},
		"html": {[]byte("<html><script>alert(1)</script>"), octetStream},
		// Text that is not HTML is shown as text: with nosniff, a browser
		// displays an SVG served as text/plain as its source.
		"svg": {[]byte("<svg xmlns=\"http://www.w3.org/2000/svg\">"), textPlain},
		"bin": {[]byte{0, 1, 2, 3, 0xfe}, octetStream},
	} {
		if got := Sniff(c.head); got != c.want {
			t.Errorf("%s: Sniff = %q, want %q", name, got, c.want)
		}
	}
}

func TestServedType(t *testing.T) {
	for _, ct := range []string{"image/png", textPlain, "application/json"} {
		if inline, ok := ServedType(ct); !ok || !inline {
			t.Errorf("%s: inline=%v ok=%v", ct, inline, ok)
		}
	}
	if inline, ok := ServedType(octetStream); !ok || inline {
		t.Error("a download is served, and not inline")
	}
	for _, ct := range []string{"text/html", "image/svg+xml", "text/plain", ""} {
		if _, ok := ServedType(ct); ok {
			t.Errorf("%q is served", ct)
		}
	}
	if StdoutFilename("image/png") != "stdout.png" || StdoutFilename(octetStream) != "stdout.bin" {
		t.Error("filenames")
	}
}
