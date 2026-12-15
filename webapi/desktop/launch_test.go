package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/appjob"
)

// The launcher is a shell script, so these tests run it under /bin/sh
// with stand-ins for vncserver and friends on PATH. Whether it brings
// up a real desktop was checked by running it in a TurboVNC image; what
// is checked here is every decision it makes before and after that.

// shortScratch makes a scratch directory with a short path: t.TempDir()
// on macOS is deep enough to trip the launcher's own sun_path check.
func shortScratch(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "dsk")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// writeExe writes an executable script into dir.
func writeExe(t *testing.T, dir, name, body string) {
	t.Helper()
	//nolint:gosec // G306: a stand-in program, so executable
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

// fakeTurboVNC puts a vncserver on a fresh PATH directory that records
// its arguments, $HOME and $USER, creates the socket file it was told
// to listen on, and then sleeps for lifetime (or exits at once for 0).
// Its text says TurboVNC, which is how the launcher tells it apart.
func fakeTurboVNC(t *testing.T, record string, lifetime int) string {
	t.Helper()
	dir := t.TempDir()
	writeExe(t, dir, "vncserver", fmt.Sprintf(`# TurboVNC stand-in
printf '%%s\n' "$@" > %[1]q
printf 'HOME=%%s\nUSER=%%s\n' "$HOME" "$USER" >> %[1]q
prev=""
for a in "$@"; do
	case "$prev" in -rfbunixpath) : > "$a" ;; esac
	prev="$a"
done
[ %[2]d -eq 0 ] || exec sleep %[2]d >/dev/null 2>&1
exit 0
`, record, lifetime))
	// A desktop session to find; xterm is the one every list ends with.
	writeExe(t, dir, "xfce4-session", "exit 0\n")
	return dir
}

type run struct {
	out    string
	err    error
	exited bool
}

// runLauncher writes the launcher into scratch and runs it for at most
// wait, with bin first on PATH and env added.
func runLauncher(t *testing.T, a ScriptArgs, scratch, bin string, wait time.Duration, env ...string) run {
	t.Helper()
	if a.PollSeconds == 0 {
		a.PollSeconds = 1
	}
	path := filepath.Join(scratch, ExecutableName)
	//nolint:gosec // G306: the launcher is the job's executable; running it is the test
	if err := os.WriteFile(path, []byte(LaunchScript(a)), 0o700); err != nil {
		t.Fatalf("write script: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	//nolint:gosec // G204: running the generated script is the point
	cmd := exec.CommandContext(ctx, "/bin/sh", path)
	// Killing the shell does not close the pipes a background child
	// inherited; without this the read waits out the child's sleep.
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = scratch
	cmd.Env = append(os.Environ(),
		"_CONDOR_SCRATCH_DIR="+scratch,
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return run{out: string(out), err: err, exited: false}
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return run{out: string(out), err: err, exited: true}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a path this test created
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func valueAfter(lines []string, flag string) string {
	for i := 0; i < len(lines)-1; i++ {
		if lines[i] == flag {
			return lines[i+1]
		}
	}
	return ""
}

func hasLine(lines []string, want string) bool {
	for _, l := range lines {
		if l == want {
			return true
		}
	}
	return false
}

func TestLaunchScriptParses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-n")
	cmd.Stdin = strings.NewReader(LaunchScript(ScriptArgs{}))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("/bin/sh cannot parse the launcher: %v\n%s", err, out)
	}
}

func TestLaunchScriptCarriesItsTiming(t *testing.T) {
	if s := LaunchScript(ScriptArgs{IdleGraceSeconds: 42, PollSeconds: 7}); !strings.Contains(s, "IDLE_GRACE=42") || !strings.Contains(s, "POLL=7") {
		t.Error("the configured timing did not reach the script")
	}
	if s := LaunchScript(ScriptArgs{}); !strings.Contains(s, "IDLE_GRACE=900") || !strings.Contains(s, "POLL=30") {
		t.Error("the defaults did not reach the script")
	}
}

// The RFB server is TurboVNC on a socket in the sandbox, with no VNC
// authentication: the socket's permissions are the authorization, so
// it must be created under umask 077.
func TestStartsTurboVNCOnAScratchSocket(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	record := filepath.Join(t.TempDir(), "argv")
	bin := fakeTurboVNC(t, record, 30)

	r := runLauncher(t, ScriptArgs{}, scratch, bin, 3*time.Second)
	if r.exited {
		t.Fatalf("the launcher ended while its desktop was running: %v\n%s", r.err, r.out)
	}
	args := readLines(t, record)
	sock := filepath.Join(scratch, SocketName)
	if v := valueAfter(args, "-rfbunixpath"); v != sock {
		t.Errorf("-rfbunixpath = %q, want %q (args %q)", v, sock, args)
	}
	if v := valueAfter(args, "-SecurityTypes"); v != "None" {
		t.Errorf("-SecurityTypes = %q, want None", v)
	}
	if !hasLine(args, "-fg") {
		t.Errorf("args %q lack -fg; the desktop ending would not end the job", args)
	}
	// TurboVNC refuses -rfbport -1 alongside -rfbunixpath.
	if hasLine(args, "-rfbport") {
		t.Errorf("args %q pass -rfbport", args)
	}
	info, err := os.Stat(sock)
	if err != nil {
		t.Fatalf("socket was not created: %v", err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		t.Errorf("socket mode is %04o; group and other must have no access", perm)
	}
	published, err := os.ReadFile(filepath.Join(scratch, SocketName+".path")) //nolint:gosec // G304: test's own dir
	if err != nil || string(published) != sock {
		t.Errorf("published address = %q (%v), want %q", published, err, sock)
	}

	// The generated xstartup starts the session the image has.
	xs := valueAfter(args, "-xstartup")
	xs = strings.Trim(xs, "'")
	b, err := os.ReadFile(xs) //nolint:gosec // G304: the launcher's own file in the test's scratch
	if err != nil {
		t.Fatalf("read xstartup %q: %v", xs, err)
	}
	if !strings.Contains(string(b), "exec ") || !strings.Contains(string(b), "xfce4-session") {
		t.Errorf("xstartup does not start the session:\n%s", b)
	}
}

func TestWorksInADeepSandbox(t *testing.T) {
	t.Parallel()
	base := shortScratch(t)
	deep := filepath.Join(base, strings.Repeat("glide_dir/", 12), "execute", "dir_9")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	record := filepath.Join(t.TempDir(), "argv")
	bin := fakeTurboVNC(t, record, 30)

	r := runLauncher(t, ScriptArgs{}, deep, bin, 3*time.Second)
	if r.exited {
		t.Fatalf("the launcher refused a deep sandbox: %v\n%s", r.err, r.out)
	}
	published, err := os.ReadFile(filepath.Join(deep, SocketName+".path")) //nolint:gosec // G304: test's own dir
	if err != nil {
		t.Fatalf("no published address: %v\n%s", err, r.out)
	}
	addr := string(published)
	if len(addr) > appjob.MaxSocketPath || strings.HasPrefix(addr, deep) {
		t.Errorf("published address %q is not a short one outside the sandbox", addr)
	}
	if v := valueAfter(readLines(t, record), "-rfbunixpath"); v != addr {
		t.Errorf("vncserver was told %q but the job published %q", v, addr)
	}
	// The launcher stays alive, so it removes the directory when the
	// desktop ends; here the test was what ended it.
	sockDir := filepath.Dir(addr)
	t.Cleanup(func() {
		//nolint:gosec // G703: the directory of the address the launcher published for this test
		_ = os.RemoveAll(sockDir)
	})
}

func TestRefusesAVNCServerThatIsNotTurboVNC(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	bin := t.TempDir()
	writeExe(t, bin, "vncserver", "# TigerVNC\nexit 0\n")
	r := runLauncher(t, ScriptArgs{}, scratch, bin, 10*time.Second)
	if !r.exited || r.err == nil {
		t.Fatalf("the launcher accepted a VNC server that is not TurboVNC:\n%s", r.out)
	}
	if !strings.Contains(r.out, "is not TurboVNC") {
		t.Errorf("output does not say why:\n%s", r.out)
	}
}

func TestRefusesAnImageWithoutTurboVNC(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/opt/TurboVNC/bin/vncserver"); err == nil {
		t.Skip("TurboVNC is installed on this machine")
	}
	if _, err := exec.LookPath("vncserver"); err == nil {
		t.Skip("a vncserver is on this machine's PATH")
	}
	scratch := shortScratch(t)
	r := runLauncher(t, ScriptArgs{}, scratch, t.TempDir(), 10*time.Second)
	if !r.exited || r.err == nil {
		t.Fatalf("the launcher started with no VNC server:\n%s", r.out)
	}
	if !strings.Contains(r.out, "has no TurboVNC") {
		t.Errorf("output does not say why:\n%s", r.out)
	}
}

// fakeNoPasswd puts an id on PATH that behaves as it does for a UID with
// no passwd entry.
func fakeNoPasswd(t *testing.T, dir string) {
	t.Helper()
	writeExe(t, dir, "id", `case "$1" in
-u | -g) echo 22537 ;;
*) echo "id: cannot find name for user ID 22537" >&2; exit 1 ;;
esac
`)
}

// Docker adds no passwd entry for the job's UID and Apptainer does. With
// no nss_wrapper in the image to supply one, the refusal names that,
// rather than leaving D-Bus to fail somewhere inside the desktop.
func TestRefusesNoPasswdEntryWithoutNSSWrapper(t *testing.T) {
	t.Parallel()
	for _, g := range []string{"/usr/lib/*/libnss_wrapper.so", "/usr/lib64/libnss_wrapper.so", "/usr/lib/libnss_wrapper.so"} {
		if m, _ := filepath.Glob(g); len(m) > 0 {
			t.Skip("this machine has nss_wrapper, so the launcher would use it")
		}
	}
	scratch := shortScratch(t)
	bin := fakeTurboVNC(t, filepath.Join(t.TempDir(), "argv"), 0)
	fakeNoPasswd(t, bin)
	r := runLauncher(t, ScriptArgs{}, scratch, bin, 10*time.Second)
	if !r.exited || r.err == nil {
		t.Fatalf("the launcher went ahead with no passwd entry:\n%s", r.out)
	}
	for _, want := range []string{"no entry", "Apptainer", "Docker"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("refusal does not mention %q:\n%s", want, r.out)
		}
	}
}

// A HOME that is missing or unwritable falls back to the scratch
// directory; a usable one is kept, so state in a mounted home persists.
func TestHome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		home func(t *testing.T) string
		want func(scratch, home string) string
	}{
		{"missing", func(*testing.T) string { return "/nonexistent-home" }, func(s, _ string) string { return s }},
		{"usable", shortScratch, func(_, h string) string { return h }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			scratch := shortScratch(t)
			home := tc.home(t)
			record := filepath.Join(t.TempDir(), "argv")
			bin := fakeTurboVNC(t, record, 30)
			r := runLauncher(t, ScriptArgs{}, scratch, bin, 3*time.Second, "HOME="+home)
			if r.exited {
				t.Fatalf("launcher ended: %v\n%s", r.err, r.out)
			}
			want := "HOME=" + tc.want(scratch, home)
			if !hasLine(readLines(t, record), want) {
				t.Errorf("vncserver saw %q, want %s", readLines(t, record), want)
			}
		})
	}
}

// A user's own ~/.vnc/xstartup is what the desktop runs, even when it
// is not executable.
func TestUsesTheUsersXstartup(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	home := shortScratch(t)
	if err := os.MkdirAll(filepath.Join(home, ".vnc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".vnc", "xstartup"), []byte("exec twm\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(t.TempDir(), "argv")
	bin := fakeTurboVNC(t, record, 30)
	r := runLauncher(t, ScriptArgs{}, scratch, bin, 3*time.Second, "HOME="+home)
	if r.exited {
		t.Fatalf("launcher ended: %v\n%s", r.err, r.out)
	}
	xs := valueAfter(readLines(t, record), "-xstartup")
	b, err := os.ReadFile(strings.Trim(xs, "'")) //nolint:gosec // G304: the launcher's file in the test's scratch
	if err != nil {
		t.Fatal(err)
	}
	want := "exec /bin/sh '" + filepath.Join(home, ".vnc", "xstartup") + "'"
	if !strings.Contains(string(b), want) {
		t.Errorf("xstartup does not run the user's:\nwant %s\ngot\n%s", want, b)
	}
}

// A desktop that dies at once, before anybody has looked at it, is what
// losing a race with another desktop on the node looks like, and is
// started again. Not forever: a desktop that cannot start ends the job.
func TestRestartsADesktopThatDiesAtStartup(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	bin := fakeTurboVNC(t, filepath.Join(t.TempDir(), "argv"), 0)
	r := runLauncher(t, ScriptArgs{}, scratch, bin, 20*time.Second)
	if !r.exited {
		t.Fatalf("the launcher kept restarting a desktop that never starts:\n%s", r.out)
	}
	if n := strings.Count(r.out, "starting it again"); n != maxStartAttempts-1 {
		t.Errorf("restarted %d times, want %d:\n%s", n, maxStartAttempts-1, r.out)
	}
}

func TestBatchNameRoundTrip(t *testing.T) {
	got, ok := SessionIDFromBatchName(BatchName("abc"))
	if !ok || got != "abc" {
		t.Errorf("round trip gave (%q, %v)", got, ok)
	}
	for _, bad := range []string{"", BatchPrefix, "htcondor-api-vscode-abc"} {
		if _, ok := SessionIDFromBatchName(bad); ok {
			t.Errorf("SessionIDFromBatchName(%q) claimed a desktop", bad)
		}
	}
}

func TestBuildSubmitFile(t *testing.T) {
	out, err := BuildSubmitFile(SubmitArgs{
		SessionID:         "s1",
		Image:             "osdf:///chtc/staging/b/x/qgis.sif",
		Cpus:              2,
		MemoryMB:          8192,
		MaxLifetime:       time.Hour,
		CallerSubmitLines: "+WantGPU = true",
		ExtraSubmitLines:  "accounting_group = interactive",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"universe = container",
		"container_image = osdf:///chtc/staging/b/x/qgis.sif",
		"executable = " + ExecutableName,
		"docker_override_entrypoint = true",
		"batch_name = " + BatchName("s1"),
		`+HTCondorAPIApp = "desktop"`,
		// The job page finds the desktop by this.
		`+VNCSocket = "` + SocketName + `"`,
		"periodic_remove = (time() - JobStartDate) > 3600",
		"request_memory = 8192",
		"queue",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("submit file lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "accounting_group") < strings.Index(out, "+WantGPU") {
		t.Error("operator submit lines must come after the caller's")
	}
	if _, err := BuildSubmitFile(SubmitArgs{SessionID: "s1"}); !errors.Is(err, appjob.ErrNoImage) {
		t.Errorf("no image: err = %v, want ErrNoImage", err)
	}
}
