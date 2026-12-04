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
}

func (r *jobRecord) id() string { return siteagent.JobID(r.Cluster, r.Key) }

// spec is the record's view of the job's outputs.
func (r *jobRecord) spec() *Spec {
	return &Spec{Iwd: r.Iwd, Outputs: r.Outputs, Remaps: r.Remaps}
}

// recordStore keeps records in <dir>/jobs/<cluster>/<key>.json.
type recordStore struct {
	dir string
}

func (s *recordStore) path(cluster, key string) string {
	return filepath.Join(s.dir, "jobs", cluster, key+".json")
}

func (s *recordStore) save(r *jobRecord) error {
	r.Updated = time.Now().UTC()
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := s.path(r.Cluster, r.Key)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(p, raw, 0o600)
}

// loadAll reads every record, removing those not updated since
// pruneBefore.
func (s *recordStore) loadAll(pruneBefore time.Time) (map[string]*jobRecord, []error) {
	out := map[string]*jobRecord{}
	var errs []error
	clusters, err := os.ReadDir(filepath.Join(s.dir, "jobs"))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
		return out, errs
	}
	for _, c := range clusters {
		if !c.IsDir() || !siteagent.ValidClusterName(c.Name()) {
			continue
		}
		files, err := os.ReadDir(filepath.Join(s.dir, "jobs", c.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range files {
			key, ok := strings.CutSuffix(f.Name(), ".json")
			if !ok || !siteagent.ValidJobKey(key) {
				continue
			}
			p := filepath.Join(s.dir, "jobs", c.Name(), f.Name())
			raw, err := os.ReadFile(p) //nolint:gosec // the GAHP's own state directory
			if err != nil {
				errs = append(errs, err)
				continue
			}
			var r jobRecord
			if err := json.Unmarshal(raw, &r); err != nil || r.Cluster != c.Name() || r.Key != key {
				errs = append(errs, fmt.Errorf("%s: not a job record", p))
				continue
			}
			if r.Updated.Before(pruneBefore) {
				_ = os.Remove(p)
				continue
			}
			out[r.id()] = &r
		}
	}
	return out, errs
}

// jobKey is the remote job key of a submit: the SubmitKey hash for the
// first generation, then "<hash>-<n>".
func jobKey(hash string, generation int) string {
	if generation <= 1 {
		return hash
	}
	return fmt.Sprintf("%s-%d", hash, generation)
}
