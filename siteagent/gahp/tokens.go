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

// The GAHP's credential for the server: an IDTOKEN the local schedd
// issues to the job owner (as condor_token_fetch gets one), or, where
// the schedd issues none, a token the credd keeps for the owner.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
)

// TokenSource supplies the bearer token for the server.
type TokenSource interface {
	// Token returns a current token.
	Token(ctx context.Context) (string, error)
	// Invalidate marks tok refused, so the next Token gets another.
	Invalidate(tok string)
}

// jwtTimes reads a JWT's iat and exp claims, unverified: only to know
// when to fetch the next one.
func jwtTimes(tok string) (iat, exp time.Time) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return
	}
	var claims struct {
		Iat float64 `json:"iat"`
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return
	}
	if claims.Iat > 0 {
		iat = time.Unix(int64(claims.Iat), 0)
	}
	if claims.Exp > 0 {
		exp = time.Unix(int64(claims.Exp), 0)
	}
	return
}

// cachedToken keeps one token until it nears its end.
type cachedToken struct {
	mu        sync.Mutex
	tok       string
	exp       time.Time // zero: none stated
	refreshAt time.Time
	now       func() time.Time
}

func (c *cachedToken) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// get returns the cached token when it is fresh; otherwise it calls
// fetch, keeping the old token if fetch fails and it is still valid.
func (c *cachedToken) get(ctx context.Context, fetch func(context.Context) (string, error)) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if c.tok != "" && now.Before(c.refreshAt) {
		return c.tok, nil
	}
	tok, err := fetch(ctx)
	if err != nil {
		if c.tok != "" && (c.exp.IsZero() || now.Before(c.exp)) {
			return c.tok, nil
		}
		return "", err
	}
	iat, exp := jwtTimes(tok)
	c.tok, c.exp = tok, exp
	switch {
	case exp.IsZero():
		c.refreshAt = now.Add(30 * time.Minute)
	default:
		if iat.IsZero() || iat.After(now) {
			iat = now
		}
		// Fetch again once four fifths of its life is gone, and at
		// least a minute before it ends.
		life := exp.Sub(iat)
		c.refreshAt = exp.Add(-max(life/5, time.Minute))
	}
	return tok, nil
}

func (c *cachedToken) invalidate(tok string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tok == tok {
		c.tok, c.refreshAt = "", time.Time{}
	}
}

// ScheddTokens fetches IDTOKENs from the local schedd, authenticating
// as the process's user, and fetches the next before each expires.
type ScheddTokens struct {
	// Config locates the schedd and sets the security policy.
	Config *config.Config
	// Address resolves the schedd's address; nil reads
	// SCHEDD_ADDRESS_FILE, then SCHEDD_HOST, from Config.
	Address func() (string, error)
	// Request is what token to ask for.
	Request htcondor.SessionTokenRequest

	cache cachedToken
	// fetch replaces FetchSessionToken in tests.
	fetch func(ctx context.Context, addr string) (string, error)
}

// Token returns a current IDTOKEN.
func (s *ScheddTokens) Token(ctx context.Context) (string, error) {
	return s.cache.get(ctx, func(ctx context.Context) (string, error) {
		resolve := s.Address
		if resolve == nil {
			if s.Config == nil {
				return "", errors.New("no HTCondor configuration to find the schedd with")
			}
			r, _, err := htcondor.LocalDaemonAddress(s.Config, "SCHEDD")
			if err != nil {
				return "", fmt.Errorf("finding the local schedd: %w", err)
			}
			resolve = r
		}
		addr, err := resolve()
		if err != nil {
			return "", fmt.Errorf("finding the local schedd: %w", err)
		}
		fetch := s.fetch
		if fetch == nil {
			fetch = func(ctx context.Context, addr string) (string, error) {
				return htcondor.FetchSessionToken(ctx, s.Config, addr, s.Request)
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		tok, err := fetch(ctx, addr)
		if err != nil {
			return "", fmt.Errorf("fetching an IDTOKEN from the schedd at %s: %w", addr, err)
		}
		return tok, nil
	})
}

// Invalidate drops a token the server refused.
func (s *ScheddTokens) Invalidate(tok string) { s.cache.invalidate(tok) }

// DefaultCreddService is the credd service name the GAHP's token is
// read from when none is configured.
const DefaultCreddService = "siteagent"

// CreddTokens reads the token from the job owner's credd entry with
// CREDD_GET_TOKEN: a bare token, or a credmon .use document
// ({"access_token": ..., "expires_at": ...}) that another party keeps
// fresh. It is read again as it nears its end.
type CreddTokens struct {
	Config  *config.Config
	Service string
	Handle  string

	cache cachedToken
	// read replaces the credd in tests.
	read func(ctx context.Context) ([]byte, error)
}

func (s *CreddTokens) service() string {
	if s.Service == "" {
		return DefaultCreddService
	}
	return s.Service
}

// Token returns the stored token.
func (s *CreddTokens) Token(ctx context.Context) (string, error) {
	return s.cache.get(ctx, func(ctx context.Context) (string, error) {
		read := s.read
		if read == nil {
			read = s.readCredd
		}
		raw, err := read(ctx)
		if err != nil {
			return "", err
		}
		return parseStoredToken(raw)
	})
}

func (s *CreddTokens) readCredd(ctx context.Context) ([]byte, error) {
	if s.Config == nil {
		return nil, errors.New("no HTCondor configuration to find the credd with")
	}
	resolve, _, err := htcondor.LocalDaemonAddress(s.Config, "CREDD")
	if err != nil {
		return nil, fmt.Errorf("finding the credd: %w", err)
	}
	addr, err := resolve()
	if err != nil {
		return nil, fmt.Errorf("finding the credd: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := htcondor.NewCedarCredd(addr).WithConfig(s.Config).
		GetCredential(ctx, htcondor.CredTypeOAuth, s.service(), s.Handle, "")
	if errors.Is(err, htcondor.ErrCredentialNotFound) {
		return nil, fmt.Errorf("the credd holds no %q credential for you", s.service())
	}
	if err != nil {
		return nil, fmt.Errorf("reading the %q credential from the credd: %w", s.service(), err)
	}
	return raw, nil
}

// Invalidate drops a token the server refused.
func (s *CreddTokens) Invalidate(tok string) { s.cache.invalidate(tok) }

// parseStoredToken reads a credmon .use document or a bare token.
func parseStoredToken(raw []byte) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '{' {
		var doc struct {
			AccessToken string `json:"access_token"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("the stored credential is not a token document: %w", err)
		}
		if doc.AccessToken == "" {
			return "", errors.New("the stored credential has no access_token")
		}
		return strings.TrimSpace(doc.AccessToken), nil
	}
	if len(raw) == 0 {
		return "", errors.New("the stored credential is empty")
	}
	return string(raw), nil
}

// FileTokens reads the token from a file, again whenever the file
// changes.
type FileTokens struct {
	Path string

	mu    sync.Mutex
	tok   string
	mtime time.Time
}

// Token returns the file's token.
func (s *FileTokens) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fi, err := os.Stat(s.Path)
	if err != nil {
		return "", err
	}
	if s.tok != "" && fi.ModTime().Equal(s.mtime) {
		return s.tok, nil
	}
	raw, err := os.ReadFile(s.Path)
	if err != nil {
		return "", err
	}
	tok, err := parseStoredToken(raw)
	if err != nil {
		return "", fmt.Errorf("%s: %w", s.Path, err)
	}
	s.tok, s.mtime = tok, fi.ModTime()
	return tok, nil
}

// Invalidate forgets the token, so the file is read again.
func (s *FileTokens) Invalidate(string) {
	s.mu.Lock()
	s.tok = ""
	s.mu.Unlock()
}

// ErrRedirect is a server's redirect, which the GAHP does not follow:
// the server's API never answers with one.
var ErrRedirect = errors.New("the server answered with a redirect, which the site GAHP does not follow")

// NewHTTPClient is the GAHP's client for the server: Tokens' token on
// each request, through base, and no redirect followed.
func NewHTTPClient(base http.RoundTripper, tokens TokenSource) *http.Client {
	return &http.Client{
		Transport:     &BearerTransport{Base: base, Tokens: tokens},
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrRedirect },
	}
}

// BearerTransport adds Tokens' token to each request, and on a 401
// gets another and sends the request once more when it can. Use it
// through NewHTTPClient: it adds the token to whatever request it is
// given, wherever that goes.
type BearerTransport struct {
	Base   http.RoundTripper
	Tokens TokenSource
}

// RoundTrip implements http.RoundTripper.
func (t *BearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	getBody := req.GetBody
	if getBody == nil && (req.Body == nil || req.Body == http.NoBody) {
		getBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	}
	for attempt := 0; ; attempt++ {
		tok, err := t.Tokens.Token(req.Context())
		if err != nil {
			if req.Body != nil {
				_ = req.Body.Close()
			}
			return nil, fmt.Errorf("getting a credential for the API server: %w", err)
		}
		r := req.Clone(req.Context())
		if attempt > 0 {
			body, err := getBody()
			if err != nil {
				return nil, err
			}
			r.Body = body
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		resp, err := base.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusUnauthorized || attempt > 0 || getBody == nil {
			return resp, err
		}
		t.Tokens.Invalidate(tok)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}
}
