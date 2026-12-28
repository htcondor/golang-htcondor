// Package appjob holds what the interactive apps (VS Code, Desktop)
// share about the job they run in: the submit file, and the part of the
// in-sandbox launcher that decides where the app's Unix socket goes.
//
// Each app's own package owns its launcher and its constants; this one
// owns only what would otherwise be written twice.
package appjob

import (
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/htcondor/golang-htcondor/webapi/displayname"
	"github.com/htcondor/golang-htcondor/webapi/jobvnc"
)

// AppAttr is the custom job attribute that marks a job as one of the
// apps, its value naming which. Every app type shares the attribute so
// one equality constraint per type finds them all.
const AppAttr = "HTCondorAPIApp"

// MaxSocketPath is the practical ceiling on a Unix socket address.
// sun_path is 108 bytes on Linux and 104 on macOS, and both ends of an
// SSH forward are bound by it. An HTCondor scratch directory can fill
// most of that on its own, and the kernel's complaint is an
// uninformative "open failed" at the far end -- so the launcher checks
// it in the sandbox, where the real path is known.
const MaxSocketPath = 100

// SocketPlacement renders the launcher fragment that chooses the path
// the app's server binds, sets SOCK (and SOCKDIR, empty unless a short
// directory was made), and publishes the address in "<socketName>.path"
// in the scratch directory, where the job proxy reads it.
//
// It expects SCRATCH to be set and the working directory to be the
// scratch directory. tag prefixes its error messages ("vscode",
// "desktop"), so a failure says which app's launcher refused.
//
// A sandbox whose path fits keeps the socket inside it, so HTCondor
// cleans it up with everything else. One too deep to name -- a glidein
// is the normal case, since an EP inside a SLURM job nests its own
// execute/dir_N under the host batch system's -- gets the socket in a
// 0700 directory under /tmp instead. The far end has no working
// directory to resolve a relative name against (sshd resolves what it
// is given against its own), so it reads the published address rather
// than guessing one.
func SocketPlacement(tag, socketName string) string {
	return fmt.Sprintf(`ABS="$SCRATCH/%[2]s"
ABSLEN=$(printf '%%s' "$ABS" | wc -c | tr -d ' ')
SOCKDIR=""
if [ "$ABSLEN" -le %[3]d ]; then
	# Short enough to say plainly, and it stays inside the sandbox,
	# so HTCondor cleans it up with everything else.
	SOCK="$ABS"
else
	# /tmp rather than $TMPDIR. HTCondor commonly points TMPDIR AT the
	# job's scratch directory, which is the very path that is too long
	# -- so honouring it here would pick the one place guaranteed not
	# to work. TMPDIR is tried second, for a site that has no /tmp.
	for base in /tmp "${TMPDIR:-}"; do
		[ -n "$base" ] || continue
		candidate="$base/.condor-app-$$"
		# A stale directory from a reused pid would otherwise make the
		# mkdir fail and take the session with it.
		rm -rf "$candidate" 2>/dev/null || true
		if mkdir "$candidate" 2>/dev/null; then
			SOCKDIR="$candidate"
			break
		fi
	done
	if [ -z "$SOCKDIR" ]; then
		echo "%[1]s: $ABS is $ABSLEN bytes, over the ~%[3]d a Unix socket address" >&2
		echo "%[1]s: allows, and no short directory could be created to hold one" >&2
		exit 1
	fi
	# 0700: the directory is the only thing standing between this
	# socket and any other user on the execute node.
	chmod 700 "$SOCKDIR"
	SOCK="$SOCKDIR/s"
	SOCKLEN=$(printf '%%s' "$SOCK" | wc -c | tr -d ' ')
	if [ "$SOCKLEN" -gt %[3]d ]; then
		echo "%[1]s: even $SOCK is $SOCKLEN bytes; no short enough directory exists here" >&2
		exit 1
	fi
fi
rm -f "$SOCK" "%[2]s.path"
printf '%%s' "$SOCK" > "%[2]s.path"
`, tag, socketName, MaxSocketPath)
}

// ShellQuote wraps s for /bin/sh.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ContainerImageRef gives a bare repo:tag an explicit scheme, or
// HTCondor reads it as a sandbox directory (image_type_from_string).
func ContainerImageRef(image string) string {
	if image == "" {
		return image
	}
	if strings.Contains(image, "://") || strings.HasSuffix(image, ".sif") ||
		strings.HasPrefix(image, "/") || strings.HasPrefix(image, "./") {
		return image
	}
	return "docker://" + image
}

// PeriodicRemoveExpr is the lifetime ceiling, measured from when the
// job started running and enforced by the schedd, so it holds whatever
// the sandbox, the server or the browser are doing. Zero means none.
func PeriodicRemoveExpr(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	return fmt.Sprintf("periodic_remove = (time() - JobStartDate) > %d", int(d.Seconds()))
}

// ErrNoImage is returned for a container-universe app with no image.
var ErrNoImage = errors.New("a container-universe app needs an image")

// ErrNoVMDisk is returned for a VM-universe app with no disk image.
var ErrNoVMDisk = errors.New("a VM-universe app needs a disk image")

// ErrBadImage is returned for an image that would not fit on one
// submit-file line.
var ErrBadImage = errors.New("image contains whitespace")

// HasWhitespace reports whether s contains a space or a control
// character, either of which would end the submit-file line s is
// written into.
func HasWhitespace(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) })
}

// Submit describes one app job.
type Submit struct {
	// Title names the app in the submit file's header comment, e.g.
	// "VS Code session".
	Title string

	// SessionID names the session in the header comment.
	SessionID string

	// Universe is "container" (the default), "vanilla" or "vm".
	Universe string
	// Image is the container image, or for "vm" the disk image's URL,
	// which the execute point downloads into the sandbox.
	Image string

	// VMDisk is the vm_disk value for "vm": the downloaded image's file
	// name, its device, permission and format.
	VMDisk string

	// InputFiles are files spooled with the job, by name, besides the
	// launcher.
	InputFiles []string

	Cpus     int
	MemoryMB int
	DiskMB   int

	// MaxLifetime is the ceiling the sandbox cannot talk its way out
	// of. Zero means none.
	MaxLifetime time.Duration

	// ExtraRequirements is the operator's interactive-requirements
	// expression.
	ExtraRequirements string

	// CallerSubmitLines are the user's own submit commands; validated
	// by the caller. ExtraSubmitLines are the operator's, appended
	// last so operator policy wins.
	CallerSubmitLines string
	ExtraSubmitLines  string

	// Executable is the launcher's name in the sandbox.
	Executable string

	// BatchName is the JobBatchName: what condor_q -batch shows.
	BatchName string

	// AppValue is the value of AppAttr: what the server queries by.
	AppValue string

	// DisplayName is the name the person gave the session, from
	// displayname.Check. Empty writes nothing.
	DisplayName string

	// LogBase names the job's log, output and error files
	// (<LogBase>.log, .out, .err).
	LogBase string

	// VNCSocket, when set, is written as the job's jobvnc.Attr: the
	// app serves a VNC desktop on that socket, and the job page shows
	// it.
	VNCSocket string
}

// BuildSubmitFile renders the app job.
//
// The image's ENTRYPOINT is always overridden: HTCondor follows
// docker's rule that with an entrypoint the executable is passed as its
// first argument, so an image that starts its own server would start
// it with the image's arguments and never run the launcher at all.
func BuildSubmitFile(a Submit) (string, error) {
	universe := a.Universe
	if universe == "" {
		universe = "container"
	}
	if universe == "container" && strings.TrimSpace(a.Image) == "" {
		// Caught here rather than at the schedd, which would answer a
		// missing container_image with something far less specific.
		return "", ErrNoImage
	}
	if universe == "vm" && (strings.TrimSpace(a.Image) == "" || strings.TrimSpace(a.VMDisk) == "") {
		return "", ErrNoVMDisk
	}
	if HasWhitespace(strings.TrimSpace(a.Image)) || HasWhitespace(a.VMDisk) {
		return "", ErrBadImage
	}
	for _, f := range a.InputFiles {
		if f == "" || HasWhitespace(f) || strings.Contains(f, ",") {
			return "", fmt.Errorf("input file name %q is not usable in a submit file", f)
		}
	}

	if universe == "vm" {
		return buildVMSubmitFile(a), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "# Auto-generated by htcondor-api for %s %s\n", a.Title, a.SessionID)

	switch universe {
	case "container":
		fmt.Fprintf(&sb, "universe = container\n")
		fmt.Fprintf(&sb, "container_image = %s\n\n", ContainerImageRef(a.Image))
	default:
		// Vanilla: the server has to already be on the execute node,
		// which the launcher checks.
		fmt.Fprintf(&sb, "universe = vanilla\n\n")
	}

	fmt.Fprintf(&sb, "executable = %s\n", a.Executable)
	fmt.Fprintf(&sb, "transfer_executable = true\n")
	fmt.Fprintf(&sb, "docker_override_entrypoint = true\n\n")
	fmt.Fprintf(&sb, "should_transfer_files = YES\n")
	fmt.Fprintf(&sb, "when_to_transfer_output = ON_EXIT\n")
	if len(a.InputFiles) > 0 {
		fmt.Fprintf(&sb, "transfer_input_files = %s\n", strings.Join(a.InputFiles, ", "))
	}
	sb.WriteString("\n")

	if a.Cpus > 0 {
		fmt.Fprintf(&sb, "request_cpus = %d\n", a.Cpus)
	}
	if a.MemoryMB > 0 {
		fmt.Fprintf(&sb, "request_memory = %d\n", a.MemoryMB)
	}
	if a.DiskMB > 0 {
		fmt.Fprintf(&sb, "request_disk = %d\n", a.DiskMB)
	}
	sb.WriteString("\n")

	if extra := strings.TrimSpace(a.ExtraRequirements); extra != "" {
		fmt.Fprintf(&sb, "requirements = %s\n\n", extra)
	}

	writeIdentity(&sb, a)

	fmt.Fprintf(&sb, "log    = %s.log\n", a.LogBase)
	fmt.Fprintf(&sb, "output = %s.out\n", a.LogBase)
	fmt.Fprintf(&sb, "error  = %s.err\n", a.LogBase)

	// The user's lines, then the operator's. Between two commands of the
	// same name the later is used; the order is not how site policy is
	// enforced, which is HTTP_API_SUBMIT_FILE_OVERRIDES's job.
	appendLines(&sb, a.CallerSubmitLines)
	appendLines(&sb, a.ExtraSubmitLines)

	fmt.Fprintf(&sb, "queue\n")
	return sb.String(), nil
}

// buildVMSubmitFile renders a VM-universe app: the VM boots the disk
// image the execute point downloads, and shows its display as the
// app's desktop. The VM's own display is what is shown, so there is
// no launcher; Executable only names the job.
//
// VM universe takes no output or error file, and its file transfer
// settings are its own.
func buildVMSubmitFile(a Submit) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Auto-generated by htcondor-api for %s %s\n", a.Title, a.SessionID)
	fmt.Fprintf(&sb, "universe = vm\n")
	fmt.Fprintf(&sb, "vm_type = kvm\n")
	fmt.Fprintf(&sb, "executable = %s\n", a.Executable)
	fmt.Fprintf(&sb, "vm_disk = %s\n", a.VMDisk)
	if a.MemoryMB > 0 {
		fmt.Fprintf(&sb, "vm_memory = %d\n", a.MemoryMB)
	}
	if a.Cpus > 0 {
		fmt.Fprintf(&sb, "vm_vcpus = %d\n", a.Cpus)
	}
	fmt.Fprintf(&sb, "vm_networking = false\n")
	// The display is the desktop.
	fmt.Fprintf(&sb, "vm_vnc = true\n")
	// The disk is a scratch copy; nothing of it comes back.
	fmt.Fprintf(&sb, "vm_no_output_vm = true\n")
	inputs := append([]string{strings.TrimSpace(a.Image)}, a.InputFiles...)
	fmt.Fprintf(&sb, "transfer_input_files = %s\n\n", strings.Join(inputs, ", "))

	if a.Cpus > 0 {
		fmt.Fprintf(&sb, "request_cpus = %d\n", a.Cpus)
	}
	if a.MemoryMB > 0 {
		fmt.Fprintf(&sb, "request_memory = %d\n", a.MemoryMB)
	}
	if a.DiskMB > 0 {
		fmt.Fprintf(&sb, "request_disk = %d\n", a.DiskMB)
	}
	sb.WriteString("\n")

	req := "(TARGET.HasVM =?= True)"
	if extra := strings.TrimSpace(a.ExtraRequirements); extra != "" {
		req += " && (" + extra + ")"
	}
	fmt.Fprintf(&sb, "requirements = %s\n\n", req)

	writeIdentity(&sb, a)

	fmt.Fprintf(&sb, "log = %s.log\n", a.LogBase)
	appendLines(&sb, a.CallerSubmitLines)
	appendLines(&sb, a.ExtraSubmitLines)
	fmt.Fprintf(&sb, "queue\n")
	return sb.String()
}

// writeIdentity writes what marks the job as this app: its batch name,
// app attribute, desktop socket, display name and lifetime ceiling.
func writeIdentity(sb *strings.Builder, a Submit) {
	// The batch name is what a human sees in condor_q; the attribute is
	// what the server queries by, since finding an app by batch name
	// would mean a prefix match.
	fmt.Fprintf(sb, "batch_name = %s\n", a.BatchName)
	fmt.Fprintf(sb, "+%s = %q\n", AppAttr, a.AppValue)
	if a.VNCSocket != "" {
		fmt.Fprintf(sb, "+%s = %q\n", jobvnc.Attr, a.VNCSocket)
	}
	sb.WriteString(displayname.SubmitLine(a.DisplayName))

	if expr := PeriodicRemoveExpr(a.MaxLifetime); expr != "" {
		fmt.Fprintf(sb, "%s\n", expr)
	}
}

func appendLines(sb *strings.Builder, lines string) {
	for _, line := range strings.Split(lines, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}
}
