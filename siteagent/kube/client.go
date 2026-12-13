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

// Package kube is a small client for the few Kubernetes API calls the
// site agent makes in its own namespace: pods (create, get, list by
// label, patch, delete) and Secrets (create, get, list, update,
// delete). It authenticates with a ServiceAccount token, read from its
// file before each request, since Kubernetes rotates projected tokens.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The in-cluster ServiceAccount files.
const (
	ServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	maxResponse       = 64 << 20
)

// Client calls the API server for one namespace.
type Client struct {
	// Server is the API server's URL (https://10.0.0.1:443).
	Server string
	// Namespace is the namespace every call is in.
	Namespace string
	// HTTPClient sends requests; it trusts the cluster's CA.
	HTTPClient *http.Client
	// TokenFile holds the bearer token, read for each request; Token is
	// used when it is empty.
	TokenFile string
	Token     string
	UserAgent string
}

// Config says how to reach the API server. Empty fields are taken from
// the pod the agent runs in.
type Config struct {
	Server    string
	Namespace string
	TokenFile string
	CAFile    string
	// Insecure skips the server's certificate check. Only tests set it.
	Insecure bool
}

// New makes a client from cfg, filling in what it leaves empty from
// the ServiceAccount mounted in the pod.
func New(cfg Config) (*Client, error) {
	if cfg.Server == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return nil, errors.New("not running in a Kubernetes pod (KUBERNETES_SERVICE_HOST is not set): " +
				"give the API server's URL")
		}
		cfg.Server = "https://" + net.JoinHostPort(host, port)
	}
	if cfg.TokenFile == "" {
		cfg.TokenFile = ServiceAccountDir + "/token"
	}
	if cfg.CAFile == "" && !cfg.Insecure {
		cfg.CAFile = ServiceAccountDir + "/ca.crt"
	}
	if cfg.Namespace == "" {
		raw, err := os.ReadFile(ServiceAccountDir + "/namespace")
		if err != nil {
			return nil, fmt.Errorf("finding the namespace: %w", err)
		}
		cfg.Namespace = strings.TrimSpace(string(raw))
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.Insecure {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // tests against a throwaway cluster only
	} else {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("reading the cluster's CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s holds no certificate", cfg.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	// The API server is reached directly, never through a proxy meant
	// for the access point.
	tr.Proxy = nil
	return &Client{Server: strings.TrimRight(cfg.Server, "/"), Namespace: cfg.Namespace, TokenFile: cfg.TokenFile,
		HTTPClient: &http.Client{Transport: tr, Timeout: time.Minute}}, nil
}

// Error is the API server's refusal.
type Error struct {
	Code    int
	Reason  string
	Message string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("Kubernetes API: %d %s: %s", e.Code, e.Reason, e.Message)
	}
	return fmt.Sprintf("Kubernetes API: %d %s", e.Code, e.Reason)
}

func codeOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

// IsNotFound reports a 404.
func IsNotFound(err error) bool { return codeOf(err) == http.StatusNotFound }

// IsAlreadyExists reports a create of a name already taken.
func IsAlreadyExists(err error) bool {
	return codeOf(err) == http.StatusConflict && reasonOf(err) == "AlreadyExists"
}

// IsConflict reports an update of an object changed since it was read.
func IsConflict(err error) bool {
	return codeOf(err) == http.StatusConflict && reasonOf(err) != "AlreadyExists"
}

func reasonOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ""
}

func (c *Client) token() (string, error) {
	if c.TokenFile == "" {
		return c.Token, nil
	}
	raw, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("reading the ServiceAccount token: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func (c *Client) path(resource, name string, q url.Values) string {
	p := "/api/v1/namespaces/" + url.PathEscape(c.Namespace) + "/" + resource
	if name != "" {
		p += "/" + url.PathEscape(name)
	}
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	return p
}

// do sends a request with body (JSON, or patch of contentType) and
// decodes the answer into out.
func (c *Client) do(ctx context.Context, method, path, contentType string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, rd)
	if err != nil {
		return err
	}
	tok, err := c.token()
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		if contentType == "" {
			contentType = "application/json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	hc := c.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("reading the Kubernetes API's answer: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var st Status
		_ = json.Unmarshal(raw, &st)
		e := &Error{Code: resp.StatusCode, Reason: st.Reason, Message: st.Message}
		if e.Reason == "" {
			e.Reason = http.StatusText(resp.StatusCode)
		}
		return e
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("reading the Kubernetes API's answer: %w", err)
	}
	return nil
}

const mergePatch = "application/merge-patch+json"

// CreatePod creates p in the namespace and returns it as created.
func (c *Client) CreatePod(ctx context.Context, p *Pod) (*Pod, error) {
	p.APIVersion, p.Kind = "v1", "Pod"
	var out Pod
	if err := c.do(ctx, http.MethodPost, c.path("pods", "", nil), "", p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPod reads pod name.
func (c *Client) GetPod(ctx context.Context, name string) (*Pod, error) {
	var out Pod
	if err := c.do(ctx, http.MethodGet, c.path("pods", name, nil), "", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPods lists the pods matching the label selector, every page.
func (c *Client) ListPods(ctx context.Context, selector string) ([]Pod, error) {
	var all []Pod
	cont := ""
	for {
		q := url.Values{"labelSelector": {selector}, "limit": {"500"}}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page PodList
		if err := c.do(ctx, http.MethodGet, c.path("pods", "", q), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if cont = page.Metadata.Continue; cont == "" {
			return all, nil
		}
	}
}

// PatchPod merges patch (a JSON merge patch) into pod name.
func (c *Client) PatchPod(ctx context.Context, name string, patch any) error {
	return c.do(ctx, http.MethodPatch, c.path("pods", name, nil), mergePatch, patch, nil)
}

// DeletePod deletes pod name, giving its containers grace seconds to
// stop (the pod's own setting when negative). A pod already gone is
// not an error.
func (c *Client) DeletePod(ctx context.Context, name string, grace int64) error {
	var q url.Values
	if grace >= 0 {
		q = url.Values{"gracePeriodSeconds": {strconv.FormatInt(grace, 10)}}
	}
	err := c.do(ctx, http.MethodDelete, c.path("pods", name, q), "", nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// CreateSecret creates s in the namespace.
func (c *Client) CreateSecret(ctx context.Context, s *Secret) (*Secret, error) {
	s.APIVersion, s.Kind = "v1", "Secret"
	var out Secret
	if err := c.do(ctx, http.MethodPost, c.path("secrets", "", nil), "", s, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetSecret reads Secret name.
func (c *Client) GetSecret(ctx context.Context, name string) (*Secret, error) {
	var out Secret
	if err := c.do(ctx, http.MethodGet, c.path("secrets", name, nil), "", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSecrets lists the Secrets matching the label selector, every
// page.
func (c *Client) ListSecrets(ctx context.Context, selector string) ([]Secret, error) {
	var all []Secret
	cont := ""
	for {
		q := url.Values{"labelSelector": {selector}, "limit": {"500"}}
		if cont != "" {
			q.Set("continue", cont)
		}
		var page SecretList
		if err := c.do(ctx, http.MethodGet, c.path("secrets", "", q), "", nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if cont = page.Metadata.Continue; cont == "" {
			return all, nil
		}
	}
}

// UpdateSecret replaces s, which must carry the resourceVersion it was
// read at: a Secret changed since is a conflict (IsConflict).
func (c *Client) UpdateSecret(ctx context.Context, s *Secret) (*Secret, error) {
	s.APIVersion, s.Kind = "v1", "Secret"
	var out Secret
	if err := c.do(ctx, http.MethodPut, c.path("secrets", s.Metadata.Name, nil), "", s, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteSecret deletes Secret name. One already gone is not an error.
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	err := c.do(ctx, http.MethodDelete, c.path("secrets", name, nil), "", nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
