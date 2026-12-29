package jobfile

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// awkward is input that has broken one shell or another: newlines (a
// csh syntax error inside single quotes), '!' and '!#' (csh history),
// every kind of quote, backslashes, printf directives, expansions, glob
// and brace characters, control bytes and non-ASCII.
var awkward = []string{
	"",
	"plain",
	"two words",
	"cat <<'EOF'\nline one\n  'quoted' \"double\" $HOME `date`\nEOF\nprintf 'done\\n'",
	"echo a!b !# !! !$ ^x^y",
	`it's "quoted" \ \\ \n \134 %s %d %% %b`,
	"-n leading dash",
	"=cmd ~user ~/x {a,b} *.txt ?.x [ab] $(id) ${HOME} ; | & > < #",
	"tab\there\rcr\x01\x1f\x7f",
	"trailing newlines\n\n\n",
	"ünïcødé ✓ \xff\xfe",
	"_ __ _134 x_",
}

// shellsPresent returns the shells in names that exist here.
func shellsPresent(names ...string) []string {
	var out []string
	for _, n := range names {
		if _, err := os.Stat(n); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// loginShells are the login shells to hand commands to. A missing one
// is skipped: a machine without tcsh says nothing about tcsh.
var loginShells = shellsPresent("/bin/sh", "/bin/bash", "/bin/dash", "/bin/ksh", "/bin/zsh",
	"/bin/csh", "/bin/tcsh", "/usr/bin/tcsh", "/usr/bin/csh", "/usr/bin/fish", "/opt/homebrew/bin/fish")

// innerShells stand in for /bin/sh, which is dash on Debian, bash on
// Red Hat and macOS, and busybox ash in small images.
var innerShells = shellsPresent("/bin/sh", "/bin/dash", "/bin/bash", "/bin/ksh", "/bin/busybox")

// runLogin runs command the way a job's sshd does, under login, with
// /bin/sh in it replaced by inner.
func runLogin(t *testing.T, login, inner, command string, env ...string) (stdout, stderr string, code int) {
	t.Helper()
	if inner == "/bin/busybox" {
		inner = "/bin/busybox sh"
	}
	command = strings.Replace(command, "/bin/sh -c ", inner+" -c ", 1)
	c := exec.CommandContext(context.Background(), login, "-c", command) //nolint:gosec // the command under test
	c.Dir = t.TempDir()
	c.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok { //nolint:errorlint // only the type is asked
			t.Fatalf("%s: %v", login, err)
		}
	}
	return out.String(), errb.String(), c.ProcessState.ExitCode()
}

func TestScriptsAreLoginSafe(t *testing.T) {
	for name, s := range map[string]string{
		"prelude": decodePrelude, "read": script, "capture": stdoutScript, "cleanup": stdoutCleanupScript,
	} {
		if err := scriptIsLoginSafe(s); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whatever the caller supplies reaches the login shell as loginSafe
// characters; only the fixed script is quoted.
func TestLoginCommandEncodesEverythingItIsGiven(t *testing.T) {
	safe := regexp.MustCompile(`^[A-Za-z0-9./=_ -]*$`)
	for _, in := range awkward {
		cmd, err := loginCommand("true", in, in)
		if err != nil {
			t.Fatal(err)
		}
		_, args, ok := strings.Cut(cmd, "' sh ")
		if !ok || !safe.MatchString(args) {
			t.Errorf("%q encodes to %q", in, args)
		}
	}
	if _, err := loginCommand("true", "a\x00b"); err == nil {
		t.Error("a NUL byte was accepted")
	}
	if _, err := loginCommand("true", strings.Repeat("'", maxLoginCommand)); err == nil {
		t.Error("an over-long command was accepted")
	}
}

// Every argument comes out of dec as it went in, under every login shell
// and every /bin/sh present. The login shell only parses the string and
// /bin/sh only decodes it, so each is varied with the other held at
// /bin/sh.
func TestDecodeRoundTripsUnderEveryShell(t *testing.T) {
	t.Parallel()
	type pair struct{ login, inner string }
	var pairs []pair
	for _, login := range loginShells {
		pairs = append(pairs, pair{login, "/bin/sh"})
	}
	for _, inner := range innerShells {
		pairs = append(pairs, pair{"/bin/sh", inner})
	}
	for _, pr := range pairs {
		login, inner := pr.login, pr.inner
		{
			for _, in := range awkward {
				cmd, err := loginCommand(`dec "$1"; printf %s "$r"; printf .; dec "$2"; printf %s "$r"`, in, "second")
				if err != nil {
					t.Fatal(err)
				}
				out, stderr, code := runLogin(t, login, inner, cmd)
				if want := in + ".second"; out != want || code != 0 {
					t.Errorf("%s / %s: %q came back %q (exit %d, stderr %q)", login, inner, in, out, code, stderr)
				}
			}
		}
	}
}

// The same with no sed on the PATH: the builtin loop does the work.
func TestDecodeWithoutSed(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	for _, tool := range []string{"printf"} {
		if p, err := exec.LookPath(tool); err == nil {
			if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, inner := range innerShells {
		for _, in := range awkward {
			cmd, err := loginCommand(`dec "$1"; printf %s "$r"`, in)
			if err != nil {
				t.Fatal(err)
			}
			cmd = strings.Replace(cmd, "/bin/sh -c ", inner+" -c ", 1)
			if inner == "/bin/busybox" {
				continue // busybox finds its own sed
			}
			c := exec.CommandContext(context.Background(), inner, "-c", cmd) //nolint:gosec // the command under test
			c.Env = []string{"PATH=" + bin}
			out, err := c.Output()
			if err != nil || string(out) != in {
				t.Errorf("%s: %q came back %q (%v)", inner, in, out, err)
			}
		}
	}
}

// A url-mode capture of an awkward command, through every login shell:
// the command runs as written and its output is what is kept.
func TestStdoutCommandUnderEveryLoginShell(t *testing.T) {
	t.Parallel()
	cmd := "cat <<'EOF'\nhello 'world' \"q\" a!b !# $HOME \\ %s\nEOF\nprintf '%s\\n' \"it's\""
	want := "hello 'world' \"q\" a!b !# $HOME \\ %s\nit's\n"
	for _, login := range loginShells {
		scratch := t.TempDir()
		name := "00000000000000000001-ff.out"
		wrapped, err := StdoutCommand(cmd, name, 1000)
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, code := runLogin(t, login, "/bin/sh", wrapped, "_CONDOR_SCRATCH_DIR="+scratch, "SHELL=/bin/sh")
		c, err := ParseCapture(out)
		if err != nil || code != 0 || c.ExitCode != 0 {
			t.Errorf("%s: %+v %v exit %d, stderr %q", login, c, err, code, stderr)
			continue
		}
		got, err := os.ReadFile(filepath.Join(scratch, StdoutPath(name))) //nolint:gosec // the test's own temporary directory
		if err != nil || string(got) != want {
			t.Errorf("%s: captured %q (%v), want %q", login, got, err, want)
		}
	}
}

// A long command -- a script in a heredoc -- goes through tcsh too.
func TestStdoutCommandLongCommand(t *testing.T) {
	t.Parallel()
	line := "echo 'a line with \"quotes\" and $dollars and a!bang'\n"
	cmd := "cat <<'EOF'\n" + strings.Repeat(line, 600) + "EOF"
	for _, login := range loginShells {
		scratch := t.TempDir()
		name := "00000000000000000001-gg.out"
		wrapped, err := StdoutCommand(cmd, name, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, _ := runLogin(t, login, "/bin/sh", wrapped, "_CONDOR_SCRATCH_DIR="+scratch, "SHELL=/bin/sh")
		c, err := ParseCapture(out)
		if err != nil || c.Size != int64(600*len(line)) {
			t.Errorf("%s: %+v %v, stderr %.200q", login, c, err, stderr)
		}
	}
	if _, err := StdoutCommand(strings.Repeat("'", maxLoginCommand), "00000000000000000001-gg.out", 10); err == nil ||
		!strings.Contains(err.Error(), "too long") {
		t.Errorf("an over-long command: %v", err)
	}
}

// The command runs under $SHELL, as inline mode's does, and under
// /bin/sh when $SHELL names nothing that runs.
func TestStdoutCommandRunsUnderTheAccountShell(t *testing.T) {
	t.Parallel()
	for shell, want := range map[string]string{
		"/bin/bash":          "/bin/bash",
		"/no/such/shell":     "/bin/sh",
		"/etc/passwd-is-not": "/bin/sh",
	} {
		if want == "/bin/bash" && len(shellsPresent(shell)) == 0 {
			continue
		}
		scratch := t.TempDir()
		name := "00000000000000000001-hh.out"
		wrapped, err := StdoutCommand(`echo "$0"`, name, 100)
		if err != nil {
			t.Fatal(err)
		}
		out, stderr, _ := runLogin(t, "/bin/sh", "/bin/sh", wrapped, "_CONDOR_SCRATCH_DIR="+scratch, "SHELL="+shell)
		if _, err := ParseCapture(out); err != nil {
			t.Errorf("SHELL=%q: %v, stderr %q", shell, err, stderr)
			continue
		}
		got, _ := os.ReadFile(filepath.Join(scratch, StdoutPath(name))) //nolint:gosec // the test's own temporary directory
		if strings.TrimSpace(string(got)) != want {
			t.Errorf("SHELL=%q ran under %q, want %q", shell, got, want)
		}
	}
}

// A file whose name is awkward is read through every login shell.
func TestCommandUnderEveryLoginShell(t *testing.T) {
	t.Parallel()
	names := []string{"it's here.png", `dollar $HOME.txt`, "back\\slash.txt", "quote\"d.txt", "per%cent s.txt", "-dash.txt"}
	for _, login := range loginShells {
		scratch := t.TempDir()
		for _, n := range names {
			if err := os.WriteFile(filepath.Join(scratch, n), []byte(n), 0o600); err != nil {
				t.Fatal(err)
			}
			rel, err := CleanPath(n)
			if err != nil {
				t.Fatal(err)
			}
			out, stderr, _ := runLogin(t, login, "/bin/sh", Command(rel, 1000, true), "_CONDOR_SCRATCH_DIR="+scratch)
			size, err := ParseOutput(out, rel, 1000)
			if err != nil || size != int64(len(n)) || !strings.HasSuffix(out, n) {
				t.Errorf("%s: %q: size %d, %v, out %q, stderr %q", login, n, size, err, out, stderr)
			}
		}
	}
}
