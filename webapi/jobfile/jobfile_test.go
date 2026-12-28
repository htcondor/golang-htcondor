package jobfile

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCleanPath(t *testing.T) {
	ok := map[string]string{
		"screenshot.png":       "screenshot.png",
		"./out/result.json":    "out/result.json",
		"a//b/./c.txt":         "a/b/c.txt",
		"name with spaces.log": "name with spaces.log",
		"it's.txt":             "it's.txt",
		"..hidden":             "..hidden",
		"-leading-dash":        "-leading-dash",
	}
	for in, want := range ok {
		got, err := CleanPath(in)
		if err != nil {
			t.Errorf("CleanPath(%q): %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("CleanPath(%q) = %q, want %q", in, got, want)
		}
	}

	refused := map[string]string{
		"":                                  "required",
		"   ":                               "required",
		"/etc/passwd":                       "absolute",
		"~/x":                               "absolute",
		"../x":                              "'..'",
		"a/../../x":                         "'..'",
		"a/..":                              "'..'",
		".":                                 "scratch directory itself",
		"./":                                "scratch directory itself",
		"a\nb":                              "control character",
		"a\x00b":                            "control character",
		strings.Repeat("a", MaxPathBytes+1): "limit",
	}
	for in, want := range refused {
		_, err := CleanPath(in)
		if err == nil {
			t.Errorf("CleanPath(%q) was accepted", in)
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("CleanPath(%q) = %v, want it to mention %q", in, err, want)
		}
	}
}

// The script must survive being single-quoted for /bin/sh -c: no single
// quote, and no '!' (csh history expansion happens even inside quotes).
// And one line, which csh also needs.
func TestScriptQuotesSafely(t *testing.T) {
	for _, bad := range []string{"'", "!", "\n"} {
		if strings.Contains(script, bad) {
			t.Errorf("the script contains %q", bad)
		}
	}
}

// sandbox lays out a scratch directory with the cases the command must
// tell apart, plus a file outside it.
func sandbox(t *testing.T) (scratch string) {
	t.Helper()
	root := t.TempDir()
	scratch = filepath.Join(root, "scratch")
	outside := filepath.Join(root, "secret.txt")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(scratch, "sub"), 0o750))
	must(os.WriteFile(outside, []byte("not yours"), 0o600))
	must(os.WriteFile(filepath.Join(scratch, "hello.txt"), []byte("hello, world\n"), 0o600))
	must(os.WriteFile(filepath.Join(scratch, "sub", "it's here.png"), []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, 0o600))
	must(os.WriteFile(filepath.Join(scratch, "big.bin"), bytes.Repeat([]byte{'x'}, 1000), 0o600))
	must(os.Symlink(outside, filepath.Join(scratch, "escape")))
	must(os.Symlink(root, filepath.Join(scratch, "updir")))
	must(os.Symlink("hello.txt", filepath.Join(scratch, "inside-link")))
	must(os.Symlink("sub", filepath.Join(scratch, "sublink")))
	return scratch
}

// run executes Command the way a job's sshd would: through a login
// shell, with the job's environment.
func run(t *testing.T, scratch, rel string, maxBytes int64, stream bool, path string) []byte {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", Command(rel, maxBytes, stream)) //nolint:gosec // the command under test
	cmd.Dir = t.TempDir()                                                                             // not the sandbox: the command must cd itself
	cmd.Env = []string{"_CONDOR_SCRATCH_DIR=" + scratch, "PATH=" + path}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("running the command for %q: %v", rel, err)
	}
	return out
}

func TestCommandInALocalShell(t *testing.T) {
	scratch := sandbox(t)
	paths := map[string]string{"system": os.Getenv("PATH")}
	// A PATH with neither realpath nor readlink exercises the fallback.
	if fallback := minimalPath(t); fallback != "" {
		paths["no realpath"] = fallback
	}

	cases := []struct {
		rel     string
		size    int64
		content string
		code    string
	}{
		{rel: "hello.txt", size: 13, content: "hello, world\n"},
		{rel: "sub/it's here.png", size: 8, content: "\x89PNG\x00\x01\x02\x03"},
		{rel: "inside-link", size: 13, content: "hello, world\n"},
		{rel: "sublink/it's here.png", size: 8, content: "\x89PNG\x00\x01\x02\x03"},
		{rel: "missing.txt", code: CodeNotFound},
		{rel: "escape", code: CodeOutside},
		{rel: "updir/secret.txt", code: CodeOutside},
		{rel: "sub", code: CodeNotRegular},
		{rel: "big.bin", code: CodeTooLarge},
	}
	for name, p := range paths {
		t.Run(name, func(t *testing.T) {
			for _, c := range cases {
				rel, err := CleanPath(c.rel)
				if err != nil {
					t.Fatal(err)
				}
				// The fallback cannot see through a final symbolic
				// link, so it refuses one it would otherwise serve.
				code := c.code
				if name == "no realpath" && (rel == "inside-link" || rel == "escape") {
					code = CodeUnresolved
				}

				check := run(t, scratch, rel, 100, false, p)
				size, err := ParseOutput(string(check), rel, 100)
				if code != "" {
					var ref *Refusal
					if !errors.As(err, &ref) || ref.Code != code {
						t.Errorf("%s: check got size=%d err=%v, want refusal %s", rel, size, err, code)
					}
					continue
				}
				if err != nil || size != c.size {
					t.Errorf("%s: check got size=%d err=%v, want %d", rel, size, err, c.size)
					continue
				}

				out := run(t, scratch, rel, 100, true, p)
				br := bufio.NewReader(bytes.NewReader(append([]byte("motd from a login shell\n"), out...)))
				size, err = ReadHeader(br, rel, 100)
				if err != nil || size != c.size {
					t.Errorf("%s: stream header got size=%d err=%v", rel, size, err)
					continue
				}
				body, _ := io.ReadAll(br)
				if string(body) != c.content {
					t.Errorf("%s: streamed %q, want %q", rel, body, c.content)
				}
			}
		})
	}
}

// minimalPath builds a directory holding only the tools the command
// needs other than realpath and readlink.
func minimalPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"dirname", "basename", "wc", "tr", "cat"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Logf("no %s here; skipping the fallback case", tool)
			return ""
		}
		if err := os.Symlink(p, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCommandWithNoScratch(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", Command("x", 10, false)) //nolint:gosec // the command under test
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	_, err = ParseOutput(string(out), "x", 10)
	var ref *Refusal
	if !errors.As(err, &ref) || ref.Code != CodeNoScratch {
		t.Fatalf("got %v, want %s", err, CodeNoScratch)
	}
}

func TestReadHeader(t *testing.T) {
	size, err := ReadHeader(bufio.NewReader(strings.NewReader("junk\r\nHTCJOBFILE OK 42\nbody")), "f", 100)
	if err != nil || size != 42 {
		t.Fatalf("got %d %v", size, err)
	}
	_, err = ReadHeader(bufio.NewReader(strings.NewReader("HTCJOBFILE ERR toolarge 500\n")), "f", 100)
	var ref *Refusal
	if !errors.As(err, &ref) || ref.Code != CodeTooLarge || ref.Size != 500 || ref.Max != 100 {
		t.Fatalf("got %#v", err)
	}
	if !strings.Contains(ref.Error(), "500 bytes") || !strings.Contains(ref.Error(), "100-byte limit") {
		t.Errorf("the refusal does not say the sizes: %v", ref)
	}
	if _, err := ReadHeader(bufio.NewReader(strings.NewReader("no header here")), "f", 1); err == nil {
		t.Fatal("a missing header was accepted")
	}
	if _, err := ReadHeader(bufio.NewReader(strings.NewReader("HTCJOBFILE OK -1\n")), "f", 1); err == nil {
		t.Fatal("a negative size was accepted")
	}
	flood := strings.Repeat("x\n", maxPreamble)
	if _, err := ReadHeader(bufio.NewReader(strings.NewReader(flood+"HTCJOBFILE OK 1\n")), "f", 1); err == nil {
		t.Fatal("an unbounded preamble was read")
	}
}

func TestContentType(t *testing.T) {
	cases := []struct {
		name   string
		ct     string
		inline bool
	}{
		{"shot.PNG", "image/png", true},
		{"a/b.jpg", "image/jpeg", true},
		{"x.jpeg", "image/jpeg", true},
		{"run.log", "text/plain; charset=utf-8", true},
		{"notes.txt", "text/plain; charset=utf-8", true},
		{"data.json", "application/json", true},
		// Never a type a browser runs script in.
		{"page.xml", "text/plain; charset=utf-8", true},
		{"page.html", "application/octet-stream", false},
		{"pic.svg", "application/octet-stream", false},
		{"blob", "application/octet-stream", false},
		{"model.pt", "application/octet-stream", false},
	}
	for _, c := range cases {
		ct, inline := ContentType(c.name)
		if ct != c.ct || inline != c.inline {
			t.Errorf("ContentType(%q) = %q, %v; want %q, %v", c.name, ct, inline, c.ct, c.inline)
		}
	}
	if d := Disposition("sub/shot.png", true); d != `inline; filename=shot.png` {
		t.Errorf("Disposition = %q", d)
	}
	if d := Disposition("a b.bin", false); d != `attachment; filename="a b.bin"` {
		t.Errorf("Disposition = %q", d)
	}
}
