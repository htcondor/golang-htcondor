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
	"github.com/htcondor/golang-htcondor/siteagent/kube"
)

// Exit statuses, so a wrapper (cron, scrontab) can tell why the agent
// stopped.
const (
	exitOK       = 0
	exitError    = 1
	exitUsage    = 2
	exitConflict = 3 // another agent serves the cluster (Run; Serve waits instead)
	exitReenroll = 4 // the server no longer accepts this agent, or it is not enrolled
)

const usageText = `Usage: htcondor-site-agent <command> [flags]

One agent on a login node serves every HTCondor API server it is
enrolled with.

Commands:
  enroll --server URL   sign this agent in to an HTCondor API server; the
                        agent running on this host serves it too, or one
                        is started in the background (--no-start: do not)
  servers               list the enrolled servers and their sessions
  remove --server URL   forget a server's credentials and stop serving it
  run                   run the agent in the foreground
  start                 run the agent in the background
                        (--if-not-running: succeed if it already runs)
  stop                  stop the background agent on this host
  status                show the agent and its enrollments
  keepalive             add a scrontab or crontab entry that starts the
                        agent every 10 minutes if it is not running
                        (--remove: take it out; --use crontab: pick one)
  version               print the agent's version
  kubernetes manifest --server URL
                        print the manifests that run the agent in a
                        Kubernetes namespace, each job as a pod

run and start serve every enrolled server; --server URL serves only
that one. enroll and remove without --server mean the one server
enrolled, when there is just one.

run exits 4 when no server it serves accepts the agent, or --server
names one it is not enrolled with. It no longer exits 3 when another
agent serves the cluster: it waits, and serves the cluster once that
agent's lease runs out, so an agent keepalive starts on a second login
node stays running, as a standby.

run, start and enroll take --cache-limit SIZE (2G, 500M) to keep the
input cache, ~/.cache/htcondor-site-agent, smaller than 2 GiB, and
--slurm-bin-dir DIR to run sbatch and the other Slurm commands from DIR
instead of from PATH. keepalive takes both, for the agent it starts.
They also take --batch-system slurm or htcondor, to send jobs there
when the login node has both, or local, to run jobs on this host
directly where it has no batch system. enroll keeps the choice for the
agents it and keepalive start (--batch-system auto: forget it), and asks
whether to run jobs directly when it finds no batch system.

In a Kubernetes namespace, run --batch-system kubernetes runs each job
as a pod there, and waits to be enrolled; kubernetes manifest prints
what runs it. Its pods' stage-in and stage-out containers run this
program too.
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
	// "site-agent" before the command is the server binary's way in;
	// accepted here too, so the same command line runs whichever build
	// a self-update left in place.
	if len(args) > 0 && args[0] == "site-agent" {
		prefix, args = append(slices.Clone(prefix), args[0]), args[1:]
	}
	commandName = strings.Join(append([]string{filepath.Base(os.Args[0])}, prefix...), " ")
	usage := strings.ReplaceAll(usageText, "htcondor-site-agent", commandName)
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	cmd, args := args[0], args[1:]
	if code, ok := podCommand(cmd, args, stdout, stderr); ok {
		return code
	}
	fl, code, done := parseCommand(cmd, args, usage, stdout, stderr)
	if done {
		return code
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

	srv := ""
	if fl.server != "" {
		if srv, err = NormalizeServer(fl.server); err != nil {
			return fail(stderr, err)
		}
	}
	switch cmd {
	case "stop":
		return fail(stderr, d.Stop(stdout))
	case "status":
		return fail(stderr, statusCommand(d, store, srv, stdout))
	case "servers":
		return fail(stderr, serversCommand(d, store, stdout))
	case "keepalive":
		// No --server: the agent it starts serves every server.
		command := append(append([]string{exe}, prefix...), "start", "--if-not-running")
		command = append(command, fl.carried()...)
		k := NewKeepalive(stateDir, command, stdout)
		k.Use = fl.use
		k.SlurmBinDir = fl.slurmBinDir
		if fl.remove {
			return fail(stderr, k.Remove(context.Background()))
		}
		return fail(stderr, k.Add(context.Background()))
	case "enroll", "remove":
		if srv == "" {
			if srv, err = soleServer(store, cmd); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
				return exitUsage
			}
		}
	case "run", "start":
		only := srv
		if cmd == "start" && fl.ifNotRunning {
			// Keepalive's start. Entries written when an agent served one
			// server name it; the agent now serves them all.
			only = ""
		}
		// --server naming a server not enrolled is the agent's to
		// refuse (run exits 4, start 1), as before. An agent in a pod
		// waits to be enrolled.
		if only == "" && !fl.inPod(cmd) {
			if err := checkEnrolled(store); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", commandName, err)
				return exitUsage
			}
		}
		srv = only
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	prober := fl.prober(stateDir)
	kubeCfg, err := fl.kubeConfig(cmd, prober.BatchSystem, stateDir)
	if err != nil {
		return fail(stderr, err)
	}
	cfg := Config{
		Kube:        kubeCfg,
		Server:      srv,
		Store:       store,
		Prober:      prober,
		StateDir:    stateDir,
		CacheLimit:  fl.limitBytes,
		SlurmBinDir: fl.slurmBinDir,
		Logger:      slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: fl.logLevel()})),
		Out:         stdout,
	}
	runArgs := func(only string) []string {
		args := append(slices.Clone(prefix), "run")
		if only != "" {
			args = append(args, "--server", only)
		}
		return append(args, fl.carried()...)
	}

	switch cmd {
	case "enroll":
		d.Args = runArgs("")
		cfg.Ask = terminalAsk()
		return fail(stderr, enrollCommand(ctx, d, cfg, fl.noStart, fl.batchSystem, stdout))
	case "remove":
		d.Args = runArgs("")
		return fail(stderr, removeCommand(ctx, d, store, srv, stdout))
	case "run":
		return fail(stderr, runCommand(ctx, d, cfg, ServeOptions{Only: srv, Sessions: InheritedSessions(),
			WaitEnrolled: fl.inPod(cmd)}))
	default: // start
		d.Args = runArgs(srv)
		return fail(stderr, d.Start(fl.ifNotRunning, nil, stdout))
	}
}

// podCommand runs the commands that need no enrollment: the stagers in
// a job's pod, and kubernetes manifest. ok is false for any other.
func podCommand(cmd string, args []string, stdout, stderr io.Writer) (code int, ok bool) {
	switch cmd {
	case "stage-in", "stage-out":
		return stageCommand(cmd, args, stderr), true
	case "kubernetes":
		return kubernetesCommand(args, stdout, stderr), true
	}
	return 0, false
}

// prober is the prober for a command: it sends jobs to the batch system
// named, else to the one chosen at enrollment, else to the one found.
func (fl cmdFlags) prober(stateDir string) *Prober {
	prober := NewProber()
	prober.Runner = ExecRunner{SlurmBinDir: fl.slurmBinDir}
	prober.BatchSystem = fl.batchSystem
	if prober.BatchSystem == "" {
		prober.BatchSystem = loadBatchChoice(stateDir)
	}
	if prober.BatchSystem == batchAuto {
		prober.BatchSystem = ""
	}
	return prober
}

func (fl cmdFlags) logLevel() slog.Level {
	if fl.debug {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

// soleServer is the server enroll or remove means without --server:
// the one enrolled.
func soleServer(store *CredStore, cmd string) (string, error) {
	all, err := store.List()
	if err != nil {
		return "", err
	}
	switch len(all) {
	case 1:
		for s := range all {
			return s, nil
		}
	case 0:
		if cmd == "enroll" {
			return "", fmt.Errorf("no server given. Enroll with:\n\n    %s enroll --server https://your-access-point", commandName)
		}
		return "", errors.New("the agent is enrolled with no server")
	}
	return "", fmt.Errorf("the agent is enrolled with %s; say which with --server", strings.Join(sortedServers(all), " and "))
}

func sortedServers(all map[string]CredEntry) []string {
	out := make([]string, 0, len(all))
	for s := range all {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// checkEnrolled says what to do when no server is enrolled.
func checkEnrolled(store *CredStore) error {
	all, err := store.List()
	if err != nil || len(all) > 0 {
		return err
	}
	return fmt.Errorf("the agent is enrolled with no server. Enroll first:\n\n    %s enroll --server https://your-access-point", commandName)
}

// cmdFlags are a command's flags.
type cmdFlags struct {
	server, cacheLimit, use, slurmBinDir string
	batchSystem                          string
	noStart, ifNotRunning, debug, remove bool
	limitBytes                           int64
	// For run --batch-system kubernetes.
	stagerImage, defaultImage, gpuResource string
	jobUser                                string
	kubeAPI, kubeTokenFile, kubeCAFile     string
	namespace                              string
}

// inPod reports whether cmd runs the agent that sends jobs to
// Kubernetes: it waits to be enrolled, by kubectl exec, once it runs.
func (fl cmdFlags) inPod(cmd string) bool {
	return cmd == "run" && fl.batchSystem == siteagent.BatchSystemKubernetes
}

// kubeConfig configures the kubernetes batch system when jobs go there:
// the pod's own ServiceAccount unless the flags say otherwise. The run
// in the pod keeps the choice, so enroll, run there too, sends jobs to
// Kubernetes as well.
func (fl cmdFlags) kubeConfig(cmd, batchSystem, stateDir string) (*KubeConfig, error) {
	if batchSystem != siteagent.BatchSystemKubernetes {
		return nil, nil
	}
	k := &KubeConfig{StagerImage: fl.stagerImage, DefaultImage: fl.defaultImage, GPUResource: fl.gpuResource,
		API: kube.Config{Server: fl.kubeAPI, TokenFile: fl.kubeTokenFile, CAFile: fl.kubeCAFile, Namespace: fl.namespace}}
	if k.StagerImage == "" {
		k.StagerImage = DefaultAgentImage()
	}
	if fl.jobUser != "" {
		var err error
		if k.JobUID, k.JobGID, err = ParseJobUser(fl.jobUser); err != nil {
			return nil, err
		}
	}
	if fl.inPod(cmd) {
		if err := saveBatchChoice(stateDir, fl.batchSystem); err != nil {
			return nil, err
		}
	}
	return k, nil
}

// carried are the flags the agent started in the background, or by
// keepalive, is given.
func (fl cmdFlags) carried() []string {
	var args []string
	if fl.cacheLimit != "" {
		args = append(args, "--cache-limit", fl.cacheLimit)
	}
	if fl.slurmBinDir != "" {
		args = append(args, "--slurm-bin-dir", fl.slurmBinDir)
	}
	if fl.batchSystem != "" {
		args = append(args, "--batch-system", fl.batchSystem)
	}
	return args
}

// parseCommand reads cmd's flags. done says the command line is
// answered already (version, help, a usage error), with code.
func parseCommand(cmd string, args []string, usage string, stdout, stderr io.Writer) (cmdFlags, int, bool) {
	var fl cmdFlags
	fs := flag.NewFlagSet(commandName+" "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&fl.server, "server", "", "the HTCondor API server's URL")
	cacheFlag := func() {
		fs.StringVar(&fl.cacheLimit, "cache-limit", "", "the input cache's limit on disk, as 2G or 500M (default 2G)")
		fs.StringVar(&fl.slurmBinDir, "slurm-bin-dir", "", "the directory to run sbatch and the other Slurm commands from (default: PATH)")
		fs.StringVar(&fl.batchSystem, "batch-system", "", "the batch system to send jobs to: slurm, htcondor, or local to run "+
			"jobs on this host directly (default: the one chosen at enrollment, else the one found, Slurm first; auto: the one found)")
	}
	switch cmd {
	case "enroll":
		fs.BoolVar(&fl.noStart, "no-start", false, "do not start the agent after enrolling")
		cacheFlag()
	case "start":
		fs.BoolVar(&fl.ifNotRunning, "if-not-running", false, "succeed without starting another if the agent already runs")
		cacheFlag()
	case "run":
		fs.BoolVar(&fl.debug, "debug", false, "log more")
		cacheFlag()
		fs.StringVar(&fl.stagerImage, "stager-image", "", "kubernetes: the image of each job's stage-in and stage-out "+
			"containers, the agent's own (default "+DefaultAgentImage()+")")
		fs.StringVar(&fl.defaultImage, "default-image", "", "kubernetes: the image to run jobs that name none")
		fs.StringVar(&fl.gpuResource, "gpu-resource", "", "kubernetes: the resource a GPU request asks for (default nvidia.com/gpu)")
		fs.StringVar(&fl.jobUser, "job-user", "", "kubernetes: run each job, and its stagers, as this user: UID, UID:GID, "+
			"or stager (65532) (default: the job's image's user)")
		fs.StringVar(&fl.namespace, "namespace", "", "kubernetes: the namespace to run jobs in (default: the agent's own)")
		fs.StringVar(&fl.kubeAPI, "kube-api", "", "kubernetes: the API server's URL (default: the one the pod is given)")
		fs.StringVar(&fl.kubeTokenFile, "kube-token-file", "", "kubernetes: a file holding the ServiceAccount token "+
			"(default: the pod's own)")
		fs.StringVar(&fl.kubeCAFile, "kube-ca-file", "", "kubernetes: the API server's CA certificate (default: the pod's own)")
	case "keepalive":
		fs.BoolVar(&fl.remove, "remove", false, "take the entry out")
		fs.StringVar(&fl.use, "use", "", "the table to use: scrontab or crontab (default: scrontab if Slurm offers it)")
		cacheFlag()
	case "stop", "status", "servers", "remove":
	case "version", "--version", "-version":
		_, _ = fmt.Fprintf(stdout, "htcondor-site-agent %s\n", ReportedVersion())
		return fl, exitOK, true
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return fl, exitOK, true
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n\n%s", commandName, cmd, usage)
		return fl, exitUsage, true
	}
	if err := fs.Parse(args); err != nil {
		return fl, exitUsage, true
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "%s %s: unexpected argument %q\n", commandName, cmd, fs.Arg(0))
		return fl, exitUsage, true
	}
	if fl.cacheLimit != "" {
		n, err := ParseSize(fl.cacheLimit)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s %s: --cache-limit: %v\n", commandName, cmd, err)
			return fl, exitUsage, true
		}
		fl.limitBytes = n
	}
	if fl.slurmBinDir != "" && !filepath.IsAbs(fl.slurmBinDir) {
		_, _ = fmt.Fprintf(stderr, "%s %s: --slurm-bin-dir must be an absolute path, not %q\n", commandName, cmd, fl.slurmBinDir)
		return fl, exitUsage, true
	}
	if fl.batchSystem != "" && !slices.Contains(batchChoices, fl.batchSystem) {
		_, _ = fmt.Fprintf(stderr, "%s %s: --batch-system is slurm, htcondor, local, kubernetes or auto, not %q\n", commandName, cmd, fl.batchSystem)
		return fl, exitUsage, true
	}
	if fl.use != "" && fl.use != tableCrontab && fl.use != tableScrontab {
		_, _ = fmt.Fprintf(stderr, "%s keepalive: --use is scrontab or crontab, not %q\n", commandName, fl.use)
		return fl, exitUsage, true
	}
	return fl, 0, false
}

// runCommand runs the agent in the foreground, holding this host's pid
// file, and runs its new build in its place after a self-update.
func runCommand(ctx context.Context, d *Daemon, cfg Config, opts ServeOptions) error {
	lock, err := d.Lock()
	if err != nil {
		return err
	}
	defer lock.Release()
	err = Serve(ctx, cfg, opts)
	var re *RestartError
	if errors.As(err, &re) {
		// The new build takes the pid file as it starts.
		lock.Release()
		err = Restart(re, nil)
	}
	return err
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
