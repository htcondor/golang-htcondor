package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/ory/fosite"
)

// authorizeCodeStore is the part of fosite's AuthorizeCodeStorage both
// OAuth2Storage and IDPStorage implement, plus client creation.
type authorizeCodeStore interface {
	CreateClient(ctx context.Context, client *fosite.DefaultClient) error
	GetClient(ctx context.Context, id string) (fosite.Client, error)
	CreateAuthorizeCodeSession(ctx context.Context, signature string, request fosite.Requester) error
	GetAuthorizeCodeSession(ctx context.Context, signature string, session fosite.Session) (fosite.Requester, error)
	InvalidateAuthorizeCodeSession(ctx context.Context, signature string) error
}

// TestAuthorizeCodeStorageContract checks both authorization code stores
// against fosite's AuthorizeCodeStorage contract: a used code is reported
// as ErrInvalidatedAuthorizeCode with its request, and a code can be marked
// used only once.
func TestAuthorizeCodeStorageContract(t *testing.T) {
	stores := map[string]func(t *testing.T) authorizeCodeStore{
		"oauth2": func(t *testing.T) authorizeCodeStore {
			return NewOAuth2Storage(newTestDB(t, filepath.Join(t.TempDir(), "app.db")))
		},
		"idp": func(t *testing.T) authorizeCodeStore {
			return NewIDPStorage(newTestDB(t, filepath.Join(t.TempDir(), "app.db")))
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := open(t)
			if err := store.CreateClient(ctx, &fosite.DefaultClient{
				ID:            "code-client",
				RedirectURIs:  []string{"http://localhost:8080/callback"},
				GrantTypes:    []string{"authorization_code"},
				ResponseTypes: []string{"code"},
				Scopes:        []string{"openid"},
				Public:        true,
			}); err != nil {
				t.Fatalf("CreateClient: %v", err)
			}
			client, err := store.GetClient(ctx, "code-client")
			if err != nil {
				t.Fatalf("GetClient: %v", err)
			}
			const sig = "code-signature"
			if err := store.CreateAuthorizeCodeSession(ctx, sig, &fosite.Request{
				ID:             "code-request",
				RequestedAt:    time.Now(),
				Client:         client,
				RequestedScope: fosite.Arguments{"openid"},
				GrantedScope:   fosite.Arguments{"openid"},
				Form:           url.Values{},
				Session:        DefaultIDPSession("alice"),
			}); err != nil {
				t.Fatalf("CreateAuthorizeCodeSession: %v", err)
			}

			if _, err := store.GetAuthorizeCodeSession(ctx, sig, DefaultIDPSession("")); err != nil {
				t.Fatalf("GetAuthorizeCodeSession before use: %v", err)
			}
			if err := store.InvalidateAuthorizeCodeSession(ctx, sig); err != nil {
				t.Fatalf("first InvalidateAuthorizeCodeSession: %v", err)
			}
			if err := store.InvalidateAuthorizeCodeSession(ctx, sig); !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
				t.Errorf("second InvalidateAuthorizeCodeSession = %v, want %v", err, fosite.ErrInvalidatedAuthorizeCode)
			}
			req, err := store.GetAuthorizeCodeSession(ctx, sig, DefaultIDPSession(""))
			if !errors.Is(err, fosite.ErrInvalidatedAuthorizeCode) {
				t.Errorf("GetAuthorizeCodeSession after use = %v, want %v", err, fosite.ErrInvalidatedAuthorizeCode)
			}
			if req == nil || req.GetID() != "code-request" {
				t.Errorf("GetAuthorizeCodeSession after use returned request %v, want code-request", req)
			}
			if err := store.InvalidateAuthorizeCodeSession(ctx, "no-such-signature"); !errors.Is(err, fosite.ErrNotFound) {
				t.Errorf("InvalidateAuthorizeCodeSession of an unknown code = %v, want %v", err, fosite.ErrNotFound)
			}
		})
	}
}

// TestUsedAuthorizeCodeRevokesTheGrant: a code presented after it was
// exchanged is refused, and the tokens issued for it are revoked (RFC 6749
// section 4.1.2).
func TestUsedAuthorizeCodeRevokesTheGrant(t *testing.T) {
	f := newReauthFixture(t, Config{})
	code := f.consent(t, "alice", nil, "openid offline_access mcp:read")
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"http://localhost:8080/callback"}}
	status, body := f.token(t, form)
	if status != http.StatusOK {
		t.Fatalf("code exchange: %d %v", status, body)
	}
	access, _ := body["access_token"].(string)
	refresh, _ := body["refresh_token"].(string)

	status, body = f.token(t, form)
	if status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("second exchange of one code = %d %v, want 400 invalid_grant", status, body)
	}
	if tokenActive(f.server, access) {
		t.Error("access token issued for the code is still active")
	}
	if status, _ := f.refresh(t, refresh); status == http.StatusOK {
		t.Error("refresh token issued for the code still works")
	}
}
