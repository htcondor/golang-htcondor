package connectors

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// TokenFormat is how a provider's token endpoint shapes its answers.
type TokenFormat string

const (
	// TokenFormatOAuth2 is RFC 6749: access_token, refresh_token and
	// expires_in at the top level of the response. The zero value.
	TokenFormatOAuth2 TokenFormat = ""
	// TokenFormatTapis is the Tapis v3 Authenticator's envelope:
	//
	//	{"result": {"access_token":  {"access_token": "...", "expires_in": N, ...},
	//	            "refresh_token": {"refresh_token": "...", "expires_in": N, ...}},
	//	 "status": "success", "message": "..."}
	//
	// and, on failure, {"status": "error", "message": "...", "result": null}
	// with no RFC 6749 error code.
	TokenFormatTapis TokenFormat = "tapis"
)

// Valid reports whether f is a format this server implements.
func (f TokenFormat) Valid() bool {
	return f == TokenFormatOAuth2 || f == TokenFormatTapis
}

// ParseTokenFormat reads a TOKEN_FORMAT setting. "oauth2" and "" are
// the same thing.
func ParseTokenFormat(raw string) (TokenFormat, error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", "oauth2", "rfc6749":
		return TokenFormatOAuth2, nil
	case string(TokenFormatTapis):
		return TokenFormatTapis, nil
	default:
		return "", fmt.Errorf("token format %q is not oauth2 or tapis", raw)
	}
}

// transport returns the RoundTripper token requests for this definition
// go through: base itself for an RFC 6749 provider, or base wrapped in
// the adapter that rewrites the provider's answers into RFC 6749.
//
// An adapter at the transport rather than a second exchange
// implementation, so the flow -- state, binding, the refresh-token
// insistence, classifyTokenError -- stays one piece of code that every
// provider goes through.
func (d Definition) transport(base http.RoundTripper) http.RoundTripper {
	if d.TokenFormat != TokenFormatTapis {
		return base
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &tapisTokenTransport{base: base, tokenURL: d.TokenURL}
}

// tapisTokenTransport rewrites the Tapis Authenticator's token responses
// into RFC 6749's, for requests to tokenURL only.
type tapisTokenTransport struct {
	base     http.RoundTripper
	tokenURL string
}

// maxTokenResponse bounds what is read from a token endpoint. A token
// response is a few kilobytes; anything near this is not one.
const maxTokenResponse = 1 << 20

func (t *tapisTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || !sameEndpoint(req.URL.String(), t.tokenURL) {
		return resp, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	_ = resp.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("reading the token response: %w", err)
	}
	body, status := rewriteTapisToken(raw, resp.StatusCode)
	resp.StatusCode = status
	resp.Status = strconv.Itoa(status) + " " + http.StatusText(status)
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header = resp.Header.Clone()
	resp.Header.Set("Content-Type", "application/json")
	resp.Header.Del("Content-Length")
	return resp, nil
}

// sameEndpoint compares two URLs without their query strings.
func sameEndpoint(a, b string) bool {
	a, _, _ = strings.Cut(a, "?")
	b, _, _ = strings.Cut(b, "?")
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

type tapisEnvelope struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Result  *struct {
		AccessToken *struct {
			AccessToken string `json:"access_token"`
			ExpiresIn   int64  `json:"expires_in"`
		} `json:"access_token"`
		RefreshToken *struct {
			RefreshToken string `json:"refresh_token"`
			ExpiresIn    int64  `json:"expires_in"`
		} `json:"refresh_token"`
	} `json:"result"`
}

// rewriteTapisToken turns one Tapis token response into RFC 6749's.
//
// Success becomes the flat form x/oauth2 reads. A failure becomes an
// RFC 6749 error object, because classifyTokenError reads only that:
//
//   - 400, 401 and 403 become invalid_grant. Tapis names no error codes,
//     and its refusals of a bad code, a bad refresh token and a client
//     that no longer matches all arrive as one of these with a message.
//     Each means the grant will not work again, which is what
//     invalid_grant says.
//   - Anything else (429, 5xx) keeps its status and carries no code, so
//     it stays a transient failure rather than a revocation.
//
// A body that is not the envelope at all (a proxy's HTML error page) is
// passed through as it came, status and all.
func rewriteTapisToken(raw []byte, status int) ([]byte, int) {
	var env tapisEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return raw, status
	}
	if status >= 200 && status < 300 {
		if env.Result == nil || env.Result.AccessToken == nil || env.Result.AccessToken.AccessToken == "" {
			out, _ := json.Marshal(map[string]string{
				"error":             "server_error",
				"error_description": "the Tapis token response carried no access token",
			})
			return out, http.StatusBadGateway
		}
		flat := map[string]any{
			"access_token": env.Result.AccessToken.AccessToken,
			"token_type":   "Bearer",
		}
		if env.Result.AccessToken.ExpiresIn > 0 {
			flat["expires_in"] = env.Result.AccessToken.ExpiresIn
		}
		if rt := env.Result.RefreshToken; rt != nil && rt.RefreshToken != "" {
			flat["refresh_token"] = rt.RefreshToken
		}
		out, _ := json.Marshal(flat)
		return out, http.StatusOK
	}
	desc := env.Message
	if desc == "" {
		desc = http.StatusText(status)
	}
	obj := map[string]string{"error_description": desc}
	switch status {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		obj["error"] = "invalid_grant"
	}
	out, _ := json.Marshal(obj)
	return out, status
}

// providerSubject reads who the provider says the token belongs to,
// for display. Unverified: it is a label for the person who connected,
// never an identity this server acts on.
func (d Definition) providerSubject(accessToken string) string {
	if d.TokenFormat != TokenFormatTapis {
		return ""
	}
	parts := strings.Split(accessToken, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Username string `json:"tapis/username"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return claims.Username
}
