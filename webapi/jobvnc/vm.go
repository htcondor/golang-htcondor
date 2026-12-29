package jobvnc

// The console of a VM-universe job.
//
// With vm_vnc = true, an execute point gives the job's VM a VNC
// console. Where HTCondor puts that console on a socket in the job's
// scratch directory and publishes it as VMSocketName, the job is
// reached like any other job that declares a socket. Where it does
// not, the console listens on the execute point's loopback, on a port
// the virtualization layer picks and nothing reports. That port is
// read from the VM's own command line, which names the job's scratch
// directory (its disks are there), and reached over the job's
// ssh-to-job transport.
//
// Which of the two applies is decided per connection, from what the
// job's sandbox shows at that moment: a published socket wins, and the
// command line is read only when there is none. A port is never
// remembered between connections, since one VM's port can be another's
// once the first has exited.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"strconv"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/jobssh"
)

// VMUniverse is JobUniverse for a VM-universe job.
const VMUniverse = 13

// VMSocketName is the socket an execute point publishes a VM's console
// on, when it publishes one.
const VMSocketName = "vnc.sock"

// VMConsoleAttr is the job attribute vm_vnc sets.
const VMConsoleAttr = "JobVMVNCConsole"

// Endpoint is where a VM's console listens on the execute point.
type Endpoint struct {
	// Network is "tcp" or "unix".
	Network string
	// Address is host:port for tcp and an absolute path for unix.
	Address string
}

func (e Endpoint) String() string { return e.Network + ":" + e.Address }

// VMName is the name HTCondor gives a VM-universe job's VM: the job's
// User with each '@' as '_', then "_<cluster>.<proc>"
// (create_name_for_VM).
func VMName(user string, cluster, proc int) string {
	if user == "" {
		return ""
	}
	return fmt.Sprintf("%s_%d.%d", strings.ReplaceAll(user, "@", "_"), cluster, proc)
}

// The reasons a VM's console cannot be found. Their text is shown to
// the person waiting for the desktop.
var (
	ErrVMNotStarted = errors.New("the virtual machine has not started yet")
	ErrVMNoConsole  = errors.New("the virtual machine has no display; it needs vm_vnc = true")
	ErrVMAmbiguous  = errors.New("more than one virtual machine matches this job")
)

// ConsoleError is a console option this package will not connect to.
type ConsoleError struct{ Detail string }

func (e *ConsoleError) Error() string { return e.Detail }

// maxUnixSocketPath is sun_path less its terminating NUL on Linux.
const maxUnixSocketPath = 107

// vncBasePort is the TCP port of VNC display 0.
const vncBasePort = 5900

// ParseVNCOption reads the value of the -vnc option of a VM's command
// line (or of -display vnc=...): "host:display[,opt...]" or
// "unix:path[,opt...]".
//
// Only the execute point's own loopback is accepted. A wildcard
// address is taken as loopback, since that is where a listener on it
// is reachable from; a specific address that is not loopback is
// refused rather than dialled.
func ParseVNCOption(value string) (Endpoint, error) {
	opts := splitQEMUOpts(value)
	first := strings.TrimPrefix(opts[0], "vnc=")
	for _, o := range opts[1:] {
		switch {
		case o == "reverse" || o == "reverse=on" || o == "reverse=true" || o == "reverse=yes":
			// The VM connects out to a viewer; nothing listens.
			return Endpoint{}, ErrVMNoConsole
		case strings.HasPrefix(o, "to="):
			// The port is the first free one from display to "to":
			// which one was taken is not on the command line.
			return Endpoint{}, &ConsoleError{Detail: "the virtual machine's display port is not fixed (" + o + ")"}
		}
	}
	if first == "" || first == "none" {
		return Endpoint{}, ErrVMNoConsole
	}
	if p, ok := strings.CutPrefix(first, "unix:"); ok {
		if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || len(p) > maxUnixSocketPath {
			return Endpoint{}, &ConsoleError{Detail: fmt.Sprintf("the virtual machine's display socket %q is not usable", p)}
		}
		return Endpoint{Network: "unix", Address: path.Clean(p)}, nil
	}

	i := strings.LastIndex(first, ":")
	if i < 0 {
		return Endpoint{}, &ConsoleError{Detail: fmt.Sprintf("the virtual machine's display %q names no display number", first)}
	}
	host, display := first[:i], first[i+1:]
	n, err := strconv.Atoi(display)
	if err != nil || n < 0 || display == "" || display[0] == '+' || n > 65535-vncBasePort {
		return Endpoint{}, &ConsoleError{Detail: fmt.Sprintf("the virtual machine's display %q has no valid display number", first)}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	switch host {
	case "", "0.0.0.0", "127.0.0.1", "localhost":
		host = "127.0.0.1"
	case "::", "::1":
		host = "::1"
	default:
		return Endpoint{}, &ConsoleError{Detail: fmt.Sprintf("the virtual machine's display listens on %s, not on this machine's loopback", host)}
	}
	return Endpoint{Network: "tcp", Address: net.JoinHostPort(host, strconv.Itoa(vncBasePort+n))}, nil
}

// splitQEMUOpts splits a QEMU option value at its commas. A doubled
// comma is a literal one.
func splitQEMUOpts(v string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == ',' {
			if i+1 < len(v) && v[i+1] == ',' {
				cur.WriteByte(',')
				i++
				continue
			}
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(v[i])
	}
	return append(out, cur.String())
}

// guestName is the VM name a command line's -name option carries:
// "guest=NAME,..." or, from an older libvirt, a bare "NAME".
func guestName(argv []string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] != "-name" && argv[i] != "--name" {
			continue
		}
		opts := splitQEMUOpts(argv[i+1])
		for j, o := range opts {
			if g, ok := strings.CutPrefix(o, "guest="); ok {
				return g
			}
			if j == 0 && !strings.Contains(o, "=") {
				return o
			}
		}
		return ""
	}
	return ""
}

// consoleOption is the value of a command line's VNC option, if it has
// one.
func consoleOption(argv []string) (string, bool) {
	for i := 0; i+1 < len(argv); i++ {
		switch argv[i] {
		case "-vnc", "--vnc":
			return argv[i+1], true
		case "-display", "--display":
			if strings.HasPrefix(argv[i+1], "vnc=") {
				return argv[i+1], true
			}
		}
	}
	return "", false
}

// Process is one candidate process the sandbox reported.
type Process struct {
	PID int
	// UID is the process's real UID, or -1 when it was not readable.
	UID  int
	Argv []string
}

// Discovery is what DiscoveryScript reports from the job's sandbox.
type Discovery struct {
	// ScratchDirs are the job's scratch directory as the job sees it
	// and with its symbolic links resolved.
	ScratchDirs []string
	// UID is the job's own UID, or -1.
	UID int
	// TrustedUIDs are the execute point's virtualization accounts,
	// which a VM it starts runs as.
	TrustedUIDs []int
	// Published reports that the declared socket, or its published
	// address, exists in the sandbox.
	Published bool
	// Processes are the processes whose command line mentions qemu.
	Processes []Process
}

// maxDiscoveryOutput bounds what DiscoveryScript may send back. A VM's
// command line is a few kilobytes, twice that in hex.
const maxDiscoveryOutput = 4 << 20

// ParseDiscovery reads DiscoveryScript's output.
func ParseDiscovery(out []byte) (*Discovery, error) {
	d := &Discovery{UID: -1}
	sawScratch := false
	for _, line := range strings.Split(string(out), "\n") {
		tag, rest, _ := strings.Cut(line, " ")
		switch tag {
		case "scratch":
			sawScratch = true
			if rest != "" {
				d.ScratchDirs = append(d.ScratchDirs, rest)
			}
		case "uid":
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
				d.UID = n
			}
		case "trusted":
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil {
				d.TrustedUIDs = append(d.TrustedUIDs, n)
			}
		case "published":
			d.Published = true
		case "proc":
			p, ok := parseProcLine(rest)
			if ok {
				d.Processes = append(d.Processes, p)
			}
		}
	}
	if !sawScratch {
		return nil, errors.New("the job's sandbox did not answer the console lookup")
	}
	return d, nil
}

// parseProcLine reads "PID UID HEX", HEX being the process's
// /proc/PID/cmdline.
func parseProcLine(s string) (Process, bool) {
	fields := strings.Fields(s)
	if len(fields) != 3 {
		return Process{}, false
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return Process{}, false
	}
	uid, err := strconv.Atoi(fields[1])
	if err != nil {
		uid = -1
	}
	raw, err := hex.DecodeString(fields[2])
	if err != nil {
		return Process{}, false
	}
	return Process{PID: pid, UID: uid, Argv: SplitCmdline(raw)}, true
}

// SplitCmdline splits the contents of /proc/PID/cmdline into argv.
func SplitCmdline(raw []byte) []string {
	raw = bytes.TrimSuffix(raw, []byte{0})
	if len(raw) == 0 {
		return nil
	}
	parts := bytes.Split(raw, []byte{0})
	argv := make([]string, len(parts))
	for i, p := range parts {
		argv[i] = string(p)
	}
	return argv
}

// isJobVM reports whether p is the job's VM: a QEMU, running as the job
// or as an account that starts VMs, whose command line names a file in
// the job's scratch directory and, when vmName is known, carries the
// name HTCondor gave the job's VM.
func (d *Discovery) isJobVM(p Process, vmName string) bool {
	if len(p.Argv) == 0 || !strings.Contains(path.Base(p.Argv[0]), "qemu") {
		return false
	}
	if !d.trusted(p.UID) {
		return false
	}
	if vmName != "" && guestName(p.Argv) != vmName {
		return false
	}
	for _, dir := range d.ScratchDirs {
		dir = strings.TrimRight(dir, "/")
		// The root, or a relative path, would match anything.
		if !strings.HasPrefix(dir, "/") || len(dir) < 2 {
			continue
		}
		needle := dir + "/"
		for _, a := range p.Argv[1:] {
			if strings.Contains(a, needle) {
				return true
			}
		}
	}
	return false
}

func (d *Discovery) trusted(uid int) bool {
	if uid < 0 {
		return false
	}
	if uid == 0 || uid == d.UID {
		return true
	}
	for _, t := range d.TrustedUIDs {
		if uid == t {
			return true
		}
	}
	return false
}

// FindConsole picks the console of the job's VM from what the sandbox
// reported. vmName is VMName for the job; empty skips that check.
func (d *Discovery) FindConsole(vmName string) (Endpoint, error) {
	var found *Endpoint
	sawVM := false
	var lastErr error
	for _, p := range d.Processes {
		if !d.isJobVM(p, vmName) {
			continue
		}
		sawVM = true
		opt, ok := consoleOption(p.Argv)
		if !ok {
			lastErr = ErrVMNoConsole
			continue
		}
		ep, err := ParseVNCOption(opt)
		if err != nil {
			lastErr = err
			continue
		}
		if found != nil && *found != ep {
			return Endpoint{}, ErrVMAmbiguous
		}
		found = &ep
	}
	switch {
	case found != nil:
		return *found, nil
	case !sawVM:
		return Endpoint{}, ErrVMNotStarted
	default:
		return Endpoint{}, lastErr
	}
}

// DiscoveryScript is the POSIX shell script that reports, for socket
// (a name already checked by ValidateSocket), what ParseDiscovery
// reads. It runs as the job's user with the job's working directory as
// its own, reading the script from standard input.
func DiscoveryScript(socket string) string {
	return discoveryScript("/proc", socket)
}

// discoveryScript is DiscoveryScript reading procRoot rather than
// /proc, for tests.
//
// It only reports. Which process is the job's VM, and whether its
// console may be reached, is decided by FindConsole. It uses only
// POSIX sh, grep, sed, od and tr, so it runs on any execute point.
// The pattern "[q]emu" matches qemu without matching grep's own
// command line. Each command line goes out in hex, one per line, since
// any byte but NUL can be in an argument.
func discoveryScript(procRoot, socket string) string {
	q := quoteSh
	return `LC_ALL=C
export LC_ALL
d="${_CONDOR_SCRATCH_DIR:-}"
[ -n "$d" ] || d=$(pwd)
printf 'scratch %s\n' "$d"
if p=$(cd "$d" 2>/dev/null && pwd -P); then printf 'scratch %s\n' "$p"; fi
printf 'uid %s\n' "$(id -u)"
for u in qemu libvirt-qemu; do
	if n=$(id -u "$u" 2>/dev/null); then printf 'trusted %s\n' "$n"; fi
done
if [ -e ` + q(socket+".path") + ` ] || [ -e ` + q(socket) + ` ] || [ -L ` + q(socket) + ` ]; then echo published; fi
for f in $(grep -l '[q]emu' ` + q(procRoot) + `/[0-9]*/cmdline 2>/dev/null); do
	dir=${f%/cmdline}
	uid=$(sed -n 's/^Uid:[[:space:]]*\([0-9][0-9]*\).*/\1/p' "$dir/status" 2>/dev/null)
	hex=$(od -An -v -tx1 2>/dev/null < "$f" | tr -d ' \n')
	[ -n "$hex" ] || continue
	printf 'proc %s %s %s\n' "${dir##*/}" "${uid:-x}" "$hex"
done
exit 0
`
}

// quoteSh single-quotes s for the shell.
func quoteSh(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ScriptRunner runs a shell script in the job's sandbox and returns
// its standard output.
type ScriptRunner func(ctx context.Context, script string) ([]byte, error)

// SessionOpener opens a session channel in the job; release is called
// when it is done. jobssh.Cache.Session is one.
type SessionOpener func(ctx context.Context) (jobssh.JobSession, func(), error)

// SessionRunner runs scripts through sessions from open, feeding the
// script to "sh -s" on standard input. A command sent to ssh-to-job is
// word-split and glob-expanded before it runs; standard input is not.
func SessionRunner(open SessionOpener) ScriptRunner {
	return func(ctx context.Context, script string) ([]byte, error) {
		sess, release, err := open(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		defer func() { _ = sess.Close() }()
		stdin, err := sess.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := sess.Start("sh -s"); err != nil {
			return nil, err
		}
		type result struct {
			out []byte
			err error
		}
		done := make(chan result, 1)
		go func() {
			written := make(chan struct{})
			go func() {
				defer close(written)
				_, _ = io.WriteString(stdin, script)
				_ = stdin.Close()
			}()
			out, rerr := io.ReadAll(io.LimitReader(stdout, maxDiscoveryOutput+1))
			if rerr == nil && len(out) > maxDiscoveryOutput {
				rerr = errors.New("the console lookup answered with too much output")
			}
			if rerr != nil {
				done <- result{err: rerr}
				return
			}
			// The script has run to its end, so it has been read in full.
			<-written
			done <- result{out: out, err: sess.Wait()}
		}()
		select {
		case r := <-done:
			return r.out, r.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Discover asks the job's sandbox for what FindConsole needs.
func Discover(ctx context.Context, run ScriptRunner, socket string) (*Discovery, error) {
	if err := ValidateSocket(socket); err != nil {
		return nil, err
	}
	out, err := run(ctx, DiscoveryScript(socket))
	if err != nil {
		return nil, fmt.Errorf("looking up the virtual machine's display: %w", err)
	}
	return ParseDiscovery(out)
}
