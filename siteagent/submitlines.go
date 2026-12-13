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

package siteagent

// Extra submit lines: what batch_extra_submit_args carries for a cluster
// that runs HTCondor. The agent adds each one to the submit description
// of the job it submits to the cluster's own schedd; these are the rules
// every hop (GAHP, server, agent) holds them to.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Batch systems the agent submits jobs to.
const (
	BatchSystemSlurm    = "slurm"
	BatchSystemHTCondor = "htcondor"
	// BatchSystemLocal is no batch system: the agent runs each job on
	// its own host, as a process of its own. Only ever chosen, never
	// found (--batch-system local).
	BatchSystemLocal = "local"
	// BatchSystemKubernetes runs each job as a pod in the namespace
	// the agent runs in. Only ever chosen (--batch-system kubernetes).
	BatchSystemKubernetes = "kubernetes"
)

// MaxSubmitLine bounds one extra submit line.
const MaxSubmitLine = 1024

// SiteAgentAttrPrefix starts the job attributes the agent sets on the
// jobs it submits to an HTCondor cluster (SiteAgentKey, ...).
const SiteAgentAttrPrefix = "SiteAgent"

var submitNamePattern = regexp.MustCompile(`^(\+|[Mm][Yy]\.)?[A-Za-z_][A-Za-z0-9_]*$`)

// refusedSubmitCommands are submit commands an extra line may not set,
// by their name lower-cased without underscores, with why.
var refusedSubmitCommands = map[string]string{}

// refusedSubmitAttrs are job attributes an extra line may not set with
// +Name or MY.Name, lower-cased, with why.
var refusedSubmitAttrs = map[string]string{}

func init() {
	sets := "the agent sets it"
	tracking := "the agent could no longer follow the job"
	files := "the agent sets how the job's files move"
	directive := "the agent passes on only name = value lines"
	for why, names := range map[string][]string{
		sets: {"universe", "executable", "arguments", "arguments2", "args", "initialdir", "initial_dir", "iwd", "job_iwd",
			"input", "stdin", "output", "stdout", "error", "stderr", "batch_name", "allowed_execute_duration",
			"request_cpus", "request_memory", "request_gpus", "require_gpus"},
		tracking: {"log", "log_xml", "dagman_log", "queue", "hold", "leave_in_queue", "on_exit_remove", "notification",
			"notify_user", "noop_job", "deferral_time", "deferral_window", "deferral_prep_time"},
		files: {"transfer_executable", "should_transfer_files", "when_to_transfer_output", "transfer_input_files",
			"transfer_output_files", "transfer_output_remaps", "transfer_input", "transfer_output", "transfer_error",
			"preserve_relative_paths", "stream_output", "stream_error", "output_destination", "output_directory"},
		directive: {"include", "if", "elif", "else", "endif", "warning"},
	} {
		for _, n := range names {
			refusedSubmitCommands[strings.ReplaceAll(n, "_", "")] = why
		}
	}
	for why, names := range map[string][]string{
		sets: {"Cmd", "Args", "Arguments", "Iwd", "In", "Out", "Err", "JobUniverse", "JobBatchName",
			"AllowedExecuteDuration", "RequestCpus", "RequestMemory", "RequestGPUs", "RequireGPUs", "Owner",
			"ClusterId", "ProcId", "JobStatus"},
		tracking: {"UserLog", "UserLogUseXML", "DAGManNodesLog", "LeaveJobInQueue", "OnExitRemove", "JobNotification",
			"NotifyUser", "DeferralTime", "DeferralWindow", "DeferralPrepTime"},
		files: {"TransferIn", "TransferOut", "TransferErr", "TransferInput", "TransferOutput", "TransferExecutable",
			"ShouldTransferFiles", "WhenToTransferOutput", "TransferOutputRemaps", "PreserveRelativePaths",
			"StreamOut", "StreamErr", "OutputDestination"},
		"set the requirements with requirements = ..., which the agent adds to its own": {"Requirements"},
	} {
		for _, n := range names {
			refusedSubmitAttrs[strings.ToLower(n)] = why
		}
	}
}

// ParseSubmitLine reads one extra submit line, "name = value": name is
// a submit command, or +Attr or MY.Attr for a job attribute. It refuses
// what would change how the agent runs or follows the job, a $ (submit
// would expand it as a macro), and anything but one name = value line.
func ParseSubmitLine(line string) (name, value string, err error) {
	switch {
	case len(line) > MaxSubmitLine:
		return "", "", fmt.Errorf("extra submit line %.40q... is longer than %d bytes", line, MaxSubmitLine)
	case strings.ContainsFunc(line, func(r rune) bool { return (r < 0x20 && r != '\t') || r == 0x7f }):
		return "", "", fmt.Errorf("extra submit line %q has a control character or a line break", line)
	case strings.Contains(line, "$"):
		return "", "", fmt.Errorf("extra submit line %q has a $, which submit would expand as a macro", line)
	case strings.HasSuffix(strings.TrimSpace(line), `\`):
		return "", "", fmt.Errorf("extra submit line %q ends with a backslash, which joins it to the next line", line)
	}
	n, v, ok := strings.Cut(line, "=")
	name, value = strings.TrimSpace(n), strings.TrimSpace(v)
	if !ok || !submitNamePattern.MatchString(name) {
		return "", "", fmt.Errorf("extra submit line %q is not name = value", line)
	}
	if strings.HasPrefix(value, "=") || strings.HasPrefix(value, "@") || strings.HasSuffix(name, "@") {
		return "", "", fmt.Errorf("extra submit line %q is not name = value", line)
	}
	if value == "" {
		return "", "", fmt.Errorf("extra submit line %q has no value", line)
	}
	if why := refusedSubmitName(name); why != "" {
		return "", "", fmt.Errorf("extra submit line %q: %s cannot be set: %s", line, name, why)
	}
	return name, value, nil
}

// submitAttr is the attribute a +Attr or MY.Attr name sets, or "".
func submitAttr(name string) string {
	switch {
	case strings.HasPrefix(name, "+"):
		return name[1:]
	case len(name) > 3 && strings.EqualFold(name[:3], "my."):
		return name[3:]
	}
	return ""
}

// submitKey is name as one key for +X, MY.X and X alike, lower-cased.
func submitKey(name string) string {
	if attr := submitAttr(name); attr != "" {
		name = attr
	}
	return strings.ToLower(name)
}

// refusedSubmitName says why name cannot be set by an extra line, or "".
func refusedSubmitName(name string) string {
	if attr := submitAttr(name); attr != "" {
		lower := strings.ToLower(attr)
		if strings.HasPrefix(lower, strings.ToLower(SiteAgentAttrPrefix)) {
			return "the agent marks its jobs with the " + SiteAgentAttrPrefix + " attributes"
		}
		return refusedSubmitAttrs[lower]
	}
	cmd := strings.ReplaceAll(strings.ToLower(name), "_", "")
	if why := refusedSubmitCommands[cmd]; why != "" {
		return why
	}
	if strings.HasPrefix(cmd, "cron") {
		return "the agent could no longer follow the job"
	}
	// condor_submit takes many attribute names bare (TransferOut,
	// LeaveJobInQueue); requirements = ... is the one the agent adds to.
	if lower := strings.ToLower(name); lower != "requirements" {
		return refusedSubmitAttrs[lower]
	}
	return ""
}

// SplitSubmitLines splits batch_extra_submit_args for an HTCondor
// cluster into its lines: at line breaks, and at the two characters \n,
// as the blahp's HTCondor backend reads it. Blank lines are dropped.
func SplitSubmitLines(raw string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(raw, `\n`, "\n"), "\n") {
		if l = strings.TrimSpace(strings.TrimSuffix(l, "\r")); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// CheckSubmitLines checks extra submit lines: at most MaxExtraArgs, each
// one ParseSubmitLine takes, no name twice.
func CheckSubmitLines(lines []string) error {
	if len(lines) > MaxExtraArgs {
		return fmt.Errorf("%d extra submit lines; at most %d", len(lines), MaxExtraArgs)
	}
	seen := map[string]bool{}
	for _, l := range lines {
		name, _, err := ParseSubmitLine(l)
		if err != nil {
			return err
		}
		key := submitKey(name)
		if seen[key] {
			return fmt.Errorf("extra submit lines set %s twice", name)
		}
		seen[key] = true
	}
	return nil
}

// CheckFor holds b's extra options to the cluster's batch system:
// sbatch options for Slurm, submit lines for HTCondor. An unknown batch
// system ("") takes either; the agent decides.
func (b *BatchDirectives) CheckFor(batchSystem string) error {
	switch {
	case batchSystem == BatchSystemHTCondor && len(b.ExtraArgs) > 0:
		return errors.New("this cluster runs HTCondor: batch_extra_submit_args takes submit lines (name = value), " +
			"not sbatch options")
	case batchSystem == BatchSystemKubernetes && (len(b.ExtraArgs) > 0 || len(b.SubmitLines) > 0):
		return errors.New("this cluster runs jobs as Kubernetes pods: batch_extra_submit_args has nothing to pass its options to")
	case batchSystem == BatchSystemKubernetes && b.Nodes > 1:
		return fmt.Errorf("this cluster runs jobs as Kubernetes pods, one pod per job: %d nodes cannot be given", b.Nodes)
	case batchSystem != "" && batchSystem != BatchSystemHTCondor && len(b.SubmitLines) > 0:
		return fmt.Errorf("this cluster runs %s: batch_extra_submit_args takes its submit options (starting with -), "+
			"not HTCondor submit lines", batchSystem)
	}
	return nil
}
