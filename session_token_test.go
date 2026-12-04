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
	"testing"

	"github.com/PelicanPlatform/classad/classad"
)

func TestSessionTokenFromReply(t *testing.T) {
	parse := func(s string) *classad.ClassAd {
		ad, err := classad.Parse(s)
		if err != nil {
			t.Fatal(err)
		}
		return ad
	}
	tok, err := sessionTokenFromReply(parse(`[Token = "eyJ.a.b"]`))
	if err != nil || tok != "eyJ.a.b" {
		t.Fatalf("token reply: %q %v", tok, err)
	}
	_, err = sessionTokenFromReply(parse(`[ErrorString = "Token fetch disabled."; ErrorCode = 44]`))
	var refusal *SessionTokenError
	if !errors.As(err, &refusal) || refusal.Code != 44 || refusal.Message != "Token fetch disabled." {
		t.Fatalf("refusal: %v", err)
	}
	// An error without a code still reads as a refusal, and an error
	// wins over a token sent beside it.
	_, err = sessionTokenFromReply(parse(`[ErrorString = "no"; Token = "x"]`))
	if !errors.As(err, &refusal) || refusal.Code != -1 {
		t.Fatalf("refusal without a code: %v", err)
	}
	if _, err := sessionTokenFromReply(parse(`[]`)); err == nil {
		t.Fatal("an empty reply gave a token")
	}
}

func TestFetchSessionTokenNeedsAnAddress(t *testing.T) {
	if _, err := FetchSessionToken(context.Background(), nil, "", SessionTokenRequest{}); err == nil {
		t.Fatal("no address, no error")
	}
}
