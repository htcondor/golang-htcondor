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

// keepalive: a cron entry that starts the agent every 10 minutes if it
// is not running, so it comes back after a login node reboots. The login
// node's crontab, else Slurm's scrontab, else the line to add by hand.
//
// The entry runs a small script in the state directory, which carries
// the environment the agent needs and cron does not give: PATH (where
// sbatch is), $SCRATCH (where the jobs are), the XDG directories (where
// the credentials are), any proxy settings, and the user's SBATCH_*
// defaults (SBATCH_ACCOUNT, ...).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// keepaliveMarker starts the comment line before the agent's entry. A
// table line that starts with it is the agent's; nothing else is
// touched.
const keepaliveMarker = "# htcondor-site-agent keepalive"

// keepaliveSchedule is every 10 minutes.
const keepaliveSchedule = "*/10 * * * *"

// keepaliveEnv are the variables the script carries from the shell that
// ran keepalive, with every SBATCH_* variable.
var keepaliveEnv = []string{
	"PATH", "SCRATCH", "SLURM_CONF",
	"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME",
	"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy",
}

// Cron tables.
const (
	tableScrontab = "scrontab"
	tableCrontab  = "crontab"
)

// TableRunner runs a cron command with stdin, no shell.
type TableRunner func(ctx context.Context, stdin []byte, path string, args ...string) (stdout, stderr []byte, err error)

// Keepalive adds or removes the agent's cron entry.
type Keepalive struct {
	// Dir is the state directory, where the script goes.
	Dir string
	// Command is the agent's start command: its executable and any
	// arguments before "start" (["/home/u/.local/bin/htcondor-api",
	// "site-agent"]), then the start arguments.
	Command []string
	// Getenv reads the environment the script carries; Environ lists
	// it, for the SBATCH_* variables.
	Getenv  func(string) string
	Environ func() []string
	// LookPath and Run find and run crontab and scrontab.
	LookPath func(string) (string, error)
	Run      TableRunner
	// Use forces a table: "scrontab" or "crontab". Empty picks.
	Use string
	// SlurmBinDir, when set, is where scrontab is (--slurm-bin-dir).
	SlurmBinDir string
	Out         io.Writer
}

// NewKeepalive returns a Keepalive that runs the real commands.
func NewKeepalive(dir string, command []string, out io.Writer) *Keepalive {
	return &Keepalive{
		Dir:      dir,
		Command:  command,
		Getenv:   os.Getenv,
		Environ:  os.Environ,
		LookPath: exec.LookPath,
		Run:      runTable,
		Out:      out,
	}
}

func runTable(ctx context.Context, stdin []byte, path string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // crontab or scrontab, found on PATH
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	err := cmd.Run()
	return out.Bytes(), errb.Bytes(), err
}

// ScriptPath is the script the entry runs.
func (k *Keepalive) ScriptPath() string { return filepath.Join(k.Dir, "keepalive.sh") }

// entry is the agent's block in a table.
func (k *Keepalive) entry(table string) []string {
	lines := []string{keepaliveMarker + ": starts the agent if it is not running. " +
		"Remove with: " + commandName + " keepalive --remove"}
	if table == tableScrontab {
		lines = append(lines, "#SCRON --job-name=htcondor-site-agent-keepalive --time=00:05:00")
	}
	return append(lines, keepaliveSchedule+" /bin/sh "+shellQuote(k.ScriptPath()))
}

// script is the keepalive script: the environment, then the start
// command. Its output is kept only when the start fails.
func (k *Keepalive) script() string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Written by " + commandName + " keepalive; cron runs it every 10 minutes.\n")
	names := slices.Clone(keepaliveEnv)
	if k.Environ != nil {
		var sbatch []string
		for _, kv := range k.Environ() {
			if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "SBATCH_") && shellName.MatchString(name) {
				sbatch = append(sbatch, name)
			}
		}
		slices.Sort(sbatch)
		names = append(names, slices.Compact(sbatch)...)
	}
	for _, name := range names {
		if v := k.Getenv(name); v != "" {
			fmt.Fprintf(&b, "%s=%s; export %s\n", name, shellQuote(v), name)
		}
	}
	quoted := make([]string, len(k.Command))
	for i, a := range k.Command {
		quoted[i] = shellQuote(a)
	}
	log := shellQuote(filepath.Join(k.Dir, "keepalive.log"))
	fmt.Fprintf(&b, "out=$(%s 2>&1) || printf '%%s %%s\\n' \"$(date)\" \"$out\" >> %s\n", strings.Join(quoted, " "), log)
	return b.String()
}

// shellName is a name sh can assign.
var shellName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// shellQuote quotes s for sh.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("/._-=:,+@%", r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// pick finds the table to use: the login node's crontab, else Slurm's
// scrontab. crontab comes first because an scrontab entry runs as a batch
// job, usually on a compute node, and the agent it starts dies when that
// job ends. scrontab is for sites that turn crontab off. It returns the
// table, its path and its current contents, or "" when neither works.
func (k *Keepalive) pick(ctx context.Context) (table, path string, current []byte, why []string) {
	order := []string{tableCrontab, tableScrontab}
	if k.Use != "" {
		order = []string{k.Use}
	}
	for _, t := range order {
		p, err := k.lookPath(t)
		if err != nil {
			why = append(why, err.Error())
			continue
		}
		cur, ok, reason := k.list(ctx, p)
		if !ok {
			why = append(why, t+": "+reason)
			continue
		}
		return t, p, cur, why
	}
	return "", "", nil, why
}

// lookPath finds table t's command: scrontab in SlurmBinDir when that
// is set, else on PATH.
func (k *Keepalive) lookPath(t string) (string, error) {
	if t == tableScrontab && k.SlurmBinDir != "" {
		p := filepath.Join(k.SlurmBinDir, t)
		if fi, err := os.Stat(p); err != nil || fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s is not an executable in %s (--slurm-bin-dir)", t, k.SlurmBinDir)
		}
		return p, nil
	}
	p, err := k.LookPath(t)
	if err != nil {
		return "", fmt.Errorf("%s is not on PATH", t)
	}
	return p, nil
}

// list reads a table. An empty table ("no crontab for <user>") is a
// table that works.
func (k *Keepalive) list(ctx context.Context, path string) ([]byte, bool, string) {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, errb, err := k.Run(cctx, nil, path, "-l")
	if err == nil {
		return out, true, ""
	}
	both := string(out) + string(errb)
	if strings.Contains(both, "no crontab for") {
		return nil, true, ""
	}
	return nil, false, strings.TrimSpace(firstLine(strings.TrimSpace(both) + "\n" + err.Error()))
}

// install writes table through the tool's stdin.
func (k *Keepalive) install(ctx context.Context, path string, table []byte) error {
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, errb, err := k.Run(cctx, table, path, "-")
	if err != nil {
		msg := strings.TrimSpace(string(errb) + " " + string(out))
		return fmt.Errorf("%s -: %s (%w)", filepath.Base(path), msg, err)
	}
	return nil
}

// withoutEntry returns table with the agent's block taken out: the
// marker line, any #SCRON lines after it, and the line they precede.
// Every other byte is kept as it was.
func withoutEntry(table []byte) (out []byte, found bool) {
	lines := strings.SplitAfter(string(table), "\n")
	var b strings.Builder
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], keepaliveMarker) {
			b.WriteString(lines[i])
			continue
		}
		found = true
		j := i + 1
		for j < len(lines) && strings.HasPrefix(lines[j], "#SCRON") {
			j++
		}
		// The entry itself, unless the block was cut short by hand.
		if j < len(lines) && strings.Contains(lines[j], "keepalive.sh") {
			j++
		}
		i = j - 1
	}
	return []byte(b.String()), found
}

// Add writes the script and puts the entry in the table, replacing the
// agent's earlier entry if there is one. With no table it can use, it
// prints the line to add by hand.
func (k *Keepalive) Add(ctx context.Context) error {
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(k.ScriptPath(), []byte(k.script()), 0o700); err != nil {
		return fmt.Errorf("writing %s: %w", k.ScriptPath(), err)
	}
	table, path, cur, why := k.pick(ctx)
	if table == "" {
		_, _ = fmt.Fprintf(k.Out, "Neither scrontab nor crontab can be used here (%s).\n"+
			"Add this line to whatever runs commands on a schedule on this login node:\n\n    %s\n",
			strings.Join(why, "; "), k.entry(tableCrontab)[1])
		return nil
	}
	rest, had := withoutEntry(cur)
	next := append([]byte(nil), rest...)
	if len(next) > 0 && next[len(next)-1] != '\n' {
		next = append(next, '\n')
	}
	next = append(next, []byte(strings.Join(k.entry(table), "\n")+"\n")...)
	if err := k.install(ctx, path, next); err != nil {
		return err
	}
	verb := "Added"
	if had {
		verb = "Updated"
	}
	_, _ = fmt.Fprintf(k.Out, "%s the %s entry that starts the agent every 10 minutes if it is not running.\n", verb, table)
	if table == tableScrontab {
		_, _ = fmt.Fprintf(k.Out, "It runs as a Slurm job. If this cluster's scrontab jobs cannot reach the network or are "+
			"stopped when they end, use the login node's crontab instead:\n\n    %s keepalive --remove && %s keepalive --use crontab\n",
			commandName, commandName)
	}
	return nil
}

// Remove takes the entry out of every table that has it, and removes
// the script.
func (k *Keepalive) Remove(ctx context.Context) error {
	removed := false
	var errs []error
	for _, t := range []string{tableScrontab, tableCrontab} {
		path, err := k.lookPath(t)
		if err != nil {
			continue
		}
		cur, ok, _ := k.list(ctx, path)
		if !ok {
			continue
		}
		rest, had := withoutEntry(cur)
		if !had {
			continue
		}
		if err := k.install(ctx, path, rest); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = true
		_, _ = fmt.Fprintf(k.Out, "Removed the %s entry.\n", t)
	}
	if err := os.Remove(k.ScriptPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if !removed && len(errs) == 0 {
		_, _ = fmt.Fprintln(k.Out, "There was no keepalive entry.")
	}
	return errors.Join(errs...)
}
