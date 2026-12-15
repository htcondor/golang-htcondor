package desktop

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
)

// The functions under test are cut out of the generated script and run
// against a directory shaped like /proc, rather than reimplemented here:
// a copy in the test would drift from the script that ships.

// scriptFunctions returns the generated script from the definition of
// PROC_ROOT up to the start of the idle watchdog's main loop: every
// helper, none of the side effects.
func scriptFunctions(t *testing.T) string {
	t.Helper()
	s := LaunchScript(ScriptArgs{})
	start := strings.Index(s, "PROC_ROOT=")
	end := strings.Index(s, "# condor_rm and vacate signal the job")
	if start < 0 || end < 0 || end <= start {
		t.Fatal("could not find the helper functions in the generated script")
	}
	// Leave out the parts of that range that act rather than define.
	body := s[start:end]
	for _, cut := range []struct{ from, to string }{
		{"if [ -z \"${HOME:-}\" ]", "# A short private directory"},
		{"if ! id -un >/dev/null 2>&1; then", "# Every listening ICE socket"},
	} {
		i := strings.Index(body, cut.from)
		j := strings.Index(body, cut.to)
		if i < 0 || j < 0 || j < i {
			t.Fatalf("could not cut %q..%q out of the script", cut.from, cut.to)
		}
		body = body[:i] + body[j:]
	}
	return body
}

// runShell runs the helpers and then tail, with PROC_ROOT at proc and
// SOCK at the package's test socket, and returns its standard output and error.
func runShell(t *testing.T, proc, tail string) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh")
	cmd.Stdin = strings.NewReader("set -eu\nSOCK=" + sock + "\nSOCKDIR=\nSCRATCH=/nonexistent\n" + scriptFunctions(t) + "\n" + tail + "\n")
	cmd.Env = append(os.Environ(), "DESKTOP_WATCHDOG_PROC="+proc)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("shell failed: %v\nstderr: %s", err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), stderr.String()
}

// fakeProcess is one /proc/<pid>: its command line and the socket
// inodes its descriptors point at.
type fakeProcess struct {
	cmdline []string
	sockets []int
}

// fakeProc writes a /proc-shaped directory: net/unix with the given
// lines after the real header, and one directory per process.
func fakeProc(t *testing.T, unixLines []string, procs map[int]fakeProcess) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "net"), 0o750); err != nil {
		t.Fatal(err)
	}
	table := "Num       RefCount Protocol Flags    Type St Inode Path\n" + strings.Join(unixLines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, "net", "unix"), []byte(table), 0o600); err != nil {
		t.Fatal(err)
	}
	for pid, p := range procs {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o750); err != nil {
			t.Fatal(err)
		}
		cmdline := strings.Join(p.cmdline, "\x00") + "\x00"
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(cmdline), 0o600); err != nil {
			t.Fatal(err)
		}
		for i, inode := range p.sockets {
			// Dangling, as a real socket link is: readlink is all that
			// is asked of it.
			if err := os.Symlink(fmt.Sprintf("socket:[%d]", inode), filepath.Join(dir, "fd", strconv.Itoa(i+3))); err != nil {
				t.Fatal(err)
			}
		}
	}
	return root
}

// unixLine is one /proc/net/unix row, in the kernel's layout. st is 01
// for a listener and 03 for a connected socket.
func unixLine(st string, inode int, path string) string {
	flags := "00000000"
	if st == "01" {
		flags = "00010000"
	}
	return fmt.Sprintf("0000000000000000: 00000002 00000000 %s 0001 %s %d %s", flags, st, inode, path)
}

const sock = "/tmp/scr/dir_1/desktop.sock"

// The rows below are as TurboVNC 3.3.2's Xvnc produced them, measured
// with one viewer connected over the RFB socket: the listener at 01,
// the accepted connection at 03, both under the socket's path, and the
// accepted connection's inode among Xvnc's descriptors.
func xvnc(sockets ...int) fakeProcess {
	return fakeProcess{
		cmdline: []string{"/opt/TurboVNC/bin/Xvnc", ":1", "-desktop", "TurboVNC: host:1 (jovyan)",
			"-auth", "/home/jovyan/.Xauthority", "-geometry", "1280x800",
			"-securitytypes", "None", "-rfbport", "5901", "-rfbunixpath", sock},
		sockets: sockets,
	}
}

func TestViewerCount(t *testing.T) {
	// vncserver's own command line names the socket too; it is not the
	// process whose descriptors count.
	vncserver := fakeProcess{cmdline: []string{"/usr/bin/perl", "/opt/TurboVNC/bin/vncserver", "-fg", "-rfbunixpath", sock}, sockets: []int{900}}
	for _, tc := range []struct {
		name  string
		lines []string
		procs map[int]fakeProcess
		want  string
	}{
		{
			name:  "listening, nobody connected",
			lines: []string{unixLine("01", 100, sock), unixLine("01", 101, "@/tmp/.X11-unix/X1")},
			procs: map[int]fakeProcess{18: xvnc(100, 101), 9: vncserver},
			want:  "0",
		},
		{
			name: "one viewer",
			lines: []string{unixLine("01", 100, sock), unixLine("03", 200, sock),
				unixLine("03", 201, "@/tmp/.X11-unix/X1")},
			procs: map[int]fakeProcess{18: xvnc(100, 200, 201), 9: vncserver},
			want:  "1",
		},
		{
			name:  "two viewers",
			lines: []string{unixLine("01", 100, sock), unixLine("03", 200, sock), unixLine("03", 202, sock)},
			procs: map[int]fakeProcess{18: xvnc(100, 200, 202)},
			want:  "2",
		},
		{
			// Another job's desktop in this network namespace, with its
			// own /tmp and the same PID, has a socket at the same path.
			// /proc/net/unix lists it; Xvnc's descriptors do not.
			name:  "another job's viewer at the same path",
			lines: []string{unixLine("01", 100, sock), unixLine("01", 300, sock), unixLine("03", 301, sock)},
			procs: map[int]fakeProcess{18: xvnc(100)},
			want:  "0",
		},
		{
			// With no Xvnc to be found, the path alone decides.
			name:  "no Xvnc found",
			lines: []string{unixLine("01", 100, sock), unixLine("03", 200, sock)},
			procs: map[int]fakeProcess{9: vncserver},
			want:  "1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := runShell(t, fakeProc(t, tc.lines, tc.procs), "viewer_count")
			if got != tc.want {
				t.Errorf("viewer_count = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestICEPIDs(t *testing.T) {
	root := fakeProc(t, []string{
		unixLine("01", 1, "@/tmp/.ICE-unix/26"),
		unixLine("01", 2, "/tmp/.ICE-unix/26"),
		unixLine("03", 3, "@/tmp/.ICE-unix/26"),
		unixLine("01", 4, "@/tmp/.ICE-unix/140"),
		unixLine("01", 5, "@/tmp/.X11-unix/X1"),
	}, nil)
	got, _ := runShell(t, root, "ice_pids")
	if got != "26 140" {
		t.Errorf("ice_pids = %q, want the two abstract listeners, \"26 140\"", got)
	}
}

// Another desktop's ICE listener a little ahead of the next PID is
// stepped over: without that, this desktop's session manager can land
// on the same PID and die at startup.
func TestSkipsPastAnotherDesktopsICEListener(t *testing.T) {
	probe, _ := runShell(t, fakeProc(t, nil, nil), "sh -c 'echo $$'")
	next, err := strconv.Atoi(probe)
	if err != nil {
		t.Fatalf("probe: %q", probe)
	}
	ahead := next + 50
	root := fakeProc(t, []string{unixLine("01", 1, fmt.Sprintf("@/tmp/.ICE-unix/%d", ahead))}, nil)
	after, stderr := runShell(t, root, "skip_ice_pids; sh -c 'echo $$'")
	n, err := strconv.Atoi(after)
	if err != nil {
		t.Fatalf("after: %q", after)
	}
	if n <= ahead && n > ahead-icePIDWindow {
		t.Errorf("next PID is %d, within %d of the ICE listener at %d", n, icePIDWindow, ahead)
	}
	if !strings.Contains(stderr, "skipped") {
		t.Errorf("it did not say it skipped anything: %q", stderr)
	}
}

// longRunningVNC stands in for a vncserver whose desktop keeps running.
func longRunningVNC(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeExe(t, dir, "vncserver", "# TurboVNC stand-in\nexec sleep 30 >/dev/null 2>&1\n")
	writeExe(t, dir, "xfce4-session", "exit 0\n")
	return dir
}

// runWatchdog runs the launcher against a fake /proc for at most wait.
func runWatchdog(t *testing.T, scratch, proc string, wait time.Duration) run {
	t.Helper()
	return runLauncher(t, ScriptArgs{PollSeconds: 1, IdleGraceSeconds: 1}, scratch, longRunningVNC(t), wait,
		"DESKTOP_WATCHDOG_PROC="+proc)
}

// The safety property: a desktop nobody has opened yet is not reaped,
// however long it waits. Probes that connect and close at once are not
// viewers either; at one-minute-ish polling they are never seen.
func TestDoesNotReapADesktopNobodyOpened(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	path := filepath.Join(scratch, SocketName)
	root := fakeProc(t, []string{unixLine("01", 100, path)}, nil)
	if r := runWatchdog(t, scratch, root, 6*time.Second); r.exited {
		t.Errorf("the watchdog reaped a desktop that was never opened:\n%s", r.out)
	}
}

// And the property it exists for: once a viewer has connected and gone,
// the desktop ends after the grace period.
func TestReapsOnceTheViewerHasGone(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	path := filepath.Join(scratch, SocketName)
	root := fakeProc(t, []string{unixLine("01", 100, path), unixLine("03", 200, path)}, nil)
	go func() {
		time.Sleep(3 * time.Second)
		table := "Num       RefCount Protocol Flags    Type St Inode Path\n" + unixLine("01", 100, path) + "\n"
		_ = os.WriteFile(filepath.Join(root, "net", "unix"), []byte(table), 0o600)
	}()
	r := runWatchdog(t, scratch, root, 20*time.Second)
	if !r.exited {
		t.Fatalf("the watchdog did not end a desktop whose viewer had gone:\n%s", r.out)
	}
	if !strings.Contains(r.out, "shutting the session down") {
		t.Errorf("it exited without saying why:\n%s", r.out)
	}
}

// A viewer that stays keeps the desktop.
func TestKeepsADesktopWithAViewer(t *testing.T) {
	t.Parallel()
	scratch := shortScratch(t)
	path := filepath.Join(scratch, SocketName)
	root := fakeProc(t, []string{unixLine("01", 100, path), unixLine("03", 200, path)}, nil)
	if r := runWatchdog(t, scratch, root, 6*time.Second); r.exited {
		t.Errorf("the watchdog ended a desktop somebody was looking at:\n%s", r.out)
	}
}
