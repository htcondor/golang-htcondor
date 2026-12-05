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

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeJWT(iat, exp time.Time, n int) string {
	payload := fmt.Sprintf(`{"sub":"alice@test","iat":%d,"exp":%d,"jti":"%d"}`, iat.Unix(), exp.Unix(), n)
	return "eyJhbGciOiJIUzI1NiJ9." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".sig"
}

// The schedd's token is fetched once, used until four fifths of its
// life are gone, fetched again then, and kept when a refetch fails
// while it is still valid.
func TestScheddTokensRefresh(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	fetches := 0
	var fail error
	s := &ScheddTokens{
		Address: func() (string, error) { return "<127.0.0.1:9618>", nil },
		fetch: func(_ context.Context, addr string) (string, error) {
			if addr != "<127.0.0.1:9618>" {
				t.Fatalf("fetched from %s", addr)
			}
			if fail != nil {
				return "", fail
			}
			fetches++
			return fakeJWT(now, now.Add(time.Hour), fetches), nil
		},
	}
	s.cache.now = func() time.Time { return now }
	ctx := context.Background()
	a, err := s.Token(ctx)
	if err != nil || fetches != 1 {
		t.Fatalf("%q %v %d", a, err, fetches)
	}
	now = now.Add(47 * time.Minute)
	if b, _ := s.Token(ctx); b != a || fetches != 1 {
		t.Fatalf("refetched at 47 minutes of 60")
	}
	now = now.Add(2 * time.Minute) // 49 minutes: inside the last fifth
	fail = errors.New("schedd down")
	if b, err := s.Token(ctx); b != a || err != nil {
		t.Fatalf("a still-valid token was dropped when the refetch failed: %q %v", b, err)
	}
	fail = nil
	b, _ := s.Token(ctx)
	if b == a || fetches != 2 {
		t.Fatalf("not refetched near expiry")
	}
	s.Invalidate(b)
	if c, _ := s.Token(ctx); c == b || fetches != 3 {
		t.Fatal("an invalidated token was reused")
	}
	// Past expiry with the schedd down: an error, not a dead token.
	now = now.Add(2 * time.Hour)
	fail = errors.New("schedd down")
	if _, err := s.Token(ctx); err == nil || !strings.Contains(err.Error(), "schedd down") {
		t.Fatalf("expired token: %v", err)
	}
}

func TestStoredTokens(t *testing.T) {
	for raw, want := range map[string]string{
		"abc.def.ghi\n": "abc.def.ghi",
		`{"access_token": "tok", "expires_at": 1}`: "tok",
	} {
		if got, err := parseStoredToken([]byte(raw)); err != nil || got != want {
			t.Errorf("%q: %q %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", " \n", `{"refresh_token": "x"}`, `{bad`} {
		if _, err := parseStoredToken([]byte(raw)); err == nil {
			t.Errorf("%q gave a token", raw)
		}
	}
	reads := 0
	c := &CreddTokens{read: func(context.Context) ([]byte, error) {
		reads++
		return []byte(`{"access_token":"` + fakeJWT(time.Now(), time.Now().Add(time.Hour), reads) + `"}`), nil
	}}
	a, _ := c.Token(context.Background())
	b, _ := c.Token(context.Background())
	if a != b || reads != 1 {
		t.Fatalf("credd read %d times", reads)
	}
	p := filepath.Join(t.TempDir(), "tok")
	writeFile(t, p, "one\n", 0o600)
	ft := &FileTokens{Path: p}
	if tok, _ := ft.Token(context.Background()); tok != "one" {
		t.Fatalf("file token %q", tok)
	}
	time.Sleep(10 * time.Millisecond)
	writeFile(t, p, "two\n", 0o600)
	if tok, _ := ft.Token(context.Background()); tok != "two" {
		t.Fatalf("a changed file gave %q", tok)
	}
}

type countingTokens struct {
	mu          sync.Mutex
	n           int
	invalidated []string
}

func (c *countingTokens) Token(context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return fmt.Sprintf("tok%d", c.n), nil
}

func (c *countingTokens) Invalidate(tok string) {
	c.mu.Lock()
	c.invalidated = append(c.invalidated, tok)
	c.mu.Unlock()
}

// A refused token is replaced and the request sent once more, body and
// all; a streamed body that cannot be replayed is not.
// The GAHP's client follows no redirect: the request, and its token,
// go only where they were sent.
func TestHTTPClientFollowsNoRedirect(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		elsewhere.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/somewhere", http.StatusFound)
	}))
	defer ts.Close()
	hc := NewHTTPClient(nil, &countingTokens{})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, nil)
	resp, err := hc.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrRedirect) {
		t.Fatalf("redirect: %v, want %v", err, ErrRedirect)
	}
	if n := elsewhere.Load(); n != 0 {
		t.Fatalf("the redirect's target got %d requests", n)
	}
}

func TestBearerTransportRetries401(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Header.Get("Authorization")+" "+string(body))
		mu.Unlock()
		if r.Header.Get("Authorization") == "Bearer tok1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	toks := &countingTokens{}
	hc := &http.Client{Transport: &BearerTransport{Tokens: toks}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, strings.NewReader("payload"))
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(seen) != 2 || seen[1] != "Bearer tok2 payload" || toks.invalidated[0] != "tok1" {
		t.Fatalf("status %d, seen %q, invalidated %q", resp.StatusCode, seen, toks.invalidated)
	}

	// A body that cannot be sent again gets the 401 back.
	toks2 := &countingTokens{}
	hc = &http.Client{Transport: &BearerTransport{Tokens: toks2}}
	req, _ = http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL, io.NopCloser(strings.NewReader("stream")))
	resp, err = hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a streamed body was sent again: %d", resp.StatusCode)
	}
}
