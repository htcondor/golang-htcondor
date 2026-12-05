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

// The GAHP's state directory: one record per remote job, with the
// manifest it sends inputs from and where outputs go, so that a GAHP
// started again answers for jobs the one before it submitted.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/siteagent"
)

// recordInput is one input of the manifest.
type recordInput struct {
	Name   string `json:"name"`
	Path   string `json:"path,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
	URL    string `json:"url,omitempty"`
}

// jobRecord is what the GAHP keeps of one remote job.
type jobRecord struct {
	// Server is the API server's host[:port], as in the job's id.
	Server     string `json:"server,omitempty"`
	Cluster    string `json:"cluster"`
	Key        string `json:"key"`
	SubmitHash string `json:"submit_hash"`
	Generation int    `json:"generation"`

	Iwd        string            `json:"iwd"`
	Executable string            `json:"executable,omitempty"`
	Inputs     []recordInput     `json:"inputs"`
	Outputs    map[string]string `json:"outputs"`
	NewFiles   bool              `json:"new_files,omitempty"`
	Remaps     map[string]string `json:"remaps,omitempty"`
	ClusterID  int               `json:"cluster_id,omitempty"`
	ProcID     int               `json:"proc_id,omitempty"`
	HaveProcID bool              `json:"have_proc_id,omitempty"`

	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`

	// AwaitingInputs is set while the agent may still ask for inputs.
	AwaitingInputs bool `json:"awaiting_inputs,omitempty"`
	// Cancelled is set once the gridmanager cancelled the job, or its
	// submit failed: a submit with the same key makes a new job.
	Cancelled bool `json:"cancelled,omitempty"`
	// Fetched are the outputs already in place, by name, with their
	// digests.
	Fetched map[string]string `json:"fetched,omitempty"`
	// OutputsDone is set once every output is in place and the job's
	// usage was given to the schedd: from then on it reports 4.
	OutputsDone   bool   `json:"outputs_done,omitempty"`
	OutputError   string `json:"output_error,omitempty"`
	FetchFailures int    `json:"fetch_failures,omitempty"`
	// CleanupRequested is set once the job's directory on the cluster
	// was asked to be removed.
	CleanupRequested bool `json:"cleanup_requested,omitempty"`
	// Final is the last status the job reported once it ended, for
	// when the server has forgotten it.
	Final *siteagent.StatusAd `json:"final,omitempty"`

	// legacy is set on a record read from where records were kept
	// before they named their server; saving it moves it.
	legacy bool
}

func (r *jobRecord) id() string { return siteagent.GridJobID(r.Server, r.Cluster, r.Key) }

// spec is the record's view of the job's outputs.
func (r *jobRecord) spec() *Spec {
	return &Spec{Iwd: r.Iwd, Outputs: r.Outputs, Remaps: r.Remaps}
}

// recordStore keeps records in <dir>/records/<server>/<cluster>/<key>.json.
// A record from before records named their server is in
// <dir>/jobs/<cluster>/<key>.json, and is the first server's.
type recordStore struct {
	dir string
}

func (s *recordStore) path(server, cluster, key string) string {
	return filepath.Join(s.dir, "records", server, cluster, key+".json")
}

func (s *recordStore) legacyPath(cluster, key string) string {
	return filepath.Join(s.dir, "jobs", cluster, key+".json")
}

func (s *recordStore) save(r *jobRecord) error {
	r.Updated = time.Now().UTC()
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := s.path(r.Server, r.Cluster, r.Key)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	if err := writeFileAtomic(p, raw, 0o600); err != nil {
		return err
	}
	if r.legacy {
		r.legacy = false
		if err := os.Remove(s.legacyPath(r.Cluster, r.Key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// loadAll reads every record, removing those not updated since
// pruneBefore. A legacy record becomes defaultServer's.
func (s *recordStore) loadAll(pruneBefore time.Time, defaultServer string) (map[string]*jobRecord, []error) {
	out := map[string]*jobRecord{}
	var errs []error
	servers, err := os.ReadDir(filepath.Join(s.dir, "records"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, sv := range servers {
		if sv.IsDir() && siteagent.ValidServerHost(sv.Name()) {
			errs = append(errs, s.loadDir(filepath.Join(s.dir, "records", sv.Name()), sv.Name(), pruneBefore, out)...)
		}
	}
	errs = append(errs, s.loadDir(filepath.Join(s.dir, "jobs"), "", pruneBefore, out)...)
	if defaultServer != "" {
		var legacy []*jobRecord
		for id, r := range out {
			if r.legacy {
				delete(out, id)
				legacy = append(legacy, r)
			}
		}
		for _, r := range legacy {
			r.Server = defaultServer
			if _, moved := out[r.id()]; moved {
				// Saved since: the copy in records/ is the record.
				if err := os.Remove(s.legacyPath(r.Cluster, r.Key)); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			out[r.id()] = r
		}
	}
	return out, errs
}

// loadDir reads the records in dir/<cluster>/<key>.json, those of
// server, or legacy ones when server is empty, into out.
func (s *recordStore) loadDir(dir, server string, pruneBefore time.Time, out map[string]*jobRecord) []error {
	var errs []error
	clusters, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		return errs
	}
	for _, c := range clusters {
		if !c.IsDir() || !siteagent.ValidClusterName(c.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, c.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			key, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !siteagent.ValidJobKey(key) {
				continue
			}
			p := filepath.Join(dir, c.Name(), f.Name())
			raw, err := os.ReadFile(p) //nolint:gosec // the GAHP's own state directory
			if err != nil {
				errs = append(errs, err)
				continue
			}
			var r jobRecord
			if err := json.Unmarshal(raw, &r); err != nil || r.Cluster != c.Name() || r.Key != key || r.Server != server {
				errs = append(errs, fmt.Errorf("%s: not a job record", p))
				continue
			}
			if r.Updated.Before(pruneBefore) {
				_ = os.Remove(p)
				continue
			}
			r.legacy = server == ""
			out[r.id()] = &r
		}
	}
	return errs
}

// jobKey is the remote job key of a submit: the SubmitKey hash for the
// first generation, then "<hash>-<n>".
func jobKey(hash string, generation int) string {
	if generation <= 1 {
		return hash
	}
	return fmt.Sprintf("%s-%d", hash, generation)
}
