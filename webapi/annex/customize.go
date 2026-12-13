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

package annex

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/PelicanPlatform/classad/classad"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/siteagent/gahp"
)

// Customization is what a user adds to an annex's glideins: attributes
// of the glidein jobs, extra batch options on an agent cluster (sbatch
// options for Slurm, submit lines for HTCondor), and HTCondor
// configuration for the execute point each glidein starts.
type Customization struct {
	// JobAttributes are +Name = value lines of the glidein's submit
	// file: ClassAd expressions by attribute name.
	JobAttributes map[string]string `json:"job_attributes,omitempty"`
	// BatchArgs are extra sbatch options, as batch_extra_submit_args
	// takes them; on a cluster that runs HTCondor, extra lines of the
	// glidein's submit description there, one per line.
	BatchArgs string `json:"batch_args,omitempty"`
	// ExecuteConfig is HTCondor configuration the glidein reads after
	// its own.
	ExecuteConfig string `json:"execute_config,omitempty"`
}

// ConfigFile is the execute-point configuration in the glidein's
// sandbox.
const ConfigFile = "annex-config"

// A customization's limits.
const (
	MaxJobAttributes  = 32
	MaxAttributeName  = 128
	MaxAttributeValue = 1 << 10
	MaxBatchArgs      = 1 << 10
	MaxExecuteConfig  = 16 << 10
)

// The fields of a customization, as a refusal names them.
const (
	FieldJobAttributes = "job_attributes"
	FieldBatchArgs     = "batch_args"
	FieldExecuteConfig = "execute_config"
)

// CustomizeError refuses a customization: Field is the field at fault.
type CustomizeError struct {
	Field string
	Msg   string
}

func (e *CustomizeError) Error() string { return e.Msg }

func refuse(field, format string, args ...any) *CustomizeError {
	return &CustomizeError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

// Empty reports whether c adds nothing.
func (c *Customization) Empty() bool {
	return c == nil || (len(c.JobAttributes) == 0 && c.BatchArgs == "" && c.ExecuteConfig == "")
}

var attrNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// classadKeywords are not attribute names.
var classadKeywords = []string{"true", "false", "undefined", "error", "is", "isnt", "parent", "my", "target"}

// reservedAttrs are attributes the server, submit or a batch GAHP sets
// or reads on a glidein job, lower-cased: those of SubmitFile's lines
// (TestReservedCoversTheSubmitFile checks them against what submit
// makes of it), those submit adds that bear on the job, and those the
// GAHPs read from the ad the gridmanager hands them. Marker, MarkerName
// and the rest are reserved by reservedPrefixes.
var reservedAttrs = map[string]string{}

// reservedPrefixes are prefixes of reserved attributes, lower-cased,
// with why.
var reservedPrefixes = []struct{ prefix, why string }{
	{"remote_", "attributes starting with remote_ go to the batch system, which the launch's own settings and the extra batch options set"},
	{strings.ToLower(Marker), "the server marks its glideins with the SiteAnnex attributes"},
	{strings.ToLower(TapisMarker), "the TACC Annex site app marks its glideins with the TapisAnnex attributes"},
}

func init() {
	why := "the server sets it on every glidein job"
	for _, n := range []string{
		// SubmitFile's own lines.
		"JobUniverse", "GridResource", "Cmd", "Arguments", "Args", "TransferInput", "TransferOutput", "Out",
		"Err", "UserLog", "JobBatchName", "BatchQueue", "BatchRuntime", "BatchProject", "TargetAnnexName",
		// What submit adds that bears on the job.
		"Requirements", "Rank", "Iwd", "In", "Environment", "Env", "ShouldTransferFiles", "WhenToTransferOutput",
		"TransferExecutable", "TransferIn", "TransferOut", "TransferErr", "LeaveJobInQueue", "MyType", "TargetType",
		"GridJobId", "GridJobStatus", "TransferOutputRemaps", "StreamOut", "StreamErr",
		// What the batch GAHPs read from the gridmanager's ad.
		"Queue", "HostNumber", "NodeNumber", "SMPGranularity", "HostSMPSize", "GPUNumber", "RequestCpus",
		"RequestGPUs", "RequestMemory", "RequestDisk", "SiteCluster", "JobDirectory", "StageCmd",
		"TapisBaseUrl", "TapisCreddService", "TapisSetupFrom", "TapisSetupRoot",
		// What a CE glidein sets: its SciToken, and what HTCondor-CE's
		// job router reads.
		"ScitokensFile", "xcount", "maxMemory", "maxWallTime",
	} {
		reservedAttrs[strings.ToLower(n)] = why
	}
	reservedAttrs["batchextrasubmitargs"] = "the extra batch options (" + FieldBatchArgs + ") set it"
}

// reservedWhy says why name cannot be set, or "" when it can.
func reservedWhy(name string) string {
	lower := strings.ToLower(name)
	if slices.Contains(classadKeywords, lower) {
		return "it is a ClassAd keyword"
	}
	if why, ok := reservedAttrs[lower]; ok {
		return why
	}
	for _, p := range reservedPrefixes {
		if strings.HasPrefix(lower, p.prefix) {
			return p.why
		}
	}
	if err := htcondor.ValidateAttributeForEdit(name, nil); err != nil {
		return "the schedd sets it"
	}
	return ""
}

// Check validates c for a cluster of kind and returns it as it is
// used: names trimmed, each value as the ClassAd library writes it. A
// refusal is a *CustomizeError naming the field. An agent cluster is
// taken to run Slurm; CheckFor names its batch system.
func (c *Customization) Check(kind string) (Customization, error) {
	return c.CheckFor(kind, "")
}

// CheckFor is Check for a cluster whose batch system the agent found
// (siteagent.BatchSystemHTCondor, or "" or slurm for Slurm).
func (c *Customization) CheckFor(kind, batchSystem string) (Customization, error) {
	var out Customization
	if c == nil {
		return out, nil
	}
	attrs, err := checkJobAttributes(c.JobAttributes)
	if err != nil {
		return out, err
	}
	out.JobAttributes = attrs
	switch {
	case kind == KindAgent && batchSystem == siteagent.BatchSystemLocal:
		if strings.TrimSpace(c.BatchArgs) != "" {
			err = refuse(FieldBatchArgs, "The cluster runs jobs on its own host, with no batch system to pass options to")
		}
	case kind == KindAgent && batchSystem == siteagent.BatchSystemHTCondor:
		out.BatchArgs, err = checkSubmitLines(c.BatchArgs)
	default:
		out.BatchArgs, err = checkBatchArgs(c.BatchArgs, kind)
	}
	if err != nil {
		return out, err
	}
	if out.ExecuteConfig, err = checkExecuteConfig(c.ExecuteConfig); err != nil {
		return out, err
	}
	return out, nil
}

func checkJobAttributes(in map[string]string) (map[string]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > MaxJobAttributes {
		return nil, refuse(FieldJobAttributes, "%d glidein job attributes; at most %d", len(in), MaxJobAttributes)
	}
	names := make([]string, 0, len(in))
	for n := range in {
		names = append(names, n)
	}
	slices.Sort(names)
	out := make(map[string]string, len(in))
	seen := map[string]string{}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		switch {
		case name == "":
			return nil, refuse(FieldJobAttributes, "A glidein job attribute has no name")
		case len(name) > MaxAttributeName || !attrNamePattern.MatchString(name):
			return nil, refuse(FieldJobAttributes,
				"%s is not an attribute name: a letter or _, then letters, digits or _, at most %d", strconv.Quote(name), MaxAttributeName)
		}
		if other, dup := seen[strings.ToLower(name)]; dup {
			return nil, refuse(FieldJobAttributes, "%s and %s are the same attribute: names ignore case", other, name)
		}
		seen[strings.ToLower(name)] = name
		if why := reservedWhy(name); why != "" {
			return nil, refuse(FieldJobAttributes, "%s cannot be set on glidein jobs: %s", name, why)
		}
		value, err := checkAttributeValue(name, in[raw])
		if err != nil {
			return nil, err
		}
		out[name] = value
	}
	return out, nil
}

// checkAttributeValue is a value as the ClassAd library writes it, once
// it parses as one expression, the same in new and old ClassAd syntax,
// and holds no $ (submit's macros).
func checkAttributeValue(name, raw string) (string, error) {
	v := strings.TrimSpace(raw)
	switch {
	case v == "":
		return "", refuse(FieldJobAttributes, "%s has no value", name)
	case len(v) > MaxAttributeValue:
		return "", refuse(FieldJobAttributes, "The value of %s is %d bytes; at most %d", name, len(v), MaxAttributeValue)
	case !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "", refuse(FieldJobAttributes, "The value of %s has a control character or a line break", name)
	case strings.Contains(v, "$"):
		return "", refuse(FieldJobAttributes, "The value of %s has a $, which submit would read as a macro", name)
	}
	expr, err := classad.ParseExpr(v)
	if err != nil {
		return "", refuse(FieldJobAttributes, "The value of %s is not a ClassAd expression: %s", name, firstLine(err.Error()))
	}
	old, err := classad.ParseExprOld(v)
	if err != nil || old.String() != expr.String() {
		return "", refuse(FieldJobAttributes,
			"The value of %s reads differently to the schedd than to the ClassAd language; leave out the backslashes", name)
	}
	return expr.String(), nil
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// A refused sbatch option: its long names, its short letter (0 for
// none), and why. gpuValue refuses it only when its value names GPUs.
type refusedOption struct {
	long     []string
	short    byte
	gpuValue bool
	why      string
}

var refusedOptions = []refusedOption{
	{long: []string{"partition"}, short: 'p', why: "set the queue with the launch's queue"},
	{long: []string{"account"}, short: 'A', why: "set the allocation with the launch's allocation (project)"},
	{long: []string{"time"}, short: 't', why: "set the run time with the launch's hours"},
	{long: []string{"nodes"}, short: 'N', why: "each glidein is one node; set how many with the launch's glideins"},
	{long: []string{"ntasks", "ntasks-per-node", "cpus-per-task", "cpus-per-gpu"}, short: 'n',
		why: "set the cores with the launch's cores per glidein"},
	{short: 'c', why: "set the cores with the launch's cores per glidein"},
	{long: []string{"mem", "mem-per-cpu", "mem-per-gpu"}, why: "the server asks for the memory that goes with the cores"},
	{long: []string{"gpus", "gpus-per-node", "gpus-per-task", "gpus-per-socket"}, short: 'G',
		why: "set the GPUs with the launch's GPUs per glidein"},
	{long: []string{"gres", "tres-per-task"}, gpuValue: true, why: "set the GPUs with the launch's GPUs per glidein"},
	{long: []string{"job-name"}, short: 'J', why: "the server names the batch job"},
	{long: []string{"output", "error", "chdir", "workdir"}, short: 'o', why: "the server sets where the glidein runs and writes"},
	{short: 'e', why: "the server sets where the glidein runs and writes"},
	{short: 'D', why: "the server sets where the glidein runs and writes"},
	{long: []string{"array"}, short: 'a', why: "the server could no longer follow the glidein"},
	{long: []string{"wait"}, short: 'W', why: "the server could no longer follow the glidein"},
	{long: []string{"clusters"}, short: 'M', why: "the server could no longer follow the glidein"},
	{long: []string{"wrap", "test-only"}, why: "the server could no longer follow the glidein"},
	{long: []string{"quiet"}, short: 'Q', why: "the server could no longer follow the glidein"},
	{long: []string{"hold"}, short: 'H', why: "the glidein would never start"},
	{long: []string{"help"}, short: 'h', why: "sbatch would print text and submit nothing"},
	{long: []string{"usage"}, short: 'u', why: "sbatch would print text and submit nothing"},
	{long: []string{"version"}, short: 'V', why: "sbatch would print text and submit nothing"},
}

// sbatchFlags are sbatch's short options that take no value: in a
// bundle ("-vp x") the letters after one are options too.
const sbatchFlags = "hHIkOQsuvVW"

// checkBatchArgs is raw trimmed, once each option is one sbatch takes
// from a glidein: split as siteagent_gahp splits
// batch_extra_submit_args, and none that the launch or the server
// already sets.
func checkBatchArgs(raw, kind string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	switch {
	case kind == KindTapis:
		return "", refuse(FieldBatchArgs, "Extra batch options are not supported on TACC's clusters")
	case kind == KindCE:
		return "", refuse(FieldBatchArgs, "Extra batch options are not supported on a CE, which chooses its own")
	case len(v) > MaxBatchArgs:
		return "", refuse(FieldBatchArgs, "The extra batch options are %d bytes; at most %d", len(v), MaxBatchArgs)
	case !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "", refuse(FieldBatchArgs, "The extra batch options have a control character or a line break")
	case strings.Contains(v, "$"):
		return "", refuse(FieldBatchArgs, "The extra batch options have a $, which submit would read as a macro")
	case strings.Contains(v, `"`):
		return "", refuse(FieldBatchArgs, `The extra batch options have a ", which they cannot pass on; group a value with single quotes`)
	case strings.Contains(v, `\`):
		return "", refuse(FieldBatchArgs, `The extra batch options have a \, which they cannot pass on`)
	}
	// Split only: the refusals below say which field to use instead, and
	// Validate refuses what the agent would.
	args, err := gahp.SplitExtraArgs(v)
	if err != nil {
		return "", refuse(FieldBatchArgs, "Extra batch options: %s", strings.TrimPrefix(err.Error(), "batch_extra_submit_args: "))
	}
	for _, a := range args {
		if opt, why := refusedSbatchOption(a); why != "" {
			return "", refuse(FieldBatchArgs, "Extra batch options: %s is not allowed: %s", opt, why)
		}
	}
	if err := (&siteagent.BatchDirectives{ExtraArgs: args}).Validate(); err != nil {
		return "", refuse(FieldBatchArgs, "Extra batch options: %v", err)
	}
	return v, nil
}

// refusedSbatchOption is the option of a (one argument, as ExtraArgs
// makes them: "--opt=value", "--opt", "-xvalue", "-x") that may not be
// given, and why; "" when it may. A long name sbatch would take as an
// abbreviation of a refused one is refused too.
func refusedSbatchOption(a string) (string, string) {
	if long, ok := strings.CutPrefix(a, "--"); ok {
		name, value, _ := strings.Cut(long, "=")
		name = strings.ToLower(name)
		if name == "" {
			return "", ""
		}
		// The option itself, then one it abbreviates.
		for _, exact := range []bool{true, false} {
			for _, r := range refusedOptions {
				for _, l := range r.long {
					matches := l == name
					if !exact {
						matches = strings.HasPrefix(l, name) || (l == "gpus" && strings.HasPrefix(name, "gpus-per-"))
					}
					if !matches || (r.gpuValue && !strings.Contains(strings.ToLower(value), "gpu")) {
						continue
					}
					return "--" + l, r.why
				}
			}
		}
		return "", ""
	}
	letters := strings.TrimPrefix(a, "-")
	for i := 0; i < len(letters); i++ {
		ch := letters[i]
		for _, r := range refusedOptions {
			if r.short != 0 && r.short == ch {
				return "-" + string(ch), r.why
			}
		}
		if !strings.ContainsRune(sbatchFlags, rune(ch)) {
			// The rest is this option's value.
			break
		}
	}
	return "", ""
}

// checkSubmitLines is raw as extra submit lines for a cluster that
// runs HTCondor: one name = value line each, blank lines dropped, none
// that the agent refuses (siteagent.ParseSubmitLine) and no backslash,
// so the lines can travel as batch_extra_submit_args with \n between
// them.
func checkSubmitLines(raw string) (string, error) {
	var lines []string
	for _, l := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	v := strings.Join(lines, "\n")
	switch {
	case v == "":
		return "", nil
	case len(v) > MaxBatchArgs:
		return "", refuse(FieldBatchArgs, "The extra submit lines are %d bytes; at most %d", len(v), MaxBatchArgs)
	case !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f }):
		return "", refuse(FieldBatchArgs, "The extra submit lines have a control character")
	case strings.Contains(v, `\`):
		return "", refuse(FieldBatchArgs, `The extra submit lines have a \, which they cannot pass on`)
	}
	if err := siteagent.CheckSubmitLines(lines); err != nil {
		return "", refuse(FieldBatchArgs, "Extra submit lines: %s", strings.TrimPrefix(err.Error(), "extra submit line "))
	}
	// The submit parser the agent submits with must take them too.
	sf, err := htcondor.ParseSubmitFile(strings.NewReader("executable = /bin/true\n" + v + "\nqueue\n"))
	if err == nil {
		_, err = sf.Submit(1)
	}
	if err != nil {
		return "", refuse(FieldBatchArgs, "Extra submit lines: %s", firstLine(err.Error()))
	}
	return v, nil
}

func checkExecuteConfig(raw string) (string, error) {
	v := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(v) == "" {
		return "", nil
	}
	v = strings.TrimRight(v, " \t\n") + "\n"
	switch {
	case len(v) > MaxExecuteConfig:
		return "", refuse(FieldExecuteConfig, "The execute-point configuration is %d bytes; at most %d", len(v), MaxExecuteConfig)
	case !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f }):
		return "", refuse(FieldExecuteConfig, "The execute-point configuration has a control character")
	}
	return v, nil
}

// attributeLines are the +Name = value lines of attrs, by name.
func attributeLines(attrs map[string]string) []string {
	names := make([]string, 0, len(attrs))
	for n := range attrs {
		names = append(names, n)
	}
	slices.Sort(names)
	lines := make([]string, 0, len(names))
	for _, n := range names {
		lines = append(lines, "+"+n+" = "+attrs[n])
	}
	return lines
}
