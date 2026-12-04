// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Exit statuses, so a wrapper (cron, scrontab) can tell why the agent
// stopped.
const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitConflict = 3 // another agent serves the cluster
	exitReenroll = 4 // the server no longer accepts this agent
)

const usageText = `Usage: htcondor-site-agent <command> [flags]

Commands:
  enroll --server URL   sign this agent in to an HTCondor API server, then
                        start it in the background (--no-start: do not)
  run                   run the agent in the foreground
  start                 run the agent in the background
                        (--if-not-running: succeed if it already runs)
  stop                  stop the background agent on this host
  status                show the enrollment and whether the agent runs
  version               print the agent's version

After enroll, the other commands remember the server; --server picks
another.
`

// commandName is how messages name the agent's command: the program
// and any arguments before the subcommand, as in "htcondor-api
// site-agent" when the server's binary is the agent.
var commandName = "htcondor-site-agent"

// Main is the agent's command line. args are the arguments after the
// program name, or after "site-agent" when another binary embeds the
// agent; whatever comes before them in os.Args is kept when the agent
// starts itself in the background.
func Main(args []string) int {
	return MainPrefixed(argPrefix(args), args, os.Stdout, os.Stderr)
}

// argPrefix returns the arguments in os.Args between the program name
// and args, when args are its tail.
func argPrefix(args []string) []string {
	n := len(os.Args) - 1 - len(args)
	if n < 0 || !slices.Equal(os.Args[1+n:], args) {
		return nil
	}
	return slices.Clone(os.Args[1 : 1+n])
}

// MainPrefixed is Main with the arguments before the subcommand given
// (["site-agent"] for "htcondor-api site-agent start") and the output
// streams chosen.
func MainPrefixed(prefix, args []string, stdout, stderr io.Writer) int {
	commandName = strings.Join(append([]string{filepath.Base(os.Args[0])}, prefix...), " ")
	usage := strings.ReplaceAll(usageText, "htcondor-site-agent", commandName)
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet(commandName+" "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	server := fs.String("server", "", "the HTCondor API server's URL (remembered after enroll)")
	var noStart, ifNotRunning, debug *bool
	switch cmd {
	case "enroll":
		noStart = fs.Bool("no-start", false, "do not start the agent after enrolling")
	case "start":
		ifNotRunning = fs.Bool("if-not-running", false, "succeed without starting another if the agent already runs")
	case "run":
		debug = fs.Bool("debug", false, "log more")
	case "stop", "status":
	case "version", "--version", "-version":
		_, _ = fmt.Fprintf(stdout, "htcondor-site-agent %s\n", ReportedVersion())
		return exitOK
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n\n%s", commandName, cmd, usage)
		return exitUsage
	}
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s %s: unexpected argument %q\n", commandName, cmd, fs.Arg(0))
		return exitUsage
	}

	store, err := NewCredStore()
	if err != nil {
		return fail(stderr, err)
	}
	stateDir, err := StateDir()
	if err != nil {
		return fail(stderr, err)
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(stderr, fmt.Errorf("finding the agent's own binary: %w", err))
	}
	d := &Daemon{Dir: stateDir, Exe: exe}

	srv := *server
	if srv == "" {
		srv, err = store.Current()
		if err != nil {
			return fail(stderr, err)
		}
	}
	if srv == "" {
		if cmd == "stop" || cmd == "status" {
			return daemonCommand(cmd, d, store, "", stdout, stderr)
		}
		_, _ = fmt.Fprintf(stderr, "%s: no server given, and none remembered. Enroll first:\n\n    %s enroll --server https://your-access-point\n", commandName, commandName)
		return exitUsage
	}
	srv, err = NormalizeServer(srv)
	if err != nil {
		return fail(stderr, err)
	}
	d.Args = append(slices.Clone(prefix), "run", "--server", srv)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	level := slog.LevelInfo
	if debug != nil && *debug {
		level = slog.LevelDebug
	}
	cfg := Config{
		Server:   srv,
		Store:    store,
		Prober:   NewProber(),
		StateDir: stateDir,
		Logger:   slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level})),
		Out:      stdout,
	}

	switch cmd {
	case "enroll":
		if pid, ok := d.Running(); ok {
			return fail(stderr, fmt.Errorf("an agent is already running on this host (pid %d); stop it first with: %s stop", pid, commandName))
		}
		res, err := Enroll(ctx, cfg)
		if err != nil {
			return fail(stderr, err)
		}
		if *noStart {
			_, _ = fmt.Fprintf(stdout, "Start the agent with: %s start\n", commandName)
			return exitOK
		}
		if err := d.Start(false, []string{SessionIDEnv(res.SessionID)}, stdout); err != nil {
			return fail(stderr, err)
		}
		return exitOK
	case "run":
		lock, err := d.Lock()
		if err != nil {
			return fail(stderr, err)
		}
		defer lock.Release()
		return fail(stderr, Run(ctx, cfg, InheritedSessionID()))
	case "start":
		if err := d.Start(*ifNotRunning, nil, stdout); err != nil {
			return fail(stderr, err)
		}
		return exitOK
	default:
		return daemonCommand(cmd, d, store, srv, stdout, stderr)
	}
}

func daemonCommand(cmd string, d *Daemon, store *CredStore, srv string, stdout, stderr io.Writer) int {
	if cmd == "stop" {
		if err := d.Stop(stdout); err != nil {
			return fail(stderr, err)
		}
		return exitOK
	}
	if srv == "" {
		_, _ = fmt.Fprintln(stdout, "Enrolled: no")
	} else {
		e, err := store.Load(srv)
		if err != nil {
			return fail(stderr, err)
		}
		_, _ = fmt.Fprintf(stdout, "Server:      %s\n", srv)
		if e == nil {
			_, _ = fmt.Fprintln(stdout, "Enrolled:    no")
		} else {
			_, _ = fmt.Fprintf(stdout, "Enrolled:    yes, since %s\n", e.PersistedAt.Local().Format("2006-01-02 15:04"))
			if e.Cluster != "" {
				_, _ = fmt.Fprintf(stdout, "Cluster:     %s (owner %s)\n", e.Cluster, e.Owner)
			}
		}
	}
	_, _ = fmt.Fprintf(stdout, "Credentials: %s\n", store.Path)
	if pid, ok := d.Running(); ok {
		_, _ = fmt.Fprintf(stdout, "Running:     yes, pid %d\n", pid)
	} else {
		_, _ = fmt.Fprintln(stdout, "Running:     no")
	}
	_, _ = fmt.Fprintf(stdout, "Log:         %s\n", d.LogPath())
	return exitOK
}

// fail prints err and returns its exit status; nil is success.
func fail(stderr io.Writer, err error) int {
	if err == nil {
		return exitOK
	}
	_, _ = fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
	var ce *ConflictError
	switch {
	case errors.As(err, &ce):
		return exitConflict
	case errors.Is(err, siteagent.ErrReauthRequired),
		errors.Is(err, ErrNotEnrolled),
		errors.Is(err, ErrCredentialsReplaced):
		if !errors.Is(err, ErrNotEnrolled) {
			_, _ = fmt.Fprintf(stderr, "Enroll the agent again: %s enroll\n", commandName)
		}
		return exitReenroll
	}
	return exitError
}
