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

package htcondor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/message"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/tracehook"
)

// SessionTokenRequest says what IDTOKEN to ask a daemon for with
// FetchSessionToken. The zero value asks for what condor_token_fetch
// asks for by default: a token as powerful as the session that asks,
// with the daemon's default lifetime and signing key.
type SessionTokenRequest struct {
	// Authorizations limits the token to these authorization levels
	// (READ, WRITE, ...): condor_token_fetch -authz. The daemon keeps
	// only those the session itself holds.
	Authorizations []string
	// Lifetime is the longest the token should last; the daemon may
	// shorten it (SEC_ISSUED_TOKEN_EXPIRATION). Zero is the daemon's
	// default.
	Lifetime time.Duration
	// Key names the signing key (condor_token_fetch -key); empty is the
	// daemon's default. The daemon refuses keys outside
	// SEC_TOKEN_FETCH_ALLOWED_SIGNING_KEYS.
	Key string
}

// SessionTokenError is a daemon's refusal of a token request: the
// ErrorString and ErrorCode of its reply.
type SessionTokenError struct {
	Code    int
	Message string
}

func (e *SessionTokenError) Error() string {
	return fmt.Sprintf("the daemon refused the token request: %s (code %d)", e.Message, e.Code)
}

// FetchSessionToken asks the daemon at address for an IDTOKEN naming
// the identity this process authenticates as, as condor_token_fetch
// does (DC_GET_SESSION_TOKEN). Against the local schedd that is the
// process's own user, by FS authentication.
//
// cfg sets the security policy and the credentials to authenticate
// with; nil is the process-wide configuration. The exchange is always
// authenticated and encrypted: the reply is a credential.
func FetchSessionToken(ctx context.Context, cfg *config.Config, address string, req SessionTokenRequest) (string, error) {
	if address == "" {
		return "", errors.New("no daemon address to fetch a token from")
	}
	ad := classad.New()
	if len(req.Authorizations) > 0 {
		_ = ad.Set("LimitAuthorization", strings.Join(req.Authorizations, ","))
	}
	if req.Lifetime > 0 {
		_ = ad.Set("TokenLifetime", int64(req.Lifetime/time.Second))
	}
	if req.Key != "" {
		_ = ad.Set("RequestedKey", req.Key)
	}

	secConfig, err := GetSecurityConfigOrDefault(ctx, cfg, commands.DC_GET_SESSION_TOKEN, "CLIENT", address)
	if err != nil {
		return "", fmt.Errorf("failed to create security config: %w", err)
	}
	secConfig.Authentication = "REQUIRED"
	secConfig.Encryption = "REQUIRED"

	cl, err := tracehook.ConnectAndAuthenticate(ctx, address, secConfig)
	if err != nil {
		return "", fmt.Errorf("failed to connect to %s: %w", address, err)
	}
	defer func() { _ = cl.Close() }()
	stream := cl.GetStream()

	msg := message.NewMessageForStream(stream)
	if err := msg.PutClassAd(ctx, ad); err != nil {
		return "", fmt.Errorf("failed to send the token request: %w", err)
	}
	if err := msg.FinishMessage(ctx); err != nil {
		return "", fmt.Errorf("failed to send the token request: %w", err)
	}
	reply, err := message.NewMessageFromStream(stream).GetClassAd(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to read the token reply: %w", err)
	}
	return sessionTokenFromReply(reply)
}

// sessionTokenFromReply reads a DC_GET_SESSION_TOKEN reply: Token, or
// ErrorString and ErrorCode.
func sessionTokenFromReply(reply *classad.ClassAd) (string, error) {
	if msg, ok := reply.EvaluateAttrString("ErrorString"); ok {
		code, _ := reply.EvaluateAttrInt("ErrorCode")
		if code == 0 {
			code = -1
		}
		return "", &SessionTokenError{Code: int(code), Message: msg}
	}
	tok, ok := reply.EvaluateAttrString("Token")
	if !ok || tok == "" {
		return "", errors.New("the daemon's token reply has neither a token nor an error")
	}
	return tok, nil
}
