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

// A job whose pod moves its own files. On a cluster that runs jobs as
// Kubernetes pods, the agent never holds a job's files: the pod's
// stage-in container fetches the inputs, and its stage-out container
// lists the outputs and sends them, each with the job's transfer token.
// The agent obtains that token by token exchange, as it does a job's
// credential, and keeps it current in the pod's Secret.
//
// A transfer token works on its own job's file endpoints, under
// PathAgentJobs/<key>, and nowhere else:
//
//	GET  .../inputs/<n>               receive an input
//	POST .../outputs                  the job's output list (PodOutputs)
//	GET  .../outputs/wanted?wait=60   long-poll: outputs someone waits for
//	PUT  .../outputs/<n>?transfer=    send one output

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// SiteJobTransferTokenType is the requested_token_type of a job's
	// transfer token. The subject is the job (SiteJobTokenType), as for
	// its credential.
	//nolint:gosec // G101: an OAuth token-type URN, not a credential
	SiteJobTransferTokenType = "urn:htcondor:params:oauth:token-type:site-job-transfer"
	// TransferTokenPrefix starts every transfer token, so the server
	// tells one from an agent's access token without a lookup.
	TransferTokenPrefix = "htsjt_"
	// TransferTokenLifetime is a transfer token's life. The agent
	// renews it at half-life.
	TransferTokenLifetime = time.Hour
	// PathOutputsWanted follows PathAgentJobs/<key>.
	PathOutputsWanted = "/outputs/wanted"
)

// PodOutputs is a finished job's output list, as its pod's stage-out
// container makes it: Outputs to bring back, in order; Missing, the
// declared outputs the job did not leave; and Unreadable, outputs that
// are there but could not be read, each with why.
type PodOutputs struct {
	Generation int          `json:"generation"`
	Outputs    []OutputFile `json:"outputs"`
	Missing    []string     `json:"missing,omitempty"`
	Unreadable []string     `json:"unreadable,omitempty"`
}

// maxUnreadableEntry bounds one Unreadable entry: a name and why.
const maxUnreadableEntry = 1280

// Validate checks a list from a pod, which the server does not trust.
func (p *PodOutputs) Validate() error {
	if p.Generation < 1 {
		return errors.New("the output list names no generation")
	}
	if len(p.Outputs) > MaxOutputFiles || len(p.Missing) > MaxOutputFiles || len(p.Unreadable) > MaxOutputFiles {
		return fmt.Errorf("at most %d outputs", MaxOutputFiles)
	}
	seen := map[string]bool{}
	for i, o := range p.Outputs {
		if o.N != i {
			return fmt.Errorf("output %q is number %d in place %d", o.Name, o.N, i)
		}
		if err := ValidJobPath(o.Name); err != nil {
			return fmt.Errorf("output: %w", err)
		}
		if seen[o.Name] {
			return fmt.Errorf("output %q is listed twice", o.Name)
		}
		seen[o.Name] = true
		if o.Size < 0 || !sha256Pattern.MatchString(o.SHA256) || o.Fetched {
			return fmt.Errorf("output %q: a size, and a sha256 of 64 lowercase hex digits", o.Name)
		}
	}
	for _, m := range p.Missing {
		if err := ValidJobPath(m); err != nil {
			return fmt.Errorf("missing output: %w", err)
		}
	}
	for _, u := range p.Unreadable {
		if u == "" || len(u) > maxUnreadableEntry || strings.ContainsFunc(u, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("an unreadable output is not up to %d printable bytes", maxUnreadableEntry)
		}
	}
	return nil
}

// WantedOutput is an output someone waits for: send it with PUT
// .../outputs/<N>?transfer=<Transfer>, if it is the file the pod listed.
type WantedOutput struct {
	Transfer string    `json:"transfer"`
	N        int       `json:"n"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	SHA256   string    `json:"sha256"`
	Expires  time.Time `json:"expires"`
}

// WantedOutputsResponse answers the long-poll; empty when the wait ran
// out.
type WantedOutputsResponse struct {
	Outputs []WantedOutput `json:"outputs"`
}

// TransferClient calls a job's file endpoints with its transfer token,
// as the pod's stage-in and stage-out containers do.
type TransferClient struct {
	BaseURL    string
	HTTPClient *http.Client
	// Token returns the transfer token, read anew for each request: the
	// agent renews it in place.
	Token     func() (string, error)
	UserAgent string
}

func (c *TransferClient) jobPath(key, rest string) string {
	return trimSlash(c.BaseURL) + PathAgentJobs + "/" + url.PathEscape(key) + rest
}

func (c *TransferClient) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *TransferClient) request(ctx context.Context, method, u string, body io.Reader) (*http.Request, error) {
	if c.Token == nil {
		return nil, errors.New("the client has no transfer token")
	}
	tok, err := c.Token()
	if err != nil {
		return nil, fmt.Errorf("reading the transfer token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(tok))
	return req, nil
}

// FetchInput opens input n of job key, which the server relays from the
// access point. The caller checks it against the manifest and closes
// it. A 504 means the access point did not start sending in time.
func (c *TransferClient) FetchInput(ctx context.Context, key string, n int) (io.ReadCloser, int64, error) {
	req, err := c.request(ctx, http.MethodGet, c.jobPath(key, "/inputs/"+strconv.Itoa(n)), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := doStream(c.client(), c.UserAgent, req)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// PostOutputs sends a finished job's output list.
func (c *TransferClient) PostOutputs(ctx context.Context, key string, p PodOutputs) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	req, err := c.request(ctx, http.MethodPost, c.jobPath(key, "/outputs"), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return sendJSON(c.client(), c.UserAgent, req, nil)
}

// WantedOutputs waits up to wait for outputs of job key someone waits
// for.
func (c *TransferClient) WantedOutputs(ctx context.Context, key string, wait time.Duration) ([]WantedOutput, error) {
	req, err := c.request(ctx, http.MethodGet,
		c.jobPath(key, PathOutputsWanted+"?wait="+strconv.Itoa(int(wait/time.Second))), nil)
	if err != nil {
		return nil, err
	}
	var out WantedOutputsResponse
	if err := sendJSON(c.client(), c.UserAgent, req, &out); err != nil {
		return nil, err
	}
	return out.Outputs, nil
}

// SendOutput streams one wanted output of job key. The caller checks w
// against its own list first; body is the file from its start.
func (c *TransferClient) SendOutput(ctx context.Context, key string, w WantedOutput, body io.Reader) error {
	if w.Size == 0 {
		body = http.NoBody
	}
	req, err := c.request(ctx, http.MethodPut,
		c.jobPath(key, "/outputs/"+strconv.Itoa(w.N)+"?transfer="+url.QueryEscape(w.Transfer)), body)
	if err != nil {
		return err
	}
	req.ContentLength = w.Size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(HeaderContentSHA256, w.SHA256)
	resp, err := doStream(c.client(), c.UserAgent, req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return resp.Body.Close()
}
