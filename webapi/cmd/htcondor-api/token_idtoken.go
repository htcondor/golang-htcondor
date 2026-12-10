package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// idTokenSuffix ends the name of the file "token fetch --idtoken"
// writes, beside the access token for the same access point.
const idTokenSuffix = ".idtoken"

// idTokenResponse is POST /api/v1/idtoken's answer.
type idTokenResponse struct {
	Token       string   `json:"token"`
	TrustDomain string   `json:"trust_domain"`
	Subject     string   `json:"subject"`
	Scopes      []string `json:"scopes"`
	ExpiresAt   string   `json:"expires_at"`
}

// getIDTokenPath is where the IDTOKEN for trustDomain is written.
func getIDTokenPath(trustDomain string) (string, error) {
	path, err := getAccessTokenPath(trustDomain)
	if err != nil {
		return "", err
	}
	return path + idTokenSuffix, nil
}

// validIDToken reports the stored IDTOKEN's path when it is good for
// at least five more minutes.
func validIDToken(trustDomain string, now time.Time) (string, bool) {
	path, err := getIDTokenPath(trustDomain)
	if err != nil {
		return "", false
	}
	//nolint:gosec // G304: the path is built from the user's token directory
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var claims jwt.RegisteredClaims
	if _, _, err := jwt.NewParser().ParseUnverified(strings.TrimSpace(string(raw)), &claims); err != nil {
		return "", false
	}
	if claims.ExpiresAt == nil || !claims.ExpiresAt.After(now.Add(5*time.Minute)) {
		return "", false
	}
	return path, true
}

// fetchIDToken exchanges an access token for an IDTOKEN at the issuer.
// A zero lifetime leaves it to the server.
func fetchIDToken(ctx context.Context, client *http.Client, issuer, accessToken string, lifetime time.Duration) (*idTokenResponse, error) {
	body := []byte("{}")
	if lifetime > 0 {
		var err error
		body, err = json.Marshal(map[string]int64{"lifetime": int64(lifetime / time.Second)})
		if err != nil {
			return nil, err
		}
	}
	endpoint := strings.TrimSuffix(issuer, "/") + "/api/v1/idtoken"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking %s for an IDTOKEN: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("reading the IDTOKEN response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Message != "" {
			return nil, fmt.Errorf("the access point refused an IDTOKEN (%d): %s", resp.StatusCode, e.Message)
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, errors.New("this access point does not offer IDTOKENs (no /api/v1/idtoken); it may run an older version")
		}
		return nil, fmt.Errorf("the access point refused an IDTOKEN: %s", resp.Status)
	}
	var out idTokenResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parsing the IDTOKEN response: %w", err)
	}
	if out.Token == "" {
		return nil, errors.New("the IDTOKEN response carries no token")
	}
	return &out, nil
}

// saveIDToken writes token to path, mode 0600, replacing what was there
// in one step so HTCondor never reads half a file.
func saveIDToken(path, token string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// fetchAndSaveIDToken is the --idtoken step of "token fetch".
func fetchAndSaveIDToken(config *TokenFetchConfig, accessToken string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := fetchIDToken(ctx, getHTTPClient(), config.IssuerURL, accessToken, config.IDTokenLifetime)
	if err != nil {
		return err
	}
	path, err := getIDTokenPath(config.TrustDomain)
	if err != nil {
		return err
	}
	if err := saveIDToken(path, got.Token); err != nil {
		return fmt.Errorf("saving the IDTOKEN: %w", err)
	}
	fmt.Printf("IDTOKEN saved to: %s\n", path)
	fmt.Printf("  %s at %s, %s, until %s\n",
		got.Subject, got.TrustDomain, strings.Join(got.Scopes, ", "), got.ExpiresAt)
	return nil
}
