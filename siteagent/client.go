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
	"strings"
	"time"
)

// maxResponseBytes bounds every response body the client reads. The
// largest answer is a claim carrying task payloads; nothing the server
// sends an agent comes near this, and an error page from a proxy in
// between must not be able to exhaust the login node's memory.
const maxResponseBytes = 8 << 20

// maxRetryAfter is the longest Retry-After the client waits out by
// itself. A longer one is returned to the caller in APIError, whose
// reconnect loop decides.
const maxRetryAfter = 2 * time.Minute

// retriesOn429 is how many times a request answered 429 or 503 with a
// Retry-After is sent again before the error is returned.
const retriesOn429 = 2

// ErrReauthRequired means the server no longer accepts this agent's
// credentials: the refresh token was refused, or an access token fresh
// from a refresh was. Only a new enrollment fixes it.
var ErrReauthRequired = errors.New("the server no longer accepts this agent's credentials; enroll it again")

// Device grant outcomes that end the polling (RFC 8628 section 3.5).
var (
	ErrAccessDenied = errors.New("the sign-in was denied")
	ErrCodeExpired  = errors.New("the code expired before it was approved")
)

// APIError is an error answer from the server.
type APIError struct {
	// Status is the HTTP status code.
	Status int
	// Body is the server's error body, when it sent one.
	Body Error
	// Conflict is set on a 409 answer to a session request: who holds
	// the cluster's lease.
	Conflict *SessionConflict
	// RetryAfter is the server's Retry-After, zero when it sent none.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := e.Body.Message
	if msg == "" && e.Conflict != nil {
		msg = e.Conflict.Message
	}
	if msg == "" {
		msg = e.Body.Error
	}
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	return fmt.Sprintf("server answered %d: %s", e.Status, msg)
}

// StatusOf returns the HTTP status of an APIError in err's chain, or 0.
func StatusOf(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 0
}

// SessionNotHeld reports whether err is the server's refusal of a
// session that does not hold the cluster's lease. A server from before
// ErrorSessionNotHeld is told by its message.
func SessionNotHeld(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Conflict != nil {
		return false
	}
	return ae.Body.Error == ErrorSessionNotHeld || strings.HasPrefix(ae.Body.Message, SessionNotHeldMessage)
}

// RetryAfterOf returns the Retry-After of an APIError in err's chain,
// or 0.
func RetryAfterOf(err error) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.RetryAfter
	}
	return 0
}

// Client talks to an HTCondor API server as a site agent.
type Client struct {
	// BaseURL is the server's external URL, without a trailing slash.
	BaseURL string
	// HTTPClient sends the requests. http.DefaultClient when nil; its
	// transport honors HTTPS_PROXY and NO_PROXY.
	HTTPClient *http.Client
	// Tokens supplies the bearer token for the agent endpoints.
	Tokens *TokenSource
	// UserAgent is sent with every request when set.
	UserAgent string

	// slowDown is how much a slow_down answer adds to the device
	// polling interval. RFC 8628 says 5 seconds; tests shorten it.
	slowDown time.Duration
	// sleep waits for d or until ctx is done. Tests replace it.
	sleep func(ctx context.Context, d time.Duration) error
}

// NewClient returns a client for the server at baseURL.
func NewClient(baseURL string, hc *http.Client) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), HTTPClient: hc}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *Client) wait(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	return Sleep(ctx, d)
}

// Sleep waits for d, or returns ctx's error if it is done first.
func Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Metadata is the part of the server's RFC 8414 metadata the agent
// uses.
type Metadata struct {
	Issuer                      string `json:"issuer"`
	TokenEndpoint               string `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
}

// Discover reads the server's OAuth2 authorization server metadata.
func (c *Client) Discover(ctx context.Context) (*Metadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return nil, err
	}
	var md Metadata
	if err := c.send(req, &md); err != nil {
		return nil, fmt.Errorf("reading the server's sign-in settings: %w", err)
	}
	if md.TokenEndpoint == "" || md.DeviceAuthorizationEndpoint == "" {
		return nil, errors.New("the server does not offer device sign-in (its metadata names no device_authorization_endpoint or token_endpoint)")
	}
	return &md, nil
}

// DeviceAuthorization is the server's answer to a device authorization
// request (RFC 8628 section 3.2).
type DeviceAuthorization struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval,omitempty"`
}

// StartDeviceAuthorization asks the server for a user code, sending
// the agent's report for the approval page.
func (c *Client) StartDeviceAuthorization(ctx context.Context, md *Metadata, report EnrollmentReport) (*DeviceAuthorization, error) {
	if err := report.Validate(); err != nil {
		return nil, fmt.Errorf("the agent's own report is not valid: %w", err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxReportBytes {
		return nil, fmt.Errorf("the agent's report is %d bytes; the server takes at most %d", len(raw), MaxReportBytes)
	}
	form := url.Values{}
	form.Set("client_id", ClientID)
	form.Set("scope", strings.Join(Scopes, " "))
	form.Set(ReportFormField, string(raw))
	var da DeviceAuthorization
	if err := c.postForm(ctx, md.DeviceAuthorizationEndpoint, form, &da); err != nil {
		return nil, fmt.Errorf("starting the sign-in: %w", err)
	}
	if da.DeviceCode == "" || da.UserCode == "" || da.VerificationURI == "" {
		return nil, errors.New("the server's sign-in answer is missing the device code, user code or verification URL")
	}
	return &da, nil
}

// Token is what a token endpoint grants.
type Token struct {
	AccessToken  string
	RefreshToken string
	// Expiry is when the access token stops working; zero when the
	// server did not say.
	Expiry time.Time
	Scope  string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

func (r tokenResponse) token(now time.Time) *Token {
	t := &Token{AccessToken: r.AccessToken, RefreshToken: r.RefreshToken, Scope: r.Scope}
	if r.ExpiresIn > 0 {
		t.Expiry = now.Add(time.Duration(r.ExpiresIn) * time.Second)
	}
	return t
}

// PollDeviceToken polls the token endpoint until the person approves
// or denies the sign-in, or the code expires (RFC 8628 section 3.4).
// interval overrides the server's polling interval when positive; only
// tests set it.
func (c *Client) PollDeviceToken(ctx context.Context, md *Metadata, da *DeviceAuthorization, interval time.Duration) (*Token, error) {
	if interval <= 0 {
		interval = time.Duration(da.Interval) * time.Second
	}
	if interval <= 0 {
		interval = 5 * time.Second // RFC 8628 section 3.2
	}
	slowDown := c.slowDown
	if slowDown <= 0 {
		slowDown = 5 * time.Second
	}
	var deadline time.Time
	if da.ExpiresIn > 0 {
		deadline = time.Now().Add(time.Duration(da.ExpiresIn) * time.Second)
	}
	form := url.Values{}
	form.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
	form.Set("device_code", da.DeviceCode)
	form.Set("client_id", ClientID)
	wait := interval
	for {
		if err := c.wait(ctx, wait); err != nil {
			return nil, err
		}
		wait = interval
		if !deadline.IsZero() && time.Now().After(deadline) {
			return nil, ErrCodeExpired
		}
		var tr tokenResponse
		err := c.postFormOnce(ctx, md.TokenEndpoint, form, &tr)
		if err == nil {
			if tr.AccessToken == "" {
				return nil, errors.New("the server's token answer carried no access token")
			}
			return tr.token(time.Now()), nil
		}
		var ae *APIError
		if !errors.As(err, &ae) {
			return nil, err
		}
		switch ae.Body.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += slowDown
			wait = interval
			continue
		case "access_denied":
			return nil, ErrAccessDenied
		case "expired_token":
			return nil, ErrCodeExpired
		}
		if ae.Status == http.StatusTooManyRequests || ae.Status == http.StatusServiceUnavailable {
			if ae.RetryAfter > wait {
				wait = ae.RetryAfter
			}
			continue
		}
		return nil, fmt.Errorf("waiting for the sign-in: %w", err)
	}
}

// Refresh redeems a refresh token. The server rotates refresh tokens,
// so the returned token's RefreshToken replaces the one passed in; the
// old one no longer works.
func (c *Client) Refresh(ctx context.Context, md *Metadata, refreshToken string) (*Token, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", ClientID)
	var tr tokenResponse
	if err := c.postForm(ctx, md.TokenEndpoint, form, &tr); err != nil {
		var ae *APIError
		if errors.As(err, &ae) && (ae.Body.Error == "invalid_grant" || ae.Status == http.StatusUnauthorized) {
			return nil, fmt.Errorf("%w (%s)", ErrReauthRequired, ae.Error())
		}
		return nil, fmt.Errorf("refreshing the agent's token: %w", err)
	}
	if tr.AccessToken == "" {
		return nil, errors.New("the server's refresh answer carried no access token")
	}
	return tr.token(time.Now()), nil
}

// Session opens or renews the agent's session. A 409 answer is an
// *APIError whose Conflict says who holds the lease.
func (c *Client) Session(ctx context.Context, req SessionRequest) (*SessionResponse, error) {
	var resp SessionResponse
	if err := c.agentCall(ctx, PathAgentSession, req, 0, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Manifest reads the builds the server offers (no credential needed).
func (c *Client) Manifest(ctx context.Context) (*Manifest, error) {
	var m Manifest
	err := c.sendRetrying(ctx, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+PathManifest, nil)
	}, &m)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// DownloadBuild starts the download of platform's build ("linux-amd64")
// and returns its body, unread. No credential is needed; the caller
// checks the bytes against the manifest.
func (c *Client) DownloadBuild(ctx context.Context, platform string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.BaseURL+PathDownload+"?platform="+url.QueryEscape(platform), nil)
	if err != nil {
		return nil, err
	}
	resp, err := doStream(c.httpClient(), c.UserAgent, req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// PostProbe sends a probe report.
func (c *Client) PostProbe(ctx context.Context, report ProbeReport) error {
	return c.agentCall(ctx, PathAgentProbe, report, MaxProbeReportBytes, nil)
}

// Claim long-polls for tasks. ctx should allow for req.WaitSeconds.
func (c *Client) Claim(ctx context.Context, req ClaimRequest) (*ClaimResponse, error) {
	var resp ClaimResponse
	if err := c.agentCall(ctx, PathAgentClaim, req, 0, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PostResult sends one task's result.
func (c *Client) PostResult(ctx context.Context, taskID string, result TaskResult) error {
	if taskID == "" || strings.ContainsAny(taskID, "/?#") {
		return fmt.Errorf("task id %q cannot be put in a path", taskID)
	}
	return c.agentCall(ctx, PathAgentTasks+"/"+url.PathEscape(taskID)+"/result", result, MaxTaskResultBytes, nil)
}

// agentCall POSTs in as JSON to an agent endpoint with the agent's
// bearer token and decodes the answer into out. A 401 refreshes the
// token once and tries again; a second 401 is ErrReauthRequired.
func (c *Client) agentCall(ctx context.Context, path string, in any, limit int, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	if limit > 0 && len(body) > limit {
		return fmt.Errorf("the request is %d bytes; the server takes at most %d", len(body), limit)
	}
	return c.agentDo(ctx, http.MethodPost, path, body, out)
}

// agentDo sends body (JSON, or nothing when nil) to an agent endpoint
// with the agent's bearer token and decodes the answer into out.
func (c *Client) agentDo(ctx context.Context, method, path string, body []byte, out any) error {
	if c.Tokens == nil {
		return errors.New("the client has no token source")
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.Tokens.Token(ctx)
		if err != nil {
			return err
		}
		err = c.sendRetrying(ctx, func() (*http.Request, error) {
			var rd io.Reader
			if body != nil {
				rd = bytes.NewReader(body)
			}
			req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
			if err != nil {
				return nil, err
			}
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			return req, nil
		}, out)
		if StatusOf(err) != http.StatusUnauthorized {
			return err
		}
		if attempt > 0 {
			return fmt.Errorf("%w (%s)", ErrReauthRequired, err.Error())
		}
		// The token may have been revoked or expired early; one
		// refresh tells a stale token from a revoked agent.
		if _, err := c.Tokens.ForceRefresh(ctx, tok); err != nil {
			return err
		}
	}
}

func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	return c.sendRetrying(ctx, func() (*http.Request, error) {
		return newFormRequest(ctx, endpoint, form)
	}, out)
}

func (c *Client) postFormOnce(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := newFormRequest(ctx, endpoint, form)
	if err != nil {
		return err
	}
	return c.send(req, out)
}

func newFormRequest(ctx context.Context, endpoint string, form url.Values) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req, nil
}

// sendRetrying sends the request build makes, again after the server's
// Retry-After when it answers 429 or 503 with a short one.
func (c *Client) sendRetrying(ctx context.Context, build func() (*http.Request, error), out any) error {
	for attempt := 0; ; attempt++ {
		req, err := build()
		if err != nil {
			return err
		}
		err = c.send(req, out)
		st := StatusOf(err)
		if st != http.StatusTooManyRequests && st != http.StatusServiceUnavailable {
			return err
		}
		ra := RetryAfterOf(err)
		if attempt >= retriesOn429 || ra <= 0 || ra > maxRetryAfter {
			return err
		}
		if werr := c.wait(ctx, ra); werr != nil {
			return werr
		}
	}
}

// send sends req and decodes a 2xx JSON answer into out, or returns an
// *APIError.
func (c *Client) send(req *http.Request, out any) error {
	return sendJSON(c.httpClient(), c.UserAgent, req, out)
}

// sendJSON sends req with hc and decodes a 2xx JSON answer into out, or
// returns an *APIError.
func sendJSON(hc *http.Client, userAgent string, req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("reading the server's answer: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return fmt.Errorf("the server's answer is larger than %d bytes", maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return newAPIError(resp, raw)
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("reading the server's answer: %w", err)
	}
	return nil
}

func newAPIError(resp *http.Response, raw []byte) *APIError {
	ae := &APIError{Status: resp.StatusCode, RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	// The server writes {"error","message","code"}; a standard OAuth
	// error says error_description instead of message.
	var body struct {
		Error
		Description string `json:"error_description"`
	}
	if json.Unmarshal(raw, &body) == nil {
		ae.Body = body.Error
		if ae.Body.Message == "" {
			ae.Body.Message = body.Description
		}
	}
	if resp.StatusCode == http.StatusConflict {
		var sc SessionConflict
		if json.Unmarshal(raw, &sc) == nil && (sc.Host != "" || !sc.Expires.IsZero()) {
			ae.Conflict = &sc
		}
	}
	return ae
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
