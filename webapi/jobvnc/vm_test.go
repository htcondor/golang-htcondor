package jobvnc

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/htcondor/golang-htcondor/webapi/jobssh"
)

const (
	testScratch = "/var/lib/condor/execute/slot2/dir_3786348/scratch"
	testUser    = "alice@example.edu"
	testJobUID  = 20001
	testQEMUUID = 107
)

// qemuArgv is a VM-universe job's QEMU as libvirt started it on an
// execute point (EL9, libvirt 10): the elements that matter are the
// ones observed there -- argv[0], -name, the disk's -blockdev naming the
// scratch directory, and -vnc -- with the rest of a typical command
// line around them.
func qemuArgv(scratch, name, vnc string) []string {
	argv := []string{
		"/usr/libexec/qemu-kvm",
		"-name", "guest=" + name + ",debug-threads=on",
		"-S",
		"-object", `{"qom-type":"secret","id":"masterKey0","format":"raw","file":"/var/lib/libvirt/qemu/domain-3-` + name + `/master-key.aes"}`,
		"-machine", "pc-q35-rhel9.4.0,usb=off,dump-guest-core=off,memory-backend=pc.ram,hpet=off,acpi=on",
		"-accel", "kvm",
		"-cpu", "host,migratable=on",
		"-m", "size=1048576k",
		"-smp", "1,sockets=1,cores=1,threads=1",
		"-uuid", "5f0c1b9e-2d3a-4c55-9a1e-7b2f0e6c8d41",
		"-no-user-config",
		"-nodefaults",
		"-blockdev", `{"driver":"file","filename":"` + scratch + `/fleet-vm.qcow2","node-name":"libvirt-1-storage","auto-read-only":true,"discard":"unmap"}`,
		"-blockdev", `{"node-name":"libvirt-1-format","read-only":false,"driver":"qcow2","file":"libvirt-1-storage"}`,
		"-device", `{"driver":"virtio-blk-pci","bus":"pci.3","addr":"0x0","drive":"libvirt-1-format","id":"virtio-disk0","bootindex":1}`,
		"-audiodev", `{"id":"audio1","driver":"none"}`,
	}
	if vnc != "" {
		argv = append(argv, "-vnc", vnc)
	}
	return append(argv,
		"-device", `{"driver":"VGA","id":"video0","vgamem_mb":16,"bus":"pcie.0","addr":"0x1"}`,
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"-msg", "timestamp=on",
	)
}

func testVMName() string { return VMName(testUser, 19, 0) }

func TestVMName(t *testing.T) {
	if got, want := testVMName(), "alice_example.edu_19.0"; got != want {
		t.Fatalf("VMName = %q, want %q", got, want)
	}
	if VMName("", 1, 0) != "" {
		t.Fatal("VMName with no user should be empty")
	}
}

func TestParseVNCOption(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    Endpoint
		wantErr error
		anyErr  bool
	}{
		{in: "127.0.0.1:0,audiodev=audio1", want: Endpoint{"tcp", "127.0.0.1:5900"}},
		{in: "127.0.0.1:1", want: Endpoint{"tcp", "127.0.0.1:5901"}},
		{in: ":2", want: Endpoint{"tcp", "127.0.0.1:5902"}},
		{in: "0.0.0.0:3", want: Endpoint{"tcp", "127.0.0.1:5903"}},
		{in: "localhost:4", want: Endpoint{"tcp", "127.0.0.1:5904"}},
		{in: "[::1]:5", want: Endpoint{"tcp", "[::1]:5905"}},
		{in: "[::]:6", want: Endpoint{"tcp", "[::1]:5906"}},
		{in: "vnc=127.0.0.1:7", want: Endpoint{"tcp", "127.0.0.1:5907"}},
		{in: "127.0.0.1:0,password=on,websocket=5700", want: Endpoint{"tcp", "127.0.0.1:5900"}},
		{in: "unix:/var/lib/libvirt/qemu/domain-3/vnc.sock,audiodev=audio1", want: Endpoint{"unix", "/var/lib/libvirt/qemu/domain-3/vnc.sock"}},
		{in: "vnc=unix:/run/a,,b.sock", want: Endpoint{"unix", "/run/a,b.sock"}},
		{in: "none", wantErr: ErrVMNoConsole},
		{in: "", wantErr: ErrVMNoConsole},
		{in: "127.0.0.1:0,reverse=on", wantErr: ErrVMNoConsole},
		{in: "192.0.2.10:0", anyErr: true},
		{in: "[2001:db8::1]:0", anyErr: true},
		{in: "example.org:0", anyErr: true},
		{in: "127.0.0.1:0,to=9", anyErr: true},
		{in: "unix:relative.sock", anyErr: true},
		{in: "unix:/" + strings.Repeat("x", 200), anyErr: true},
		{in: "127.0.0.1", anyErr: true},
		{in: "127.0.0.1:", anyErr: true},
		{in: "127.0.0.1:-1", anyErr: true},
		{in: "127.0.0.1:+1", anyErr: true},
		{in: "127.0.0.1:99999", anyErr: true},
		{in: "127.0.0.1:x", anyErr: true},
	} {
		got, err := ParseVNCOption(tc.in)
		switch {
		case tc.wantErr != nil:
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%q: err = %v, want %v", tc.in, err, tc.wantErr)
			}
		case tc.anyErr:
			if err == nil {
				t.Errorf("%q: = %v, want an error", tc.in, got)
			}
		default:
			if err != nil || got != tc.want {
				t.Errorf("%q: = %v, %v; want %v", tc.in, got, err, tc.want)
			}
		}
	}
}

func TestSplitCmdline(t *testing.T) {
	raw := []byte("/usr/libexec/qemu-kvm\x00-vnc\x00127.0.0.1:0,audiodev=audio1\x00\x00last\x00")
	got := SplitCmdline(raw)
	want := []string{"/usr/libexec/qemu-kvm", "-vnc", "127.0.0.1:0,audiodev=audio1", "", "last"}
	if fmt.Sprint(got) != fmt.Sprint(want) || len(got) != len(want) {
		t.Fatalf("SplitCmdline = %q, want %q", got, want)
	}
	if SplitCmdline(nil) != nil {
		t.Fatal("empty cmdline should give no argv")
	}
}

func testDiscovery(procs ...Process) *Discovery {
	return &Discovery{
		ScratchDirs: []string{testScratch},
		UID:         testJobUID,
		TrustedUIDs: []int{testQEMUUID},
		Processes:   procs,
	}
}

func TestFindConsole(t *testing.T) {
	ours := Process{PID: 4242, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "127.0.0.1:0,audiodev=audio1")}
	// Another job's VM on the same execute point.
	other := Process{PID: 4343, UID: testQEMUUID, Argv: qemuArgv(
		"/var/lib/condor/execute/slot3/dir_3790001/scratch", "bob_example.edu_7.0", "127.0.0.1:1,audiodev=audio1")}

	t.Run("the job's VM", func(t *testing.T) {
		ep, err := testDiscovery(other, ours).FindConsole(testVMName())
		if err != nil || ep != (Endpoint{"tcp", "127.0.0.1:5900"}) {
			t.Fatalf("FindConsole = %v, %v", ep, err)
		}
	})
	t.Run("without a VM name", func(t *testing.T) {
		ep, err := testDiscovery(other, ours).FindConsole("")
		if err != nil || ep.Address != "127.0.0.1:5900" {
			t.Fatalf("FindConsole = %v, %v", ep, err)
		}
	})
	t.Run("running as the job", func(t *testing.T) {
		p := ours
		p.UID = testJobUID
		if _, err := testDiscovery(p).FindConsole(testVMName()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("not started", func(t *testing.T) {
		if _, err := testDiscovery(other).FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("another user's look-alike", func(t *testing.T) {
		p := ours
		p.UID = 30000
		if _, err := testDiscovery(p).FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
		p.UID = -1
		if _, err := testDiscovery(p).FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("unknown UID: err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("another job's name", func(t *testing.T) {
		p := Process{PID: 1, UID: testQEMUUID, Argv: qemuArgv(testScratch, "bob_example.edu_7.0", "127.0.0.1:0")}
		if _, err := testDiscovery(p).FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("old-style -name", func(t *testing.T) {
		argv := qemuArgv(testScratch, testVMName(), "127.0.0.1:3")
		argv[2] = testVMName()
		ep, err := testDiscovery(Process{PID: 1, UID: testQEMUUID, Argv: argv}).FindConsole(testVMName())
		if err != nil || ep.Address != "127.0.0.1:5903" {
			t.Fatalf("FindConsole = %v, %v", ep, err)
		}
	})
	t.Run("not qemu", func(t *testing.T) {
		argv := qemuArgv(testScratch, testVMName(), "127.0.0.1:0")
		argv[0] = "/usr/bin/python3"
		if _, err := testDiscovery(Process{PID: 1, UID: testQEMUUID, Argv: argv}).FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("scratch directory is a prefix of another", func(t *testing.T) {
		d := testDiscovery(ours)
		d.ScratchDirs = []string{"/var/lib/condor/execute/slot2/dir_37"}
		if _, err := d.FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("resolved scratch directory", func(t *testing.T) {
		d := testDiscovery(ours)
		d.ScratchDirs = []string{"/execute/slot2/dir_3786348/scratch", testScratch + "/"}
		if _, err := d.FindConsole(testVMName()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("root is never a scratch directory", func(t *testing.T) {
		d := testDiscovery(ours)
		d.ScratchDirs = []string{"/", "", "relative"}
		if _, err := d.FindConsole(testVMName()); !errors.Is(err, ErrVMNotStarted) {
			t.Fatalf("err = %v, want ErrVMNotStarted", err)
		}
	})
	t.Run("no display", func(t *testing.T) {
		p := Process{PID: 1, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "")}
		if _, err := testDiscovery(p).FindConsole(testVMName()); !errors.Is(err, ErrVMNoConsole) {
			t.Fatalf("err = %v, want ErrVMNoConsole", err)
		}
	})
	t.Run("display on a public address", func(t *testing.T) {
		p := Process{PID: 1, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "192.0.2.10:0")}
		var ce *ConsoleError
		if _, err := testDiscovery(p).FindConsole(testVMName()); !errors.As(err, &ce) {
			t.Fatalf("err = %v, want a ConsoleError", err)
		}
	})
	t.Run("socket display", func(t *testing.T) {
		p := Process{PID: 1, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "unix:"+testScratch+"/vnc-qemu.sock")}
		ep, err := testDiscovery(p).FindConsole(testVMName())
		if err != nil || ep != (Endpoint{"unix", testScratch + "/vnc-qemu.sock"}) {
			t.Fatalf("FindConsole = %v, %v", ep, err)
		}
	})
	t.Run("two VMs disagree", func(t *testing.T) {
		second := Process{PID: 4244, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "127.0.0.1:9")}
		if _, err := testDiscovery(ours, second).FindConsole(testVMName()); !errors.Is(err, ErrVMAmbiguous) {
			t.Fatalf("err = %v, want ErrVMAmbiguous", err)
		}
		same := ours
		same.PID = 4245
		if _, err := testDiscovery(ours, same).FindConsole(testVMName()); err != nil {
			t.Fatalf("two processes with one display: %v", err)
		}
	})
}

// discoveryOutput renders what DiscoveryScript prints for procs.
func discoveryOutput(scratch []string, uid int, trusted []int, published bool, procs ...Process) []byte {
	var b bytes.Buffer
	for _, s := range scratch {
		fmt.Fprintf(&b, "scratch %s\n", s)
	}
	fmt.Fprintf(&b, "uid %d\n", uid)
	for _, t := range trusted {
		fmt.Fprintf(&b, "trusted %d\n", t)
	}
	if published {
		b.WriteString("published\n")
	}
	for _, p := range procs {
		fmt.Fprintf(&b, "proc %d %d %s\n", p.PID, p.UID, hex.EncodeToString([]byte(strings.Join(p.Argv, "\x00")+"\x00")))
	}
	return b.Bytes()
}

func TestParseDiscovery(t *testing.T) {
	ours := Process{PID: 4242, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "127.0.0.1:0,audiodev=audio1")}
	out := discoveryOutput([]string{testScratch, "/real" + testScratch}, testJobUID, []int{testQEMUUID}, false, ours)
	out = append(out, []byte("proc 1 x zz\nproc nonsense\nsomething else\n")...)
	d, err := ParseDiscovery(out)
	if err != nil {
		t.Fatal(err)
	}
	if d.UID != testJobUID || len(d.TrustedUIDs) != 1 || d.Published || len(d.ScratchDirs) != 2 {
		t.Fatalf("parsed %+v", d)
	}
	if len(d.Processes) != 1 || fmt.Sprint(d.Processes[0].Argv) != fmt.Sprint(ours.Argv) {
		t.Fatalf("processes %+v", d.Processes)
	}
	if ep, err := d.FindConsole(testVMName()); err != nil || ep.Address != "127.0.0.1:5900" {
		t.Fatalf("FindConsole = %v, %v", ep, err)
	}

	d, err = ParseDiscovery(discoveryOutput([]string{testScratch}, testJobUID, nil, true))
	if err != nil || !d.Published {
		t.Fatalf("published: %+v, %v", d, err)
	}
	if _, err := ParseDiscovery([]byte("Welcome to slot1@ep\n")); err == nil {
		t.Fatal("output with no scratch line should be refused")
	}
}

// TestDiscoveryScript runs the script under the local sh against a
// directory laid out as /proc is.
func TestDiscoveryScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	scratch := filepath.Join(root, "execute", "dir_1", "scratch")
	proc := filepath.Join(root, "proc")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	writeProc := func(pid int, argv []string, uid int) {
		dir := filepath.Join(proc, fmt.Sprint(pid))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(argv, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		status := fmt.Sprintf("Name:\tqemu-kvm\nUmask:\t0022\nState:\tS (sleeping)\nUid:\t%d\t%d\t%d\t%d\nGid:\t107\t107\t107\t107\n", uid, uid, uid, uid)
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeProc(4242, qemuArgv(scratch, testVMName(), "127.0.0.1:0,audiodev=audio1"), uid)
	writeProc(4343, qemuArgv("/elsewhere/scratch", "alice_x_1.0", "127.0.0.1:1"), uid)
	writeProc(1, []string{"/sbin/init", "splash"}, 0)
	// Not a process directory.
	if err := os.MkdirAll(filepath.Join(proc, "self"), 0o700); err != nil {
		t.Fatal(err)
	}

	run := func() *Discovery {
		t.Helper()
		cmd := exec.CommandContext(context.Background(), sh, "-s")
		cmd.Dir = scratch
		cmd.Env = append(os.Environ(), "_CONDOR_SCRATCH_DIR="+scratch)
		cmd.Stdin = strings.NewReader(discoveryScript(proc, VMSocketName))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("script: %v (stderr %s)", err, stderr.String())
		}
		d, err := ParseDiscovery(out)
		if err != nil {
			t.Fatalf("ParseDiscovery(%q): %v", out, err)
		}
		return d
	}

	d := run()
	if d.UID != uid || d.Published {
		t.Fatalf("parsed %+v", d)
	}
	if len(d.Processes) != 2 {
		t.Fatalf("want the two QEMU processes, got %+v", d.Processes)
	}
	ep, err := d.FindConsole(testVMName())
	if err != nil || ep != (Endpoint{"tcp", "127.0.0.1:5900"}) {
		t.Fatalf("FindConsole = %v, %v", ep, err)
	}

	if err := os.WriteFile(filepath.Join(scratch, VMSocketName+".path"), []byte("/tmp/x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := run(); !d.Published {
		t.Fatal("a published address should be reported")
	}
}

// fakeSession is a session that runs nothing: it records the command
// and the script it was sent, and answers with out.
type fakeSession struct {
	mu      sync.Mutex
	cmd     string
	stdin   bytes.Buffer
	out     []byte
	inR     *io.PipeReader
	inW     *io.PipeWriter
	outR    *io.PipeReader
	outW    *io.PipeWriter
	done    chan struct{}
	closed  bool
	waitErr error
}

func newFakeSession(out []byte) *fakeSession {
	s := &fakeSession{out: out, done: make(chan struct{})}
	s.inR, s.inW = io.Pipe()
	s.outR, s.outW = io.Pipe()
	return s
}

func (s *fakeSession) RequestPty(string, int, int, ssh.TerminalModes) error { return nil }
func (s *fakeSession) WindowChange(int, int) error                          { return nil }
func (s *fakeSession) Shell() error                                         { return errors.New("no shell") }
func (s *fakeSession) RequestSubsystem(string) error                        { return errors.New("no subsystem") }
func (s *fakeSession) Signal(ssh.Signal) error                              { return nil }
func (s *fakeSession) StdinPipe() (io.WriteCloser, error)                   { return s.inW, nil }
func (s *fakeSession) StdoutPipe() (io.Reader, error)                       { return s.outR, nil }
func (s *fakeSession) StderrPipe() (io.Reader, error)                       { return strings.NewReader(""), nil }
func (s *fakeSession) Start(cmd string) error {
	s.mu.Lock()
	s.cmd = cmd
	s.mu.Unlock()
	go func() {
		// Read the whole script before answering, as sh -s would.
		b, _ := io.ReadAll(s.inR)
		s.mu.Lock()
		s.stdin.Write(b)
		s.mu.Unlock()
		_, _ = s.outW.Write(s.out)
		_ = s.outW.Close()
		close(s.done)
	}()
	return nil
}
func (s *fakeSession) Wait() error { <-s.done; return s.waitErr }
func (s *fakeSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.inR.Close()
	_ = s.outW.Close()
	return nil
}

var _ jobssh.JobSession = (*fakeSession)(nil)

func TestSessionRunnerSendsScriptOnStdin(t *testing.T) {
	ours := Process{PID: 4242, UID: testQEMUUID, Argv: qemuArgv(testScratch, testVMName(), "127.0.0.1:0,audiodev=audio1")}
	sess := newFakeSession(discoveryOutput([]string{testScratch}, testJobUID, []int{testQEMUUID}, false, ours))
	released := 0
	run := SessionRunner(func(context.Context) (jobssh.JobSession, func(), error) {
		return sess, func() { released++ }, nil
	})
	d, err := Discover(context.Background(), run, VMSocketName)
	if err != nil {
		t.Fatal(err)
	}
	if sess.cmd != "sh -s" {
		t.Errorf("command = %q, want sh -s: the script goes on stdin, where ssh-to-job does not word-split it", sess.cmd)
	}
	if got := sess.stdin.String(); got != DiscoveryScript(VMSocketName) {
		t.Errorf("stdin was not the script:\n%s", got)
	}
	if released != 1 || !sess.closed {
		t.Errorf("released %d times, closed %v", released, sess.closed)
	}
	if ep, err := d.FindConsole(testVMName()); err != nil || ep.Address != "127.0.0.1:5900" {
		t.Fatalf("FindConsole = %v, %v", ep, err)
	}

	if _, err := Discover(context.Background(), run, "../vnc.sock"); err == nil {
		t.Fatal("a bad socket name should be refused before anything runs")
	}
}

func TestSessionRunnerFailure(t *testing.T) {
	sess := newFakeSession([]byte("scratch /x\n"))
	sess.waitErr = errors.New("exit status 1")
	run := SessionRunner(func(context.Context) (jobssh.JobSession, func(), error) { return sess, func() {}, nil })
	if _, err := Discover(context.Background(), run, VMSocketName); err == nil {
		t.Fatal("a failed script should be an error")
	}
	run = SessionRunner(func(context.Context) (jobssh.JobSession, func(), error) {
		return nil, nil, jobssh.ErrTooManySessions
	})
	if _, err := Discover(context.Background(), run, VMSocketName); !errors.Is(err, jobssh.ErrTooManySessions) {
		t.Fatalf("err = %v, want the opener's", err)
	}
}
