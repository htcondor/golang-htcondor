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

// A job's credential: an IDTOKEN for the access point that the agent
// keeps in the job's directory while the job is queued or running. The
// job description asks for one (CredentialRequest); the server grants
// it, or refuses the job, when the job is created. The agent obtains
// each token by OAuth2 token exchange (RFC 8693): its own access token
// is the actor, and the job, named by SiteJobTokenType, the subject. No
// refresh token is issued; the agent exchanges again for the next one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// OAuth2 token exchange names (RFC 8693).
const (
	//nolint:gosec // G101: an OAuth grant-type URN, not a credential
	GrantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	//nolint:gosec // G101: an OAuth token-type URN, not a credential
	TokenTypeAccessToken = "urn:ietf:params:oauth:token-type:access_token"
	//nolint:gosec // G101: an OAuth token-type URN, not a credential
	TokenTypeJWT = "urn:ietf:params:oauth:token-type:jwt"
	// SiteJobTokenType is the subject_token_type naming a remote job:
	// the subject_token is CredentialSubject's "<key>.<generation>" of
	// a job on the actor's cluster. It is an identifier, not a secret.
	//nolint:gosec // G101: an OAuth token-type URN, not a credential
	SiteJobTokenType = "urn:htcondor:params:oauth:token-type:site-job"
	// ExchangeSessionParam is the token request parameter carrying the
	// agent's session: only the agent holding the cluster's lease is
	// given a job's credential.
	ExchangeSessionParam = "session_id"
)

// MaxCredentialLevels bounds the levels one credential asks for.
const MaxCredentialLevels = 16

// CredentialRequest asks for a job's credential.
type CredentialRequest struct {
	// Name is the file it is kept in, at the top of the job's
	// directory. It may be an input's name: the agent then writes the
	// credential over that input once it has one.
	Name string `json:"name"`
	// Levels are HTCondor authorization levels, as READ or
	// ADVERTISE_STARTD.
	Levels []string `json:"levels"`
	// Optional creates the job without a credential when the server
	// refuses one; the job keeps whatever its inputs gave it.
	Optional bool `json:"optional,omitempty"`
}

var levelPattern = regexp.MustCompile(`^[A-Z][A-Z_]{0,63}$`)

// Check checks the request against the job's output names, none of
// which it may be.
func (c *CredentialRequest) Check(outputs []string) error {
	if err := ValidJobPath(c.Name); err != nil {
		return fmt.Errorf("credential: %w", err)
	}
	if strings.Contains(c.Name, "/") {
		return fmt.Errorf("credential %q must be at the top of the job's directory", c.Name)
	}
	if slices.Contains(outputs, c.Name) {
		return fmt.Errorf("credential %q is also an output; it is never brought back", c.Name)
	}
	if len(c.Levels) == 0 || len(c.Levels) > MaxCredentialLevels {
		return fmt.Errorf("credential: name 1 to %d authorization levels", MaxCredentialLevels)
	}
	for i, l := range c.Levels {
		if !levelPattern.MatchString(l) {
			return fmt.Errorf("credential level %q is not an HTCondor authorization level in capitals", l)
		}
		if slices.Contains(c.Levels[:i], l) {
			return fmt.Errorf("credential level %s is listed twice", l)
		}
	}
	return nil
}

// CredentialSubject is the subject_token naming generation gen of job
// key.
func CredentialSubject(key string, gen int) string { return key + "." + strconv.Itoa(gen) }

// ParseCredentialSubject splits a subject made by CredentialSubject.
func ParseCredentialSubject(s string) (key string, gen int, ok bool) {
	key, g, found := strings.Cut(s, ".")
	if !found || !ValidJobKey(key) {
		return "", 0, false
	}
	gen, err := strconv.Atoi(g)
	if err != nil || gen < 1 || strconv.Itoa(gen) != g {
		return "", 0, false
	}
	return key, gen, true
}

// JobCredential is a job's credential as the token endpoint grants it.
type JobCredential struct {
	// Token is the IDTOKEN. It is written to the job's credential file
	// and nowhere else.
	Token string
	// Expiry is when it stops working; zero when the server did not
	// say.
	Expiry time.Time
}

// ExchangeJobCredential obtains a credential for generation gen of job
// key, which the server granted one when the job was created. session
// must hold the cluster's lease. A 401 refreshes the agent's token once
// and tries again, as agent calls do.
func (c *Client) ExchangeJobCredential(ctx context.Context, session, key string, gen int) (*JobCredential, error) {
	return c.exchangeForJob(ctx, session, key, gen, TokenTypeJWT)
}

// ExchangeTransferToken obtains a transfer token for generation gen of
// job key (SiteJobTransferTokenType): the credential the job's pod moves
// its own files with. session must hold the cluster's lease.
func (c *Client) ExchangeTransferToken(ctx context.Context, session, key string, gen int) (*JobCredential, error) {
	return c.exchangeForJob(ctx, session, key, gen, SiteJobTransferTokenType)
}

func (c *Client) exchangeForJob(ctx context.Context, session, key string, gen int, requested string) (*JobCredential, error) {
	if c.Tokens == nil {
		return nil, errors.New("the client has no token source")
	}
	md, err := c.Tokens.metadata(ctx)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.Tokens.Token(ctx)
		if err != nil {
			return nil, err
		}
		form := url.Values{}
		form.Set("grant_type", GrantTypeTokenExchange)
		form.Set("client_id", ClientID)
		form.Set("subject_token", CredentialSubject(key, gen))
		form.Set("subject_token_type", SiteJobTokenType)
		form.Set("actor_token", tok)
		form.Set("actor_token_type", TokenTypeAccessToken)
		form.Set("requested_token_type", requested)
		form.Set(ExchangeSessionParam, session)
		var tr tokenResponse
		err = c.postForm(ctx, md.TokenEndpoint, form, &tr)
		if StatusOf(err) == http.StatusUnauthorized && attempt == 0 {
			if _, err := c.Tokens.ForceRefresh(ctx, tok); err != nil {
				return nil, err
			}
			continue
		}
		if StatusOf(err) == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w (%s)", ErrReauthRequired, err.Error())
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(tr.AccessToken) == "" {
			return nil, errors.New("the server's answer carried no token")
		}
		t := tr.token(time.Now())
		return &JobCredential{Token: strings.TrimSpace(t.AccessToken), Expiry: t.Expiry}, nil
	}
}
