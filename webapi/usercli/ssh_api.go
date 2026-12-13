package usercli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// apiClient calls an access point's REST API with a bearer token.
type apiClient struct {
	base  string
	token string
}

// sshCAInfo is GET /api/v1/ssh/ca.
type sshCAInfo struct {
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
	GatewayHost string `json:"gateway_host"`
	GatewayPort int    `json:"gateway_port"`
}

// sshCertInfo is POST /api/v1/ssh/certificate.
type sshCertInfo struct {
	Certificate string    `json:"certificate"`
	Principal   string    `json:"principal"`
	ValidBefore time.Time `json:"valid_before"`
	Serial      string    `json:"serial"`
}

func (c apiClient) do(method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.base, "/")+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := getHTTPClient().Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return apiError(path, resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s: unreadable response: %w", path, err)
	}
	return nil
}

// apiError makes an error of a refusal, with the server's own message
// when it sent one.
func apiError(path string, status int, body []byte) error {
	var e struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	msg := http.StatusText(status)
	if json.Unmarshal(body, &e) == nil && (e.Message != "" || e.Error != "") {
		msg = e.Message
		if msg == "" {
			msg = e.Error
		}
	}
	err := fmt.Errorf("%s: %s (HTTP %d)", path, msg, status)
	if status == http.StatusUnauthorized {
		err = fmt.Errorf("%w; sign in again with 'htcondor-api token fetch'", err)
	}
	return err
}

func (c apiClient) sshCA() (*sshCAInfo, error) {
	var ca sshCAInfo
	if err := c.do(http.MethodGet, "/api/v1/ssh/ca", nil, &ca); err != nil {
		return nil, err
	}
	return &ca, nil
}

func (c apiClient) sshCertificate(publicKey string, lifetime int64) (*sshCertInfo, error) {
	req := struct {
		PublicKey       string `json:"public_key"`
		LifetimeSeconds int64  `json:"lifetime_seconds,omitempty"`
	}{publicKey, lifetime}
	var cert sshCertInfo
	if err := c.do(http.MethodPost, "/api/v1/ssh/certificate", req, &cert); err != nil {
		return nil, err
	}
	return &cert, nil
}
