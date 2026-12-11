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

// The commands that add, remove and list servers, and how they reach
// the agent running on this host: it reads the credential store every
// storePoll and writes its status file, which these read back.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

// How long the commands wait on the running agent: for its status file
// (an agent that writes none is an older build), and for it to serve a
// server added or let go of one removed.
var (
	statusWait  = 5 * time.Second
	servingWait = time.Minute
	statusEvery = 200 * time.Millisecond
)

// runningStatus returns the running agent's status, waiting up to
// statusWait for it to write one; nil means an agent from before one
// agent served several servers.
func runningStatus(ctx context.Context, d *Daemon, pid int) *serveStatus {
	deadline := time.Now().Add(statusWait)
	for {
		if st, err := readStatus(d.StatusPath()); err == nil && st.PID == pid {
			return st
		}
		if time.Now().After(deadline) || pause(ctx, statusEvery) != nil {
			return nil
		}
	}
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// enrollCommand enrolls with cfg.Server. An agent running on this host
// serves the new server without a restart; one that cannot (an older
// build, or one run with --server for another server) is restarted to
// serve them all; with none running, one is started.
func enrollCommand(ctx context.Context, d *Daemon, cfg Config, noStart bool, batchSystem string, out io.Writer) error {
	// Before the save makes this server the current one.
	legacyJobsServer(cfg.StateDir, cfg.Store, "")
	srv := cfg.Server
	pid, running := d.Running()
	// A running agent opens the session; one opened here would hold
	// the cluster against it. One may start while the person approves
	// (keepalive), so this is asked again once the credentials are
	// saved.
	cfg.noSession = running
	cfg.agentRunning = func() bool { _, ok := d.Running(); return ok }
	res, err := Enroll(ctx, cfg)
	if err != nil {
		return err
	}
	// The batch system named on the command line, or chosen when none
	// was found, is kept for the agents started from now on. An agent
	// already running sends its jobs where it did, so it is restarted.
	choiceChanged := false
	if res.BatchSystem != "" {
		batchSystem = res.BatchSystem
	}
	if batchSystem != "" {
		before := loadBatchChoice(cfg.StateDir)
		if err := saveBatchChoice(cfg.StateDir, batchSystem); err != nil {
			return fmt.Errorf("enrolled, but keeping the batch system %s failed: %w", batchSystem, err)
		}
		choiceChanged = before != loadBatchChoice(cfg.StateDir)
	}
	// States the agent reported before the save are from before these
	// credentials.
	enrolled := res.Saved
	if res.SessionID == "" && !running {
		pid, running = d.Running()
	}
	var st *serveStatus
	if running {
		st = runningStatus(ctx, d, pid)
	}
	switch {
	case running && st != nil && (st.Only == "" || st.Only == srv) && !choiceChanged:
		_, _ = fmt.Fprintf(out, "\nEnrolled with %s. The agent running on this host (pid %d) serves it too.\n", srv, pid)
		return waitServing(ctx, d, cfg.Store, srv, enrolled, out)
	case running:
		what := "is an older version, which serves one server"
		switch {
		case choiceChanged:
			what = "sends jobs to the batch system it started with"
		case st != nil:
			what = "serves only " + st.Only
		}
		why := "to serve every enrolled server"
		if choiceChanged {
			why = "to look for the batch system again"
			if c := loadBatchChoice(cfg.StateDir); c != "" {
				why = "to send jobs to " + c
			}
		}
		if noStart {
			_, _ = fmt.Fprintf(out, "\nEnrolled with %s. The agent running on this host (pid %d) %s; "+
				"%s, restart it:\n\n    %s stop && %s start\n", srv, pid, what, why, commandName, commandName)
			return nil
		}
		_, _ = fmt.Fprintf(out, "\nEnrolled with %s. The agent running on this host (pid %d) %s; "+
			"restarting it %s.\n", srv, pid, what, why)
		if err := d.Stop(out); err != nil {
			return err
		}
		var env []string
		if st != nil {
			sessions := map[string]string{}
			for s, ss := range st.Servers {
				if ss.Session != "" {
					sessions[s] = ss.Session
				}
			}
			env = append(env, SessionsEnv(sessions))
		}
		if err := d.Start(false, env, out); err != nil {
			return err
		}
		return waitServing(ctx, d, cfg.Store, srv, enrolled, out)
	case noStart:
		_, _ = fmt.Fprintf(out, "Start the agent with: %s start\n", commandName)
		return nil
	default:
		err := d.Start(false, []string{SessionsEnv(map[string]string{srv: res.SessionID})}, out)
		if errors.Is(err, ErrAlreadyRunning) {
			// Started since the credentials were saved.
			_, _ = fmt.Fprintf(out, "\nEnrolled with %s. An agent started on this host meanwhile; it serves it too.\n", srv)
			return waitServing(ctx, d, cfg.Store, srv, enrolled, out)
		}
		return err
	}
}

// waitServing waits for the running agent to open srv's session, and
// says how that went. A state older than since is the one before the
// enrollment.
func waitServing(ctx context.Context, d *Daemon, store *CredStore, srv string, since time.Time, out io.Writer) error {
	deadline := time.Now().Add(servingWait)
	for {
		pid, ok := d.Running()
		if !ok {
			// It stopped before it saw the new server (nothing else was
			// left to serve); start it again.
			_, _ = fmt.Fprintln(out, "The agent had stopped; starting it again.")
			return d.Start(true, nil, out)
		}
		if st, err := readStatus(d.StatusPath()); err == nil && st.PID == pid {
			ss, ok := st.Servers[srv]
			fresh := ok && !ss.Since.Before(since)
			switch {
			case ok && (ss.State == stateUp || ss.State == stateOutdated):
				msg := "It is serving " + srv
				if e, _ := store.Load(srv); e != nil && e.Cluster != "" {
					msg = fmt.Sprintf("It serves cluster %q for %s at %s", e.Cluster, e.Owner, srv)
				}
				if ss.State == stateOutdated {
					msg += ", once it has updated itself to the version the server requires"
				}
				_, _ = fmt.Fprintln(out, msg+".")
				return nil
			case fresh && ss.State == stateWaiting:
				_, _ = fmt.Fprintf(out, "It will serve %s when the cluster is free: %s\n", srv, ss.Error)
				return nil
			case fresh && ss.State == stateStopped:
				return fmt.Errorf("the agent could not serve %s: %s", srv, ss.Error)
			}
		}
		if time.Now().After(deadline) {
			_, _ = fmt.Fprintf(out, "It has not opened a session with %s yet. See: %s servers, and its log, %s\n", srv, commandName, d.LogPath())
			return nil
		}
		if err := pause(ctx, statusEvery); err != nil {
			return err
		}
	}
}

// removeCommand forgets srv's credentials. The running agent lets the
// server go; an older one, which cannot, is restarted.
func removeCommand(ctx context.Context, d *Daemon, store *CredStore, srv string, out io.Writer) error {
	e, err := store.Load(srv)
	if err != nil {
		return err
	}
	if e == nil {
		_, _ = fmt.Fprintf(out, "The agent is not enrolled with %s.\n", srv)
		return nil
	}
	if err := store.Forget(srv); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Removed the credentials for %s. Its jobs' directories are kept.\n", srv)
	pid, running := d.Running()
	if !running {
		return nil
	}
	left, err := store.List()
	if err != nil {
		return err
	}
	if runningStatus(ctx, d, pid) == nil {
		_, _ = fmt.Fprintf(out, "The agent running on this host (pid %d) is an older version; restarting it.\n", pid)
		if err := d.Stop(out); err != nil {
			return err
		}
		if len(left) == 0 {
			return nil
		}
		return d.Start(false, nil, out)
	}
	deadline := time.Now().Add(servingWait)
	for {
		p, ok := d.Running()
		if !ok || p != pid {
			_, _ = fmt.Fprintln(out, "The agent has stopped: it serves no other server.")
			return nil
		}
		if st, err := readStatus(d.StatusPath()); err == nil && st.PID == pid {
			if _, serving := st.Servers[srv]; !serving {
				_, _ = fmt.Fprintf(out, "The agent running on this host (pid %d) no longer serves %s.\n", pid, srv)
				return nil
			}
		}
		if time.Now().After(deadline) {
			_, _ = fmt.Fprintf(out, "The agent running on this host (pid %d) still serves %s; see its log, %s\n", pid, srv, d.LogPath())
			return nil
		}
		if err := pause(ctx, statusEvery); err != nil {
			return err
		}
	}
}

// sessionText says how the agent's session with srv is: from the
// status file of the agent running here.
func sessionText(st *serveStatus, pid int, running bool, srv string) string {
	switch {
	case !running:
		if st != nil {
			if ss, ok := st.Servers[srv]; ok && ss.Error != "" {
				return "agent not running (last: " + ss.State + ": " + ss.Error + ")"
			}
		}
		return "agent not running"
	case st == nil || st.PID != pid:
		return "unknown (the running agent is an older version)"
	}
	if st.Only != "" && st.Only != srv {
		return "not served (the agent runs with --server " + st.Only + ")"
	}
	ss, ok := st.Servers[srv]
	if !ok {
		return "not served yet"
	}
	if ss.Error == "" {
		return ss.State
	}
	return ss.State + ": " + ss.Error
}

func statusCommand(d *Daemon, store *CredStore, only string, out io.Writer) error {
	all, err := store.List()
	if err != nil {
		return err
	}
	pid, running := d.Running()
	st, _ := readStatus(d.StatusPath())
	if running {
		_, _ = fmt.Fprintf(out, "Running:     yes, pid %d\n", pid)
	} else {
		_, _ = fmt.Fprintln(out, "Running:     no")
	}
	_, _ = fmt.Fprintf(out, "Credentials: %s\n", store.Path)
	_, _ = fmt.Fprintf(out, "Log:         %s\n", d.LogPath())
	servers := sortedServers(all)
	if only != "" {
		servers = []string{only}
	}
	if len(servers) == 0 {
		_, _ = fmt.Fprintln(out, "Enrolled:    no")
	}
	for _, s := range servers {
		_, _ = fmt.Fprintf(out, "\nServer:      %s\n", s)
		e, ok := all[s]
		if !ok {
			_, _ = fmt.Fprintln(out, "Enrolled:    no")
			continue
		}
		_, _ = fmt.Fprintf(out, "Enrolled:    yes, since %s\n", e.PersistedAt.Local().Format("2006-01-02 15:04"))
		if e.Cluster != "" {
			_, _ = fmt.Fprintf(out, "Cluster:     %s (owner %s)\n", e.Cluster, e.Owner)
		}
		_, _ = fmt.Fprintf(out, "Session:     %s\n", sessionText(st, pid, running, s))
		if st != nil {
			if ss, ok := st.Servers[s]; ok && ss.JobsDir != "" {
				_, _ = fmt.Fprintf(out, "Jobs:        %s\n", ss.JobsDir)
			}
		}
	}
	return nil
}

func serversCommand(d *Daemon, store *CredStore, out io.Writer) error {
	all, err := store.List()
	if err != nil {
		return err
	}
	if len(all) == 0 {
		_, _ = fmt.Fprintf(out, "The agent is enrolled with no server. Enroll with: %s enroll --server URL\n", commandName)
		return nil
	}
	pid, running := d.Running()
	st, _ := readStatus(d.StatusPath())
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "SERVER\tCLUSTER\tSESSION")
	for _, s := range slices.Sorted(maps.Keys(all)) {
		cluster := all[s].Cluster
		if cluster == "" {
			cluster = "-"
		}
		text := sessionText(st, pid, running, s)
		if len(text) > 160 {
			text = text[:157] + "..."
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", s, cluster, strings.ReplaceAll(text, "\t", " "))
	}
	return tw.Flush()
}
