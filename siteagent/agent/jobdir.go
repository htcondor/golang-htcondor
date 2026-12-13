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

// Job directories. Each job lives in <base>/<key>, and every file
// operation on it goes through an os.Root, so neither a name from the
// server nor a symlink the job made can reach outside it.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// The agent's own files in a job's directory. Each starts with
// siteagent.InternalPrefix, which a job's inputs and outputs may not.
const (
	markerName   = ".htcondor_batch_id"
	recordName   = ".htcondor_site_agent.json"
	slurmOutName = ".htcondor_slurm.out"
	slurmErrName = ".htcondor_slurm.err"
	tmpPrefix    = ".htcondor_tmp_"
)

// DefaultJobsDir is where job directories go: $SCRATCH/htcondor-site-agent,
// where the cluster has a scratch filesystem, else under the home
// directory.
func DefaultJobsDir(lookupEnv func(string) (string, bool)) (string, error) {
	if v, ok := lookupEnv("SCRATCH"); ok && filepath.IsAbs(v) {
		return filepath.Join(v, appDir), nil
	}
	if v, ok := lookupEnv("HOME"); ok && filepath.IsAbs(v) {
		return filepath.Join(v, appDir), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding a directory for jobs: neither $SCRATCH nor $HOME is set: %w", err)
	}
	return filepath.Join(home, appDir), nil
}

// jobDirs is the base directory of the job directories.
//
// legacy, when set, is the directory an agent that served one server
// kept its job directories in, before each server had its own. A job
// whose directory is there (one the agent submitted from: it has the
// agent's record or marker) is found there; new ones are made in base.
type jobDirs struct {
	base   string
	legacy string
}

// dirFor returns the directory that holds key's: legacy for a job
// directory left there, else base.
func (d jobDirs) dirFor(key string) string {
	if d.legacy == "" || d.legacy == d.base {
		return d.base
	}
	if _, err := os.Lstat(filepath.Join(d.base, key)); err == nil {
		return d.base
	}
	for _, name := range []string{recordName, markerName} {
		if st, err := os.Lstat(filepath.Join(d.legacy, key, name)); err == nil && st.Mode().IsRegular() {
			return d.legacy
		}
	}
	return d.base
}

// path is a job's directory, for the batch system's arguments.
func (d jobDirs) path(key string) string { return filepath.Join(d.dirFor(key), key) }

// errNoJobDir means the job's directory does not exist.
var errNoJobDir = errors.New("the job's directory does not exist")

// open opens the job's directory as a root, creating it (0700) when
// create is set. The key is checked here as well as by the server: it
// becomes a directory name.
func (d jobDirs) open(key string, create bool) (*os.Root, error) {
	if !siteagent.ValidJobKey(key) {
		return nil, fmt.Errorf("%q is not a job key", key)
	}
	dir := d.dirFor(key)
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("creating the jobs directory %s: %w", dir, err)
		}
	}
	base, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoJobDir
		}
		return nil, fmt.Errorf("opening the jobs directory %s: %w", dir, err)
	}
	defer func() { _ = base.Close() }()
	if create {
		if err := base.Mkdir(key, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("creating the job's directory: %w", err)
		}
	}
	root, err := base.OpenRoot(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoJobDir
		}
		return nil, fmt.Errorf("opening the job's directory: %w", err)
	}
	return root, nil
}

// remove deletes the job's directory and everything in it, without
// following any symlink out of it.
func (d jobDirs) remove(key string) error {
	if !siteagent.ValidJobKey(key) {
		return fmt.Errorf("%q is not a job key", key)
	}
	base, err := os.OpenRoot(d.dirFor(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = base.Close() }()
	return base.RemoveAll(key)
}

// marker records a submit, so a repeated submit returns its batch id
// rather than submitting again.
type marker struct {
	BatchJobID  string    `json:"batch_job_id"`
	Generation  int       `json:"generation"`
	SubmittedAt time.Time `json:"submitted_at"`
}

func readMarker(root *os.Root) (marker, bool) {
	var m marker
	raw, err := root.ReadFile(markerName)
	if err != nil || json.Unmarshal(raw, &m) != nil || !batchIDPattern.MatchString(m.BatchJobID) {
		return marker{}, false
	}
	return m, true
}

func writeMarker(root *os.Root, m marker) error {
	raw, _ := json.Marshal(m)
	return writeRootFile(root, markerName, raw, 0o600)
}

// jobRecord is what the agent keeps of a job's description, so another
// agent of the cluster can tell its outputs from its inputs, and of its
// submit: the sbatch command line (not its environment), for a person
// finding out why a job did what it did.
type jobRecord struct {
	Key             string               `json:"key"`
	Generation      int                  `json:"generation"`
	Inputs          []string             `json:"inputs,omitempty"`
	Outputs         siteagent.OutputSpec `json:"outputs"`
	WalltimeMinutes int                  `json:"walltime_minutes,omitempty"`
	MemoryMB        int64                `json:"memory_mb,omitempty"`
	SubmitCommand   []string             `json:"submit_command,omitempty"`
}

func writeRecord(root *os.Root, r jobRecord) error {
	raw, _ := json.Marshal(r)
	return writeRootFile(root, recordName, raw, 0o600)
}

// writeRootFile writes name in root through a temporary file, so a
// reader sees the old contents or the new, never part.
func writeRootFile(root *os.Root, name string, data []byte, mode os.FileMode) error {
	tmp := tmpPrefix + strings.TrimPrefix(name, siteagent.InternalPrefix)
	if err := root.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := root.Chmod(tmp, mode); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// checkJobPath refuses a name that is not a plain relative path in the
// job's directory. The root refuses the rest: symlinks out of it.
func checkJobPath(name string) error {
	if err := siteagent.ValidJobPath(name); err != nil {
		return fmt.Errorf("refusing %w", err)
	}
	return nil
}

// errNotRegular is a file that is not a regular file: a directory, a
// FIFO, a device or a socket, which is never read as an output.
var errNotRegular = errors.New("not a regular file")

// openRegular opens name in root for reading, refusing anything but a
// regular file: opening a FIFO for reading would block until a writer
// comes.
func openRegular(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	st, err := root.Stat(name)
	if err != nil {
		return nil, nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s: %w", name, errNotRegular)
	}
	return openNoWait(root, name)
}

// openNoWait opens name without waiting on it, as a FIFO would make an
// open wait, and refuses what it opened unless it is a regular file:
// the file may have been replaced since it was looked at.
func openNoWait(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|oNonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		if err == nil {
			err = fmt.Errorf("%s: %w", name, errNotRegular)
		}
		return nil, nil, err
	}
	return f, st, nil
}

// fileDigest returns the size and SHA-256 of name in root. It refuses
// anything but a regular file.
func fileDigest(root *os.Root, name string) (int64, string, error) {
	f, _, err := openRegular(root, name)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// inputMatches reports whether the job's directory already holds the
// input, as after a release submits the job again.
func inputMatches(root *os.Root, in siteagent.InputFile) bool {
	size, sum, err := fileDigest(root, in.Name)
	return err == nil && size == in.Size && sum == in.SHA256
}

// errInputChanged is an input whose contents are not what the manifest
// says: the job is held rather than run with the wrong file.
var errInputChanged = errors.New("input changed after submit")

// writeInput streams an input into the job's directory, checking its
// size and digest before it takes its name.
func writeInput(root *os.Root, n int, in siteagent.InputFile, body io.Reader) error {
	if err := checkJobPath(in.Name); err != nil {
		return err
	}
	if dir := path.Dir(in.Name); dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating the directory for input %q: %w", in.Name, err)
		}
	}
	tmp := tmpPrefix + strconv.Itoa(n)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("writing input %q: %w", in.Name, err)
	}
	h := sha256.New()
	got, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, in.Size+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("receiving input %q: %w", in.Name, err)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); got != in.Size || sum != in.SHA256 {
		_ = root.Remove(tmp)
		return fmt.Errorf("%w: input %q should be %d bytes with SHA-256 %s, and %d bytes with SHA-256 %s arrived. "+
			"Submit the job again with the file as it is now", errInputChanged, in.Name, in.Size, in.SHA256, got, sum)
	}
	mode := os.FileMode(in.Mode)
	if mode == 0 {
		mode = 0o644
	}
	if err := root.Chmod(tmp, mode); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, in.Name); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("putting input %q in place: %w", in.Name, err)
	}
	return nil
}

// readExitStatus reads the wrapper's record of the job's exit code.
func readExitStatus(root *os.Root) *int {
	raw, err := root.ReadFile(siteagent.ExitStatusName)
	if err != nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil
	}
	return &n
}

// listOutputs lists the files to bring back from a finished job, in
// order: stdout, stderr, the declared files, then the new top-level
// files. missing are declared files that are not in the job's
// directory; a missing stdout or stderr is not counted, as HTCondor's
// starter lets those slide. unreadable are outputs, stdout and stderr
// included, that are there but are not regular files, each with why.
func listOutputs(root *os.Root, spec siteagent.OutputSpec, inputs []string) (out []siteagent.OutputFile, missing, unreadable []string,
	err error) {
	seen := map[string]bool{}
	add := func(name string, required bool) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		size, sum := int64(0), ""
		err := checkJobPath(name)
		if err == nil {
			size, sum, err = fileDigest(root, name)
		}
		switch {
		case errors.Is(err, errNotRegular):
			unreadable = append(unreadable, name+" (not a regular file)")
			return
		case errors.Is(err, fs.ErrPermission):
			// There, but not to be read by the agent: the job made it
			// private to another user. Never dropped in silence.
			unreadable = append(unreadable, name+" (permission denied)")
			return
		case err != nil:
			// A bad name or an absent file is a missing output, not a
			// failure to list.
			if required {
				missing = append(missing, name)
			}
			return
		}
		out = append(out, siteagent.OutputFile{N: len(out), Name: name, Size: size, SHA256: sum})
	}
	add(spec.Stdout, false)
	add(spec.Stderr, false)
	for _, f := range spec.Files {
		add(f, true)
	}
	if spec.NewFiles {
		skip := map[string]bool{}
		for _, in := range inputs {
			top, _, _ := strings.Cut(in, "/")
			skip[top] = true
		}
		dir, err := root.Open(".")
		if err != nil {
			return nil, nil, nil, err
		}
		ents, err := dir.ReadDir(-1)
		_ = dir.Close()
		if err != nil {
			return nil, nil, nil, err
		}
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			n := e.Name()
			if skip[n] || strings.HasPrefix(n, siteagent.InternalPrefix) || !e.Type().IsRegular() {
				continue
			}
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			add(n, false)
		}
	}
	return out, missing, unreadable, nil
}

// openOutput opens an output to send, checking it is still the file
// the job's output list describes in size.
func openOutput(root *os.Root, o siteagent.OutputFile) (io.ReadCloser, error) {
	if err := checkJobPath(o.Name); err != nil {
		return nil, err
	}
	f, st, err := openRegular(root, o.Name)
	if err != nil {
		return nil, fmt.Errorf("opening output %q: %w", o.Name, err)
	}
	if st.Size() != o.Size {
		_ = f.Close()
		return nil, fmt.Errorf("output %q changed after the job ended (now %d bytes, listed as %d)", o.Name, st.Size(), o.Size)
	}
	return f, nil
}
