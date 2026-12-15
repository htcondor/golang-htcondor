// Package vscode builds the HTCondor job that runs a VS Code server
// inside a sandbox, reached through the API server's job proxy.
//
// The server listens on a Unix socket in the job's scratch directory,
// never on a TCP port. A port bound to 127.0.0.1 in a sandbox is
// reachable by any local user on the execute node unless the job has
// its own network namespace, which no pool can be assumed to
// configure; a socket is protected by file permissions. That is also
// why the server runs with authentication disabled and no secret is
// minted anywhere in this design: the socket's permissions ARE the
// authorization, and reaching it at all requires the schedd to agree
// the caller owns the job.
package vscode

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/appjob"
)

// BatchPrefix marks a job as a VS Code session by JobBatchName.
//
// JobBatchName rather than a custom attribute, following the
// interactive package: it is what `condor_q -batch` already displays,
// so a user sees their sessions in the queue without being told where
// to look.
const BatchPrefix = "htcondor-api-vscode-"

// AppAttr is a custom job attribute marking a job as one of ours, and
// AppAttrValue its value.
//
// The JobBatchName carries the same fact and is what `condor_q -batch`
// shows a human, but it cannot be queried portably: finding an app by
// it means a prefix match, while this is an equality constraint every
// schedd understands. That matters because the alternative -- fetching
// the caller's jobs and filtering here -- silently loses an app to the
// query limit for anyone with a few hundred jobs in the queue, which is
// an ordinary number.
const (
	AppAttr      = appjob.AppAttr
	AppAttrValue = "code-server"
)

// SocketName is the socket the server listens on, relative to the
// job's scratch directory. The proxy addresses a session by it, so it
// is part of the URL and cannot vary per session without the caller
// being told.
const SocketName = "vscode.sock"

// MaxSocketPath is the practical ceiling on a Unix socket address; see
// appjob.MaxSocketPath.
const MaxSocketPath = appjob.MaxSocketPath

// RecommendedImage is a published code-server image, offered as a
// default an operator can override. We do not build or maintain an
// image: this project ships no container, and nothing here builds one
// for you.
//
// codercom/code-server is code-server's own image, tracks its releases
// closely and publishes amd64 and arm64. The obvious alternatives are
// worth knowing about:
//
//   - gitpod/openvscode-server has not had a release since 2025-10.
//   - linuxserver/code-server is built around s6-overlay, which wants
//     to be PID 1 and supervise services. A job's executable is not
//     PID 1 in that sense, so it is a poor shape for this even though
//     it is the most popular image on Docker Hub.
//
// Pinned, not `latest`: a session whose editor changes under it
// between one day and the next is a support problem nobody can
// reproduce. Bump it deliberately.
//
// A site that wants its own toolchain should build its own image --
// extensions baked in are free in every session, while extensions
// installed by hand are reinstalled each time unless the session has a
// home directory mounted. The build_container tool does that from a
// definition file or Dockerfile and stages the .sif to OSDF; this
// package does not do it for you.
const RecommendedImage = "docker://codercom/code-server:4.139.1-debian"

// DefaultServerCommand is the program the launcher execs. Anything
// that serves the VS Code UI over a Unix socket and emits relative
// URLs will do: code-server and openvscode-server both qualify, and
// neither can be told the path it is served under, which is why the
// proxy strips its prefix and redirects to a trailing slash.
const DefaultServerCommand = "code-server"

// ScriptArgs configures the in-sandbox launcher.
type ScriptArgs struct {
	// ServerCommand is the program to exec. Empty means
	// DefaultServerCommand.
	ServerCommand string

	// Workdir is the folder the editor opens, relative to the scratch
	// directory when not absolute. Empty means the scratch directory.
	Workdir string

	// ExtraArgs are appended to the server command verbatim.
	ExtraArgs []string

	// IdleGraceSeconds is how long the watchdog tolerates no editor
	// before ending the session. Zero takes the default.
	IdleGraceSeconds int

	// PollSeconds is how often it looks. Zero takes the default.
	PollSeconds int
}

// DefaultIdleGraceSeconds is how long the session survives with no
// editor attached.
//
// Five minutes, and it is short on purpose because it is measured
// AFTER VS Code's own reconnection grace has already expired -- three
// hours by default. The extension host does not exit the moment a
// laptop lid closes; it exits when the server has given up on the
// client returning. By then nobody is coming back to this session, and
// waiting longer only holds the slot.
const DefaultIdleGraceSeconds = 300

// DefaultPollSeconds is how often the watchdog scans /proc. A minute:
// the thing it is waiting for took three hours to happen, so scanning
// faster buys nothing and costs a wakeup per minute per session.
const DefaultPollSeconds = 60

// LaunchScript renders the shell script that runs inside the job.
//
// It is transferred as a file rather than passed as a command, because
// anything sent through condor_ssh_to_job is word-split on IFS and
// rejoined with spaces (condor_ssh_to_job_shell_setup runs `eval
// ${SSH_ORIGINAL_COMMAND}` unquoted), so a multi-line script would
// arrive as one line. Here it is the job's executable, which has no
// such problem -- but the constraint is worth remembering for anything
// this grows into.
func LaunchScript(a ScriptArgs) string {
	cmd := a.ServerCommand
	if cmd == "" {
		cmd = DefaultServerCommand
	}
	workdir := a.Workdir
	if workdir == "" {
		workdir = "."
	}

	var extra string
	if len(a.ExtraArgs) > 0 {
		extra = " " + strings.Join(a.ExtraArgs, " ")
	}

	idleGrace := a.IdleGraceSeconds
	if idleGrace <= 0 {
		idleGrace = DefaultIdleGraceSeconds
	}
	pollInterval := a.PollSeconds
	if pollInterval <= 0 {
		pollInterval = DefaultPollSeconds
	}
	// How often the server's liveness is checked inside one poll
	// interval. Never longer than the interval itself, or a short poll
	// would overshoot it.
	tick := 5
	if pollInterval < tick {
		tick = pollInterval
	}

	return fmt.Sprintf(`#!/bin/sh
# Auto-generated by htcondor-api. Runs a VS Code server on a Unix
# socket in this job's scratch directory.
set -eu

SCRATCH="${_CONDOR_SCRATCH_DIR:-$PWD}"
cd "$SCRATCH"

# Where the socket goes. A Unix socket address is capped at ~%[3]d
# bytes of sun_path, for bind() as much as for connect(), and an
# HTCondor scratch directory routinely exceeds that, so a sandbox too
# deep to name gets its socket in a short private directory instead,
# and the job publishes the address either way.
#
# Binding by bare name against the working directory would keep the
# address short -- but code-server resolves --socket to an absolute
# path before binding, so the long path comes back and it dies with
# "listen EINVAL". Measured against code-server 4.139.1; do not
# "simplify" this back to a relative path without re-checking.
%[9]s
if ! command -v %[1]s >/dev/null 2>&1; then
	echo "vscode: %[1]s is not installed in this job's environment" >&2
	echo "vscode: use a container image that provides it, or install it in the job" >&2
	exit 1
fi

# Where the server keeps its state, its extensions and its config.
#
# Left to itself it writes under $HOME, which in a container is often
# unwritable -- and when it IS writable, it may be a real shared home,
# in which case one session's extensions and state outlive it and reach
# the next. So: use $HOME when the job actually has a usable one, which
# is the case a mounted home directory produces and where a user
# genuinely wants their extensions to persist; fall back to the scratch
# directory otherwise, where the state dies with the job.
if [ -n "${HOME:-}" ] && [ -d "${HOME:-}" ] && [ -w "${HOME:-}" ]; then
	STATE="$HOME/.local/share/code-server"
else
	STATE="$SCRATCH/.code-server"
fi
mkdir -p "$STATE/extensions"

# The socket's permissions are the authorization -- the server runs
# with auth disabled because nothing else can open it.
#
# Both umask and --socket-mode, because they cover different things.
# umask applies before the socket exists -- so there is no instant
# where it is world-writable -- and to everything else the job writes.
# --socket-mode pins the socket itself at 0600.
#
# Note that code-server chmods the socket after binding whether or not
# --socket-mode is given; passing it only chooses the value. Measured,
# because the obvious conclusion is the wrong one: dropping the flag
# does NOT avoid the chmod. A filesystem that refuses chmod on a socket
# therefore kills code-server outright with "EINVAL ... chmod" whatever
# we pass -- a Docker Desktop bind mount does exactly that, while a
# real execute node's local /tmp does not.
umask 077

# Started in the background rather than exec'd, so this script stays
# alive to reap the job when the editor is gone. See the watchdog below
# for why nothing else will do it.
%[1]s \
	--auth none \
	--disable-telemetry \
	--disable-update-check \
	--socket "$SOCK" \
	--socket-mode 600 \
	--user-data-dir "$STATE" \
	--extensions-dir "$STATE/extensions" \
	--config "$STATE/config.yaml"%[5]s \
	%[4]s &
SERVER_PID=$!

# The idle watchdog.
#
# A VS Code server does not exit when everyone stops using it. Its own
# idle shutdown is gated behind --enable-remote-auto-shutdown, and
# code-server's CLI rejects that flag outright ("Unknown option"), so
# passing it would break the session rather than fix this. Measured on
# code-server 4.139.1.
#
# Without this, an abandoned session holds its slot until the
# periodic_remove ceiling -- eight hours, whether the user left after
# eight hours or after ten minutes. One observed session was dead from
# 18:19 and would have held a slot until 21:41.
#
# The signal is the extension host PROCESS, not traffic. Traffic
# measures the wrong thing: an open tab heartbeats forever, so a
# traffic-based timer reaps the session someone closed and never the
# one they abandoned. The extension host exits on its own when VS
# Code's reconnection grace elapses -- three hours by default -- so its
# absence means "nobody is attached AND the server has already given up
# waiting". Anything this notices is a session the editor itself
# considers over.
#
# Matching is done by reading /proc/<pid>/cmdline in the shell. Running
# "grep extensionHost" instead would match the grep's OWN command line,
# which is how that check reports a process that is only itself.
IDLE_GRACE=%[6]d
POLL=%[7]d
TICK=%[8]d

# Overridable so the loop below can be tested against a directory of
# fixtures rather than only against a live kernel. Nothing sets it in
# production, and a job that did would only be lying to its own
# watchdog.
PROC_ROOT="${VSCODE_WATCHDOG_PROC:-/proc}"

extension_host_running() {
	for d in "$PROC_ROOT"/[0-9]*; do
		case "${d##*/}" in
		$$) continue ;;
		esac
		c=$(tr '\0' ' ' < "$d/cmdline" 2>/dev/null) || continue
		case "$c" in
		*--type=extensionHost*) return 0 ;;
		esac
	done
	return 1
}

echo "[vscode-watchdog] started pid=$$ server=$SERVER_PID grace=${IDLE_GRACE}s poll=${POLL}s" >&2

SEEN_HOST=0
IDLE_SINCE=0

# Sleep up to POLL seconds, returning early if the server goes away.
#
# The two intervals are different because they are waiting for
# different things. The extension host takes hours to disappear, so
# scanning for it once a minute is plenty. The server exiting is the
# ordinary end of a session -- and the abnormal one, when it dies at
# startup -- and a job that lingers a minute after its only process has
# gone is a minute of a slot spent on nothing.
wait_tick() {
	waited=0
	while [ "$waited" -lt "$POLL" ]; do
		kill -0 "$SERVER_PID" 2>/dev/null || return 1
		sleep "$TICK"
		waited=$((waited + TICK))
	done
	kill -0 "$SERVER_PID" 2>/dev/null || return 1
	return 0
}

while :; do
	if ! wait_tick; then
		wait "$SERVER_PID"
		status=$?
		echo "[vscode-watchdog] server exited status=$status" >&2
		exit "$status"
	fi

	if extension_host_running; then
		SEEN_HOST=1
		IDLE_SINCE=0
		continue
	fi

	# Nothing is reaped until an editor has attached at least once.
	# Otherwise a session still starting up, or one nobody has opened
	# yet, is killed before it can be used -- and the queue wait that
	# preceded it is spent for nothing.
	if [ "$SEEN_HOST" -eq 0 ]; then
		continue
	fi

	now=$(date +%%s)
	if [ "$IDLE_SINCE" -eq 0 ]; then
		IDLE_SINCE=$now
		continue
	fi
	if [ $((now - IDLE_SINCE)) -ge "$IDLE_GRACE" ]; then
		echo "[vscode-watchdog] no editor for ${IDLE_GRACE}s; shutting the session down" >&2
		kill "$SERVER_PID" 2>/dev/null || true
		wait "$SERVER_PID" 2>/dev/null || true
		exit 0
	fi
done
`, cmd, SocketName, MaxSocketPath, shellQuote(workdir), extra, idleGrace, pollInterval, tick,
		appjob.SocketPlacement("vscode", SocketName))
}

// shellQuote wraps s for /bin/sh. The workdir reaches here from a
// caller, and an unquoted one would be a command injection into the
// job's own executable.
func shellQuote(s string) string { return appjob.ShellQuote(s) }

// SubmitArgs configures the session job.
type SubmitArgs struct {
	// SessionID names the session; it goes in the JobBatchName.
	SessionID string

	// Universe is "container" or "vanilla". A container image is the
	// practical choice, since the server has to come from somewhere.
	Universe string
	Image    string

	Cpus     int
	MemoryMB int
	DiskMB   int

	// MaxLifetime is the ceiling the sandbox cannot talk its way out
	// of. Zero means no ceiling, which is almost never what an
	// operator wants -- see PeriodicRemoveExpr.
	MaxLifetime time.Duration

	// ExtraRequirements is the operator's interactive-requirements
	// expression, ANDed with ours.
	ExtraRequirements string

	// CallerSubmitLines are the user's own submit commands; validated
	// by the caller. ExtraSubmitLines are the operator's, appended
	// last so operator policy wins.
	CallerSubmitLines string
	ExtraSubmitLines  string

	// DisplayName is the name the person gave the session, from
	// displayname.Check. Empty for none.
	DisplayName string
}

// BatchName is the JobBatchName for a session.
func BatchName(sessionID string) string { return BatchPrefix + sessionID }

// SessionIDFromBatchName recovers a session id, reporting false for a
// job that is not one of ours.
func SessionIDFromBatchName(batchName string) (string, bool) {
	if !strings.HasPrefix(batchName, BatchPrefix) {
		return "", false
	}
	id := strings.TrimPrefix(batchName, BatchPrefix)
	if id == "" {
		return "", false
	}
	return id, true
}

// PeriodicRemoveExpr is the lifetime ceiling.
//
// It has to be the schedd's job, not the sandbox's. Traffic through
// the session is not a liveness signal: an editor left open in a
// browser talks to its server forever whether or not a human is there,
// so an idle timer measured on the wire reaps a closed tab and never
// an abandoned one. periodic_remove is evaluated by the schedd and
// holds whatever the sandbox, the server or the browser are doing.
func PeriodicRemoveExpr(d time.Duration) string { return appjob.PeriodicRemoveExpr(d) }

// ExecutableName is the launcher script's name in the sandbox.
const ExecutableName = "vscode-launch.sh"

// ErrNoImage is returned for a container-universe session with no
// image.
var ErrNoImage = errors.New("vscode: a container-universe session needs an image")

// BuildSubmitFile renders the session job.
//
// Container universe is the default, and close to the only sensible
// choice: the server is a ~220 MB download that has to be on the
// EXECUTE node, so it comes from an image the node can cache, not from
// transfer_input_files and certainly not from this server's own
// binary. Vanilla stays for a site that pre-installs it, where the
// launcher's `command -v` check is the thing that reports its absence.
//
// The image's ENTRYPOINT is overridden (appjob.BuildSubmitFile does it
// for every app). Without that the launcher never runs:
// codercom/code-server's entrypoint is
//
//	["/usr/bin/entrypoint.sh", "--bind-addr", "0.0.0.0:8080", "."]
//
// so the container would start code-server with the image's own
// arguments and our script would arrive as a folder to open: a server
// on a TCP port with authentication on, none of our flags, and no
// socket for the proxy to reach.
func BuildSubmitFile(a SubmitArgs) (string, error) {
	out, err := appjob.BuildSubmitFile(appjob.Submit{
		Title:             "VS Code session",
		SessionID:         a.SessionID,
		Universe:          a.Universe,
		Image:             a.Image,
		Cpus:              a.Cpus,
		MemoryMB:          a.MemoryMB,
		DiskMB:            a.DiskMB,
		MaxLifetime:       a.MaxLifetime,
		ExtraRequirements: a.ExtraRequirements,
		CallerSubmitLines: a.CallerSubmitLines,
		ExtraSubmitLines:  a.ExtraSubmitLines,
		Executable:        ExecutableName,
		// Name the batch so the queue says what this job is. Without it
		// a session shows up as a bare vscode-launch.sh among the user's
		// real work, which is what made the Jupyter ones look strange.
		BatchName:   BatchName(a.SessionID),
		AppValue:    AppAttrValue,
		DisplayName: a.DisplayName,
		LogBase:     "vscode",
	})
	if errors.Is(err, appjob.ErrNoImage) {
		return "", ErrNoImage
	}
	return out, err
}

// containerImageRef gives a bare repo:tag an explicit scheme.
func containerImageRef(image string) string { return appjob.ContainerImageRef(image) }
