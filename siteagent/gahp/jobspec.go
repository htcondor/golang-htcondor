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

package gahp

// Job translation: the gridmanager's BLAH_JOB_SUBMIT ad into a
// siteagent.JobDescription, with the local file behind each input and
// the local destination of each output. Taken from tapis-gahp's
// jobspec, for a server that receives each input as a file with its
// size and digest.

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/bbockelm/golang-gahp/blah"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// Names of the job's streams in its directory on the cluster.
const (
	StdinName  = "_condor_stdin"
	StdoutName = "_condor_stdout"
	StderrName = "_condor_stderr"
)

// devNull is HTCondor's name for no file.
const devNull = "/dev/null"

// Spec is a job as the GAHP keeps it: the description it sends, and
// where each file is on this machine.
type Spec struct {
	// Cluster is the site cluster the job runs on (SiteCluster).
	Cluster string
	// Server is the API server the job names (SiteServer), as written;
	// empty for the GAHP's first.
	Server string
	// Iwd is the job's initial directory. Every input but the
	// executable, and every output, is inside it.
	Iwd string
	// Description is what the server gets. Its inputs' sizes and
	// digests are filled in by Spec.Digest.
	Description siteagent.JobDescription
	// InputPaths are the local files of Description.Inputs, index for
	// index; empty for a URL.
	InputPaths []string
	// Executable is the local path of the staged executable, or empty.
	Executable string
	// Outputs maps each output's name in the job's directory (stdout,
	// stderr, transfer_output_files) to its local path.
	Outputs map[string]string
	// Remaps are TransferOutputRemaps, for new files brought back when
	// the job names none (Description.Outputs.NewFiles).
	Remaps map[string]string
	// JobID is the job's cluster and proc on the schedd, from its
	// JobDirectory; ok is false when that does not have them.
	ClusterID, ProcID int
	HaveProcID        bool
}

// str, integer and boolean read an attribute from the submit ad, else
// from its CERequirements (blah.JobAttr), as the blahp's batch scripts
// read them.
func str(ad *classad.ClassAd, name string) string {
	s, _ := blah.JobString(ad, name)
	return s
}

func integer(ad *classad.ClassAd, name string) int64 {
	n, _ := blah.JobNumber(ad, name)
	if n <= 0 || math.IsNaN(n) {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int64(math.Ceil(n))
}

func boolean(ad *classad.ClassAd, name string, def bool) bool {
	v, ok := blah.JobAttr(ad, name)
	if !ok {
		return def
	}
	if b, err := v.BoolValue(); err == nil {
		return b
	}
	return def
}

// submitError is a submit the GAHP refuses: the gridmanager holds the
// job with the message.
func submitError(format string, args ...any) error {
	return blah.Errorf(1, format, args...)
}

// within reports whether p is dir or inside it, by its path alone. A
// compromised server cannot make links in the job owner's directories,
// so the names are what it could abuse.
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// jobDirectoryProc reads <cluster>.<proc> out of the gridmanager's
// JobDirectory, home_bl_<pool>_<schedd>_<cluster>.<proc>_<qdate>.
var jobDirectoryProc = regexp.MustCompile(`_([0-9]+)\.([0-9]+)_[0-9]+$`)

// siteServer reads SiteServer: empty when the job has none; a string
// when it has one.
func siteServer(ad *classad.ClassAd) (string, error) {
	_, inAd := ad.Lookup("SiteServer")
	_, found := blah.JobAttr(ad, "SiteServer")
	if !inAd && !found {
		return "", nil
	}
	v, ok := blah.JobString(ad, "SiteServer")
	if !ok {
		return "", submitError("SiteServer is not a string: write +remote_SiteServer = \"<server URL>\", or leave it out " +
			"for this access point's first site server")
	}
	return strings.TrimSpace(v), nil
}

// Parse reads a BLAH_JOB_SUBMIT ad. It does not read the input files;
// Digest does.
func Parse(ad *classad.ClassAd) (*Spec, error) { //nolint:gocyclo // one attribute after another
	s := &Spec{Outputs: map[string]string{}}
	s.Cluster = strings.TrimSpace(str(ad, "SiteCluster"))
	switch {
	case s.Cluster == "":
		return nil, submitError("The job does not say which cluster to run on: add +remote_SiteCluster = \"<cluster>\" " +
			"to the submit file, naming one of your clusters")
	case !siteagent.ValidClusterName(s.Cluster):
		return nil, submitError("SiteCluster %q is not a cluster name", s.Cluster)
	}
	server, err := siteServer(ad)
	if err != nil {
		return nil, err
	}
	s.Server = server
	s.Iwd = str(ad, "Iwd")
	if s.Iwd == "" || !filepath.IsAbs(s.Iwd) {
		return nil, submitError("The submit ad needs an absolute Iwd, got %q", s.Iwd)
	}
	s.Iwd = filepath.Clean(s.Iwd)
	if m := jobDirectoryProc.FindStringSubmatch(str(ad, "JobDirectory")); m != nil {
		c, err1 := strconv.Atoi(m[1])
		p, err2 := strconv.Atoi(m[2])
		if err1 == nil && err2 == nil {
			s.ClusterID, s.ProcID, s.HaveProcID = c, p, true
		}
	}

	d := &s.Description
	exe := ""
	cmd := str(ad, "Cmd")
	if cmd == "" {
		return nil, blah.Errorf(7, "Cannot parse Cmd attribute in classad")
	}
	if boolean(ad, "StageCmd", true) {
		local := filepath.Clean(blah.Resolve(s.Iwd, cmd))
		name := path.Base(filepath.ToSlash(local))
		s.Executable = local
		if err := s.addInput(siteagent.InputFile{Name: name, Mode: 0o755}, local); err != nil {
			return nil, err
		}
		exe = "./" + name
	} else {
		if !path.IsAbs(cmd) {
			return nil, submitError("With transfer_executable = false, the executable must be an absolute path on the cluster; got %q", cmd)
		}
		exe = cmd
	}

	args, err := blah.Arguments(ad)
	if err != nil {
		return nil, submitError("The job's arguments: %v", err)
	}
	env, err := blah.Environment(ad)
	if err != nil {
		return nil, submitError("The job's environment: %v", err)
	}

	stdin := devNull
	if in := str(ad, "In"); in != "" && in != devNull {
		if err := s.addInput(siteagent.InputFile{Name: StdinName}, filepath.Clean(blah.Resolve(s.Iwd, in))); err != nil {
			return nil, err
		}
		stdin = StdinName
	}

	for _, item := range blah.StringList(str(ad, "TransferInput")) {
		if blah.IsURL(item) {
			if err := s.addURL(item); err != nil {
				return nil, err
			}
			continue
		}
		if err := s.addLocal(item); err != nil {
			return nil, err
		}
	}

	stdout, stderr := devNull, devNull
	outLocal := ""
	if out := str(ad, "Out"); out != "" && out != devNull {
		outLocal = filepath.Clean(blah.Resolve(s.Iwd, out))
		if err := s.addOutput(StdoutName, outLocal, "output"); err != nil {
			return nil, err
		}
		stdout = StdoutName
		d.Outputs.Stdout = StdoutName
	}
	if e := str(ad, "Err"); e != "" && e != devNull {
		local := filepath.Clean(blah.Resolve(s.Iwd, e))
		if stdout != devNull && local == outLocal {
			stderr = StdoutName // the same file: merged, as the starter does
		} else {
			if err := s.addOutput(StderrName, local, "error"); err != nil {
				return nil, err
			}
			stderr = StderrName
			d.Outputs.Stderr = StderrName
		}
	}

	s.Remaps = blah.Remaps(str(ad, "TransferOutputRemaps"))
	for src, dst := range s.Remaps {
		if blah.IsURL(dst) {
			return nil, submitError("transfer_output_remaps sends %q to the URL %q; the site GAHP writes outputs only to files in the job's directory", src, dst)
		}
	}
	if _, ok := ad.Lookup("TransferOutput"); !ok {
		d.Outputs.NewFiles = true
	}
	for _, item := range blah.StringList(str(ad, "TransferOutput")) {
		remote := path.Clean(strings.TrimRight(item, "/"))
		if err := siteagent.ValidJobPath(remote); err != nil {
			return nil, submitError("transfer_output_files: %v", err)
		}
		// As the starter does, only the basename comes back unless the
		// file is remapped.
		local := path.Base(remote)
		if dst, ok := s.Remaps[item]; ok {
			local = dst
		} else if dst, ok := s.Remaps[remote]; ok {
			local = dst
		} else if dst, ok := s.Remaps[local]; ok {
			local = dst
		}
		if _, dup := s.Outputs[remote]; dup {
			continue
		}
		if err := s.addOutput(remote, filepath.Clean(blah.Resolve(s.Iwd, local)), "transfer_output_files"); err != nil {
			return nil, err
		}
		d.Outputs.Files = append(d.Outputs.Files, remote)
	}

	wrapper, err := Wrapper(exe, args, env, stdin, stdout, stderr)
	if err != nil {
		return nil, err
	}
	d.Wrapper = wrapper
	if err := s.batch(ad); err != nil {
		return nil, err
	}
	if err := s.credential(ad); err != nil {
		return nil, err
	}
	return s, nil
}

// credential reads SiteCredential and SiteCredentialLevels
// (+remote_SiteCredential, +remote_SiteCredentialLevels): the file in
// the job's directory to keep an IDTOKEN for the access point in, and
// the authorization levels it holds, separated by spaces or commas.
// Both are public; the server decides whether the job gets one. With
// SiteCredentialOptional true, a refusal leaves the job without one
// rather than unsubmitted.
func (s *Spec) credential(ad *classad.ClassAd) error {
	_, named := blah.JobAttr(ad, "SiteCredential")
	_, leveled := blah.JobAttr(ad, "SiteCredentialLevels")
	if !named && !leveled {
		return nil
	}
	name, ok := blah.JobString(ad, "SiteCredential")
	name = strings.TrimSpace(name)
	if !ok || name == "" {
		return submitError("SiteCredential is not a file name: write +remote_SiteCredential = \"<file>\", or leave it out")
	}
	raw, ok := blah.JobString(ad, "SiteCredentialLevels")
	levels := strings.FieldsFunc(strings.ToUpper(raw), func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	if !ok || len(levels) == 0 {
		return submitError("SiteCredential needs SiteCredentialLevels: write +remote_SiteCredentialLevels = \"READ ADVERTISE_STARTD\", " +
			"say, with the levels it should hold")
	}
	var uniq []string
	for _, l := range levels {
		if !slices.Contains(uniq, l) {
			uniq = append(uniq, l)
		}
	}
	c := &siteagent.CredentialRequest{Name: name, Levels: uniq}
	if v, set := blah.JobAttr(ad, "SiteCredentialOptional"); set {
		optional, err := v.BoolValue()
		if err != nil {
			return submitError("SiteCredentialOptional is not true or false")
		}
		c.Optional = optional
	}
	o := s.Description.Outputs
	if err := c.Check(append([]string{o.Stdout, o.Stderr}, o.Files...)); err != nil {
		return submitError("%v", err)
	}
	s.Description.Credential = c
	return nil
}

// addInput adds a local file as the input name.
func (s *Spec) addInput(in siteagent.InputFile, local string) error {
	if local != s.Executable && !within(s.Iwd, local) {
		return submitError("Input %q is outside the job's directory %s; the site GAHP sends only files inside it "+
			"(and the executable)", local, s.Iwd)
	}
	if err := siteagent.ValidJobPath(in.Name); err != nil {
		return submitError("Input %q: %v", local, err)
	}
	if i := slices.IndexFunc(s.Description.Inputs, func(x siteagent.InputFile) bool { return x.Name == in.Name }); i >= 0 {
		if s.InputPaths[i] == local {
			return nil
		}
		return submitError("Inputs %q and %q would both be %q in the job's directory", s.InputPaths[i], local, in.Name)
	}
	if len(s.Description.Inputs) >= siteagent.MaxInputs {
		return submitError("The job has more than %d input files", siteagent.MaxInputs)
	}
	s.Description.Inputs = append(s.Description.Inputs, in)
	s.InputPaths = append(s.InputPaths, local)
	return nil
}

// addURL adds an http(s) input, which the agent fetches itself.
func (s *Spec) addURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return submitError("transfer_input_files: %q is not an http or https URL, the only kinds the site agent fetches", raw)
	}
	name := path.Base(u.Path)
	if name == "/" || name == "." || name == "" {
		return submitError("transfer_input_files: the URL %q does not end in a file name", raw)
	}
	if err := siteagent.ValidJobPath(name); err != nil {
		return submitError("transfer_input_files: %q: %v", raw, err)
	}
	if slices.ContainsFunc(s.Description.Inputs, func(x siteagent.InputFile) bool { return x.Name == name }) {
		return submitError("transfer_input_files: two inputs are named %q", name)
	}
	if len(s.Description.Inputs) >= siteagent.MaxInputs {
		return submitError("The job has more than %d input files", siteagent.MaxInputs)
	}
	s.Description.Inputs = append(s.Description.Inputs, siteagent.InputFile{Name: name, URL: raw})
	s.InputPaths = append(s.InputPaths, "")
	return nil
}

// addLocal adds a transfer_input_files entry: a file, a directory (as
// a directory of that name), or a directory with a trailing slash (its
// contents).
func (s *Spec) addLocal(item string) error {
	contents := strings.HasSuffix(item, "/")
	local := filepath.Clean(blah.Resolve(s.Iwd, strings.TrimRight(item, "/")))
	fi, err := os.Stat(local)
	if err != nil {
		return submitError("transfer_input_files: %v", err)
	}
	if !fi.IsDir() {
		return s.addInput(siteagent.InputFile{Name: filepath.Base(local)}, local)
	}
	if !within(s.Iwd, local) {
		return submitError("Input %q is outside the job's directory %s; the site GAHP sends only files inside it "+
			"(and the executable)", local, s.Iwd)
	}
	prefix := filepath.Base(local)
	if contents {
		prefix = ""
	}
	return filepath.WalkDir(local, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return submitError("transfer_input_files: %v", err)
		}
		if de.IsDir() {
			return nil
		}
		if de.Type()&fs.ModeSymlink != 0 {
			fi, err := os.Stat(p)
			if err != nil {
				return submitError("transfer_input_files: %v", err)
			}
			if fi.IsDir() {
				return nil // not followed, as filepath.WalkDir does not
			}
		} else if !de.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(local, p)
		if err != nil {
			return err
		}
		return s.addInput(siteagent.InputFile{Name: path.Join(prefix, filepath.ToSlash(rel))}, p)
	})
}

// addOutput records where output remote goes, which must be in the Iwd.
func (s *Spec) addOutput(remote, local, what string) error {
	if !within(s.Iwd, local) || local == s.Iwd {
		return submitError("%s %q is outside the job's directory %s; the site GAHP writes outputs only inside it",
			what, local, s.Iwd)
	}
	s.Outputs[remote] = local
	return nil
}

// NewFileLocal is where a new file name (one the job did not declare,
// brought back because it named none) goes: the Iwd, after remaps. ok
// is false for a name the GAHP will not write.
func (s *Spec) NewFileLocal(name string) (string, bool) {
	if strings.Contains(name, "/") || siteagent.ValidJobPath(name) != nil {
		return "", false
	}
	dst := name
	if r, ok := s.Remaps[name]; ok {
		dst = r
	}
	local := filepath.Clean(blah.Resolve(s.Iwd, dst))
	if !within(s.Iwd, local) || local == s.Iwd {
		return "", false
	}
	return local, true
}

// batch reads the batch directives.
func (s *Spec) batch(ad *classad.ClassAd) error {
	b := &s.Description.Batch
	b.Queue = strings.TrimSpace(str(ad, "Queue"))
	b.Project = strings.TrimSpace(str(ad, "BatchProject"))
	b.MemoryMB = integer(ad, "RequestMemory")
	// As tapis-gahp reads them: HostNumber is nodes, NodeNumber cores
	// in all, SMPGranularity (or HostSMPSize) cores per node. An
	// HTCondor-CE route sets NodeNumber and SMPGranularity both to a
	// glidein's xcount, which is one node.
	hosts, tasks := integer(ad, "HostNumber"), integer(ad, "NodeNumber")
	perNode := integer(ad, "SMPGranularity")
	if perNode == 0 {
		perNode = integer(ad, "HostSMPSize")
	}
	if perNode == 0 && tasks > 0 {
		perNode = tasks
		if hosts > 0 {
			perNode = (tasks + hosts - 1) / hosts
		}
	}
	if perNode == 0 {
		// The gridmanager does not copy request_cpus into the submit
		// ad; it arrives as +remote_RequestCpus or in CERequirements.
		perNode = integer(ad, "RequestCpus")
	}
	nodes := hosts
	if nodes == 0 && tasks > 0 && perNode > 0 {
		nodes = (tasks + perNode - 1) / perNode
	}
	b.Nodes, b.CPUsPerNode = int(nodes), int(perNode)
	gpus := integer(ad, "GPUNumber")
	if gpus == 0 {
		gpus = integer(ad, "RequestGPUs")
	}
	// GPUModel and WholeNodes as the blahp reads them; a model alone
	// is one GPU of it, as the blahp asks.
	b.GPUType = strings.TrimSpace(str(ad, "GPUModel"))
	if b.GPUType != "" && gpus == 0 {
		gpus = 1
	}
	b.GPUs = int(gpus)
	b.WholeNode = boolean(ad, "WholeNodes", false)
	if rt := integer(ad, "BatchRuntime"); rt > 0 { // seconds
		b.WalltimeMinutes = int((rt + 59) / 60)
	}
	// For a cluster that runs jobs as Kubernetes pods, as k8s-gahp reads
	// them: k8s_image (+remote_k8s_image), else ContainerImage, and
	// RequestDisk (KiB). Other batch systems ignore both.
	b.Image = strings.TrimPrefix(strings.TrimSpace(str(ad, "k8s_image")), "docker://")
	if b.Image == "" {
		b.Image = strings.TrimPrefix(strings.TrimSpace(str(ad, "ContainerImage")), "docker://")
	}
	if kb := integer(ad, "RequestDisk"); kb > 0 {
		b.DiskMB = (kb + 1023) / 1024
	}
	extra, lines, err := ExtraSubmit(str(ad, "BatchExtraSubmitArgs"))
	if err != nil {
		return err
	}
	b.ExtraArgs, b.SubmitLines = extra, lines
	if err := b.Validate(); err != nil {
		return submitError("The job's batch settings: %v", err)
	}
	return nil
}

// ExtraSubmit reads batch_extra_submit_args: sbatch options (ExtraArgs)
// when its first word, as SplitExtraArgs splits it, is an option; else,
// when it holds an =, HTCondor submit lines for a cluster that runs
// HTCondor (siteagent.SplitSubmitLines). The GAHP does not know which
// batch system the cluster runs; the server and the agent refuse the
// wrong kind.
func ExtraSubmit(raw string) (args, lines []string, err error) {
	t := strings.TrimSpace(raw)
	words, werr := blah.SplitArgsV2(t)
	if t == "" || (werr == nil && len(words) > 0 && strings.HasPrefix(words[0], "-")) || !strings.Contains(t, "=") {
		args, err = ExtraArgs(raw)
		return args, nil, err
	}
	lines = siteagent.SplitSubmitLines(t)
	if err := siteagent.CheckSubmitLines(lines); err != nil {
		return nil, nil, submitError("batch_extra_submit_args: %v", err)
	}
	return nil, lines, nil
}

// ExtraArgs splits batch_extra_submit_args into sbatch options
// (SplitExtraArgs) and refuses those that would break the agent's
// tracking of the batch job (siteagent.RefusedExtraArg).
func ExtraArgs(raw string) ([]string, error) {
	args, err := SplitExtraArgs(raw)
	if err != nil {
		return nil, err
	}
	for _, a := range args {
		if err := siteagent.RefusedExtraArg(a); err != nil {
			return nil, submitError("batch_extra_submit_args: %v", err)
		}
	}
	return args, nil
}

// SplitExtraArgs splits batch_extra_submit_args into sbatch options, one
// argument each: "--opt value" becomes "--opt=value" and "-o value"
// "-ovalue", which sbatch reads the same. It refuses words that are not
// options, and nothing else.
func SplitExtraArgs(raw string) ([]string, error) {
	words, err := blah.SplitArgsV2(raw)
	if err != nil {
		return nil, submitError("batch_extra_submit_args: %v", err)
	}
	var out []string
	for i := 0; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") || w == "-" || w == "--" {
			return nil, submitError("batch_extra_submit_args: %q is not an option (each must start with -)", w)
		}
		if i+1 < len(words) && !strings.HasPrefix(words[i+1], "-") {
			v := words[i+1]
			i++
			switch {
			case strings.HasPrefix(w, "--") && !strings.Contains(w, "="):
				w += "=" + v
			case len(w) == 2:
				w += v
			default:
				return nil, submitError("batch_extra_submit_args: %q is not an option (each must start with -)", v)
			}
		}
		out = append(out, w)
	}
	return out, nil
}

// shellQuote quotes s for POSIX sh.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("-_./=:@%+,", r)
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// validEnvName accepts any name env(1) can set: HTCondor itself allows
// any name without '=', e.g. BASH_FUNC_module%% from Lmod.
func validEnvName(n string) bool {
	return n != "" && !strings.ContainsAny(n, "=\x00") && n[0] != '-'
}

// Wrapper renders the script the batch job runs: it runs exe with args,
// env (a PATH in env comes before the node's PATH) and the redirections, writes the job's exit code to
// siteagent.ExitStatusName, and exits 0, so that the batch system's
// verdict says only whether the job could run.
//
// It runs in the job's directory because the agent submits it with
// --chdir there. It must not find that directory through "$0": Slurm
// runs a copy of the script from its own spool directory.
func Wrapper(exe string, args []string, env []blah.EnvVar, stdin, stdout, stderr string) (string, error) {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Written by siteagent_gahp. Runs one HTCondor job.\n")
	b.WriteString("rm -f " + siteagent.ExitStatusName + "\n")
	var cmd strings.Builder
	// The environment goes through env(1), not shell assignments, so
	// names that are not shell identifiers still reach the job.
	if len(env) > 0 {
		cmd.WriteString("env")
		for _, e := range env {
			if !validEnvName(e.Name) {
				return "", submitError("The job's environment: %q is not a variable name", e.Name)
			}
			if strings.ContainsRune(e.Value, 0) {
				return "", submitError("The job's environment: %s has a NUL byte", e.Name)
			}
			if e.Name == "PATH" {
				// The job's PATH goes before the node's, as the blahp
				// merges them, so the node's commands are still found.
				// An empty one leaves the node's alone; an empty node's
				// adds no trailing ":", which would be the job's directory.
				if e.Value != "" {
					cmd.WriteString(" " + shellQuote("PATH="+e.Value) + `"${PATH:+:$PATH}"`)
				}
				continue
			}
			cmd.WriteString(" " + shellQuote(e.Name+"="+e.Value))
		}
		cmd.WriteString(" ")
	}
	if strings.HasPrefix(exe, "./") {
		fmt.Fprintf(&b, "chmod u+x %s 2>/dev/null\n", shellQuote(exe))
	}
	cmd.WriteString(shellQuote(exe))
	for _, a := range args {
		if strings.ContainsRune(a, 0) {
			return "", errors.New("an argument has a NUL byte")
		}
		cmd.WriteString(" " + shellQuote(a))
	}
	b.WriteString(cmd.String())
	fmt.Fprintf(&b, " <%s >%s", shellQuote(stdin), shellQuote(stdout))
	if stderr == stdout && stdout != devNull {
		b.WriteString(" 2>&1\n")
	} else {
		fmt.Fprintf(&b, " 2>%s\n", shellQuote(stderr))
	}
	b.WriteString("rc=$?\n")
	fmt.Fprintf(&b, "echo \"$rc\" > %s\n", siteagent.ExitStatusName)
	b.WriteString("exit 0\n")
	return b.String(), nil
}
