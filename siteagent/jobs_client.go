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
	"time"
)

// maxErrorBody bounds the error body read from a streaming endpoint.
const maxErrorBody = 64 << 10

// ListJobs reads one page of the agent's cluster's active jobs, after
// the key after ("" for the first page).
func (c *Client) ListJobs(ctx context.Context, after string) (*AgentJobList, error) {
	path := PathAgentJobs
	if after != "" {
		path += "?after=" + url.QueryEscape(after)
	}
	var out AgentJobList
	if err := c.agentDo(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ReportJobs sends the agent's job status changes.
func (c *Client) ReportJobs(ctx context.Context, rep JobStatusReport) (*JobStatusReportResponse, error) {
	if len(rep.Jobs) > MaxBulkStatus {
		return nil, fmt.Errorf("%d updates in one report; at most %d", len(rep.Jobs), MaxBulkStatus)
	}
	var out JobStatusReportResponse
	if err := c.agentCall(ctx, PathAgentJobsStatus, rep, 0, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func agentFilePath(key, dir string, n int, q url.Values) string {
	return PathAgentJobs + "/" + url.PathEscape(key) + "/" + dir + "/" + strconv.Itoa(n) + "?" + q.Encode()
}

// FetchInput asks the server for input n of job key, which it relays
// from the access point. It returns the body and its length; the
// caller checks the contents against the manifest and closes the body.
// A 504 means the access point did not start sending in time: ask
// again later.
func (c *Client) FetchInput(ctx context.Context, sessionID, key string, n int) (io.ReadCloser, int64, error) {
	resp, err := c.agentStream(ctx, func(tok string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			c.BaseURL+agentFilePath(key, "inputs", n, url.Values{"session": {sessionID}}), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		return req, nil
	})
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// SendOutput streams one output for a TaskJobSendOutput. open is
// called for each attempt and must return the file from its start.
func (c *Client) SendOutput(ctx context.Context, sessionID string, t JobSendOutputTask, open func() (io.ReadCloser, error)) error {
	resp, err := c.agentStream(ctx, func(tok string) (*http.Request, error) {
		body, err := open()
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut,
			c.BaseURL+agentFilePath(t.Key, "outputs", t.Output.N, url.Values{"session": {sessionID}, "transfer": {t.Transfer}}), body)
		if err != nil {
			_ = body.Close()
			return nil, err
		}
		req.ContentLength = t.Output.Size
		if t.Output.Size == 0 {
			req.Body = http.NoBody
			_ = body.Close()
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set(HeaderContentSHA256, t.Output.SHA256)
		req.Header.Set("Authorization", "Bearer "+tok)
		return req, nil
	})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return resp.Body.Close()
}

// agentStream sends the request build makes with the agent's token and
// returns a 2xx response with its body unread. A 401 refreshes the
// token once and builds the request again.
func (c *Client) agentStream(ctx context.Context, build func(tok string) (*http.Request, error)) (*http.Response, error) {
	if c.Tokens == nil {
		return nil, errors.New("the client has no token source")
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.Tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		req, err := build(tok)
		if err != nil {
			return nil, err
		}
		resp, err := doStream(c.httpClient(), c.UserAgent, req)
		if StatusOf(err) != http.StatusUnauthorized {
			return resp, err
		}
		if attempt > 0 {
			return nil, fmt.Errorf("%w (%s)", ErrReauthRequired, err.Error())
		}
		if _, err := c.Tokens.ForceRefresh(ctx, tok); err != nil {
			return nil, err
		}
	}
}

// doStream sends req and returns a 2xx response with its body unread,
// or an *APIError.
func doStream(hc *http.Client, userAgent string, req *http.Request) (*http.Response, error) {
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return nil, newAPIError(resp, raw)
}

// UserClient calls the job endpoints as a user: the GAHP with its
// IDTOKEN, or a person's script. Authorize adds the caller's
// credential to each request.
type UserClient struct {
	BaseURL    string
	HTTPClient *http.Client
	Authorize  func(*http.Request)
	UserAgent  string
}

// NewUserClient returns a client for the server at baseURL.
func NewUserClient(baseURL string, hc *http.Client, authorize func(*http.Request)) *UserClient {
	if hc == nil {
		hc = http.DefaultClient
	}
	return &UserClient{BaseURL: trimSlash(baseURL), HTTPClient: hc, Authorize: authorize}
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

func (u *UserClient) request(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if u.Authorize != nil {
		u.Authorize(req)
	}
	return req, nil
}

func (u *UserClient) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := u.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return sendJSON(u.HTTPClient, u.UserAgent, req, out)
}

func waitQuery(wait time.Duration) string {
	if wait <= 0 {
		return ""
	}
	return "?wait=" + strconv.Itoa(int(wait.Round(time.Second)/time.Second)) + "s"
}

// CreateJob creates job key on cluster, or returns it if it exists with
// the same description; another description is a 409. wait, up to
// MaxWaitSeconds, waits for the agent's submit result.
func (u *UserClient) CreateJob(ctx context.Context, cluster, key string, d JobDescription, wait time.Duration) (*JobView, error) {
	var v JobView
	if err := u.call(ctx, http.MethodPut, JobPath(cluster, key)+waitQuery(wait), d, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// Job reads one job.
func (u *UserClient) Job(ctx context.Context, cluster, key string) (*JobView, error) {
	var v JobView
	if err := u.call(ctx, http.MethodGet, JobPath(cluster, key), nil, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// JobsStatus reads up to MaxBulkStatus jobs by JobID.
func (u *UserClient) JobsStatus(ctx context.Context, ids []string) (*JobsStatusResponse, error) {
	var out JobsStatusResponse
	if err := u.call(ctx, http.MethodPost, PathClusterJobsStatus, JobsStatusRequest{IDs: ids}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Wanted waits up to wait for inputs that agents are waiting for.
func (u *UserClient) Wanted(ctx context.Context, wait time.Duration) ([]WantedInput, error) {
	var out WantedResponse
	if err := u.call(ctx, http.MethodPost, PathTransfersWanted, WantedRequest{WaitSeconds: int(wait / time.Second)}, &out); err != nil {
		return nil, err
	}
	return out.Transfers, nil
}

// SendInput streams one wanted input. The caller checks w against the
// job's own manifest first.
func (u *UserClient) SendInput(ctx context.Context, w WantedInput, body io.Reader) error {
	if w.Size == 0 {
		body = http.NoBody
	}
	req, err := u.request(ctx, http.MethodPut,
		JobPath(w.Cluster, w.Key)+"/inputs/"+strconv.Itoa(w.N)+"?transfer="+url.QueryEscape(w.Transfer), body)
	if err != nil {
		return err
	}
	req.ContentLength = w.Size
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := doStream(u.HTTPClient, u.UserAgent, req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return resp.Body.Close()
}

// FetchOutput opens output n of a finished job, which the server relays
// from the agent. The caller checks it against the output list and
// closes it. A 504 means the agent did not start sending in time.
func (u *UserClient) FetchOutput(ctx context.Context, cluster, key string, n int) (io.ReadCloser, int64, error) {
	req, err := u.request(ctx, http.MethodGet, JobPath(cluster, key)+"/outputs/"+strconv.Itoa(n), nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := doStream(u.HTTPClient, u.UserAgent, req)
	if err != nil {
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

// Hold holds a job in the batch system.
func (u *UserClient) Hold(ctx context.Context, cluster, key string, wait time.Duration) (*JobView, error) {
	return u.action(ctx, cluster, key, "hold", wait)
}

// Release releases a held job: in the batch system, or by submitting
// it again when its batch job ended.
func (u *UserClient) Release(ctx context.Context, cluster, key string, wait time.Duration) (*JobView, error) {
	return u.action(ctx, cluster, key, "release", wait)
}

func (u *UserClient) action(ctx context.Context, cluster, key, what string, wait time.Duration) (*JobView, error) {
	var v JobView
	if err := u.call(ctx, http.MethodPost, JobPath(cluster, key)+"/"+what+waitQuery(wait), struct{}{}, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

// DeleteJob cancels an active job, or cleans up one that has ended.
// It returns the job as the request left it, or nil when there was
// nothing left to do.
func (u *UserClient) DeleteJob(ctx context.Context, cluster, key string, wait time.Duration) (*JobView, error) {
	req, err := u.request(ctx, http.MethodDelete, JobPath(cluster, key)+waitQuery(wait), nil)
	if err != nil {
		return nil, err
	}
	var v JobView
	if err := sendJSON(u.HTTPClient, u.UserAgent, req, &v); err != nil {
		return nil, err
	}
	if v.Key == "" {
		return nil, nil
	}
	return &v, nil
}
