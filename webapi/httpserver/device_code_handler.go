package httpserver

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ory/fosite"

	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/sshgateway"
)

// Device flow error codes (RFC 8628)
var (
	ErrAuthorizationPending = &fosite.RFC6749Error{
		ErrorField:       "authorization_pending",
		DescriptionField: "The authorization request is still pending",
		CodeField:        http.StatusBadRequest,
	}
	ErrSlowDown = &fosite.RFC6749Error{
		ErrorField:       "slow_down",
		DescriptionField: "Client is polling too frequently",
		CodeField:        http.StatusBadRequest,
	}
	ErrExpiredToken = &fosite.RFC6749Error{
		ErrorField:       "expired_token",
		DescriptionField: "The device code has expired",
		CodeField:        http.StatusBadRequest,
	}
)

// defaultDeviceCodePollInterval is the polling interval handed to
// clients; deviceCodePollInterval in setup_seams.go holds it.
const defaultDeviceCodePollInterval = 5 * time.Second

// deviceCodeMinPollGap is the gap between polls that is enforced: the
// interval less a fifth (a second, at the 5s interval), so a client
// that waits exactly the interval is not refused over network jitter.
func deviceCodeMinPollGap() time.Duration {
	return deviceCodeMinPollGapFor(deviceCodePollInterval)
}

func deviceCodeMinPollGapFor(interval time.Duration) time.Duration {
	return interval - interval/5
}

// DeviceCodeHandler implements the OAuth 2.0 Device Authorization Grant (RFC 8628)
type DeviceCodeHandler struct {
	storage        *OAuth2Storage
	config         *fosite.Config
	deviceCodeLen  int
	userCodeLen    int
	userCodeFormat string // "numeric" or "alphanumeric"
	now            func() time.Time
	// verifyPath is the path of the verification page on the issuer,
	// as the server advertises it (Handler.deviceVerifyPath).
	verifyPath string
}

// NewDeviceCodeHandler creates a new device code handler
func NewDeviceCodeHandler(storage *OAuth2Storage, config *fosite.Config) *DeviceCodeHandler {
	return &DeviceCodeHandler{
		storage:        storage,
		config:         config,
		deviceCodeLen:  32, // Length for device code
		userCodeLen:    8,  // Length for user code
		userCodeFormat: "alphanumeric",
		now:            time.Now,
		verifyPath:     mcpDeviceVerifyPath,
	}
}

// HandleDeviceAuthorizationRequest handles the device authorization endpoint.
//
// sshSession, when not empty, is the interactive session the caller is
// trying to reach over SSH. It is stored on the request form so the
// verification page can read it back and show that workspace rather
// than a generic consent form; see sshSessionFromRequester.
func (h *DeviceCodeHandler) HandleDeviceAuthorizationRequest(ctx context.Context, client fosite.Client, scopes []string, sshSession string) (*DeviceAuthorizationResponse, error) {
	var form url.Values
	// Only this one field, never the caller's whole HTTP form. The
	// form is persisted verbatim in the device code row, so passing
	// everything through would turn an endpoint that authenticates no
	// client into a place anybody can write arbitrary key/value pairs
	// to this server's database.
	if sshSession != "" {
		form = url.Values{sshgateway.SessionFormField: []string{sshSession}}
	}
	return h.handleDeviceAuthorization(ctx, client, scopes, form)
}

// HandleSiteAgentAuthorizationRequest is HandleDeviceAuthorizationRequest
// for a site agent: the code carries the agent's report, already
// validated and re-encoded by the caller, for the approval screen.
func (h *DeviceCodeHandler) HandleSiteAgentAuthorizationRequest(ctx context.Context, client fosite.Client, scopes []string, report string) (*DeviceAuthorizationResponse, error) {
	return h.handleDeviceAuthorization(ctx, client, scopes, url.Values{siteagent.ReportFormField: []string{report}})
}

func (h *DeviceCodeHandler) handleDeviceAuthorization(ctx context.Context, client fosite.Client, scopes []string, form url.Values) (*DeviceAuthorizationResponse, error) {
	// Validate client
	if client == nil {
		return nil, fosite.ErrInvalidClient
	}

	// Generate device code
	deviceCode, err := h.generateDeviceCode()
	if err != nil {
		return nil, fosite.ErrServerError.WithWrap(err).WithDebug("Failed to generate device code")
	}

	// Generate user code
	userCode, err := h.generateUserCode()
	if err != nil {
		return nil, fosite.ErrServerError.WithWrap(err).WithDebug("Failed to generate user code")
	}

	// Create request
	request := fosite.NewRequest()
	request.RequestedAt = time.Now()
	request.Client = client
	request.RequestedScope = scopes
	request.GrantedScope = scopes // Initially grant requested scopes

	if form != nil {
		request.Form = form
	}

	// Calculate expiration
	expiresIn := 10 * time.Minute // Default 10 minutes for device codes
	expiresAt := time.Now().Add(expiresIn)

	// Store device code session
	if err := h.storage.CreateDeviceCodeSession(ctx, deviceCode, userCode, request, expiresAt); err != nil {
		return nil, fosite.ErrServerError.WithWrap(err).WithDebug("Failed to store device code")
	}

	// The path follows what this server actually serves; see
	// Handler.deviceVerifyPath.
	verificationURI := h.config.AccessTokenIssuer + h.verifyPath

	return &DeviceAuthorizationResponse{
		DeviceCode:              deviceCode,
		UserCode:                userCode,
		VerificationURI:         verificationURI,
		VerificationURIComplete: fmt.Sprintf("%s?user_code=%s", verificationURI, userCode),
		ExpiresIn:               int(expiresIn.Seconds()),
		Interval:                int(deviceCodePollInterval.Seconds()),
	}, nil
}

// DeviceCodeClientMismatchError reports a device code presented at the
// token endpoint by a client other than the one it was issued to.
type DeviceCodeClientMismatchError struct {
	// IssuedTo is the client_id the device code was issued to.
	IssuedTo string
	// PresentedBy is the client_id that presented it.
	PresentedBy string
}

func (e *DeviceCodeClientMismatchError) Error() string {
	return fmt.Sprintf("device code was issued to client %q, presented by %q", e.IssuedTo, e.PresentedBy)
}

// HandleDeviceAccessRequest handles token requests with device_code grant type.
//
// Deprecated: use HandleDeviceAccessRequestForClient, which refuses a
// device code presented by a client other than the one it was issued
// to. This method performs no such check, and both of its writes --
// the poll timestamp and, on success, the 'used' status -- land before
// a caller that checks afterwards can refuse anything. A caller that
// keeps using it must do the binding itself BEFORE the call, since by
// the time this returns the code has already been spent.
func (h *DeviceCodeHandler) HandleDeviceAccessRequest(ctx context.Context, deviceCode string, session fosite.Session) (fosite.Requester, error) {
	return h.handleDeviceAccessRequest(ctx, deviceCode, "", session)
}

// HandleDeviceAccessRequestForClient handles a device_code grant presented
// by presentedClientID, refusing the code unless it was issued to that
// client.
//
// The binding is checked before anything is written. A device code is a
// bearer secret, so a party that holds one can present it under any
// client_id it likes; the refusal that answers such a poll has to leave
// the code exactly as it found it, or the refusal is itself the damage.
// Both writes on this path are destructive to the rightful client:
// MarkDeviceCodePolled holds it at slow_down, and
// InvalidateDeviceCodeSession spends the grant outright -- after which
// the user_code cannot be re-approved either, since
// ApproveDeviceCodeSession matches only a pending row, so the person at
// the browser has to start over.
//
// An empty presentedClientID skips the check, which is the deprecated
// HandleDeviceAccessRequest's behaviour; new callers pass the client_id
// RFC 8628 3.4 already requires them to collect.
func (h *DeviceCodeHandler) HandleDeviceAccessRequestForClient(ctx context.Context, deviceCode, presentedClientID string, session fosite.Session) (fosite.Requester, error) {
	return h.handleDeviceAccessRequest(ctx, deviceCode, presentedClientID, session)
}

func (h *DeviceCodeHandler) handleDeviceAccessRequest(ctx context.Context, deviceCode, presentedClientID string, session fosite.Session) (fosite.Requester, error) {
	// Bind before writing. An unknown code is not refused here: it has
	// no issuing client to compare against, and the lookup below is
	// what answers for it.
	if presentedClientID != "" {
		issuedTo, found, err := h.storage.deviceCodeClientID(ctx, deviceCode)
		if err != nil {
			return nil, fosite.ErrServerError.WithWrap(err).WithDebug("Failed to read the device code's client")
		}
		if found && issuedTo != presentedClientID {
			return nil, &DeviceCodeClientMismatchError{IssuedTo: issuedTo, PresentedBy: presentedClientID}
		}
	}

	// RFC 8628 section 3.5: a client polling faster than its interval
	// is told to slow down, whatever state the code is in, and that
	// poll does not count as one.
	paced, err := h.storage.MarkDeviceCodePolled(ctx, deviceCode, h.now(), deviceCodeMinPollGap())
	if err != nil {
		return nil, fosite.ErrServerError.WithWrap(err).WithDebug("Failed to record device code poll")
	}
	if !paced {
		return nil, ErrSlowDown
	}

	// Get device code session
	request, err := h.storage.GetDeviceCodeSession(ctx, deviceCode, session)
	if err != nil {
		// Map storage errors to appropriate OAuth errors
		if errors.Is(err, fosite.ErrNotFound) {
			return nil, fosite.ErrInvalidGrant.WithDebug("Device code not found")
		}
		if errors.Is(err, ErrAuthorizationPending) {
			return nil, err // Return as-is for proper error response
		}
		if errors.Is(err, fosite.ErrAccessDenied) {
			return nil, err // Return as-is for proper error response
		}
		if errors.Is(err, ErrExpiredToken) {
			// As-is, like the two branches above: the caller turns it into
			// RFC 8628's expired_token, which tells the client to start a
			// new device authorization rather than to stop.
			return nil, err
		}
		return nil, err
	}

	// Re-check the binding against the session that was actually
	// loaded, not just the client column read above, so the write below
	// is ordered after a check on the authoritative value.
	if presentedClientID != "" {
		issued := request.GetClient()
		if issued == nil || issued.GetID() != presentedClientID {
			issuedID := ""
			if issued != nil {
				issuedID = issued.GetID()
			}
			return nil, &DeviceCodeClientMismatchError{IssuedTo: issuedID, PresentedBy: presentedClientID}
		}
	}

	// Invalidate the device code after successful use
	_ = h.storage.InvalidateDeviceCodeSession(ctx, deviceCode)
	// Note: Errors during invalidation are intentionally ignored as the token was already granted

	return request, nil
}

// generateDeviceCode generates a cryptographically secure random device code
func (h *DeviceCodeHandler) generateDeviceCode() (string, error) {
	b := make([]byte, h.deviceCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(b), nil
}

// generateUserCode generates a user-friendly code for device authorization
func (h *DeviceCodeHandler) generateUserCode() (string, error) {
	if h.userCodeFormat == "numeric" {
		return h.generateNumericCode()
	}
	return h.generateAlphanumericCode()
}

// generateNumericCode generates a numeric user code (e.g., "12345678")
func (h *DeviceCodeHandler) generateNumericCode() (string, error) {
	// Generate a random number
	maxVal := new(big.Int)
	maxVal.Exp(big.NewInt(10), big.NewInt(int64(h.userCodeLen)), nil)
	n, err := rand.Int(rand.Reader, maxVal)
	if err != nil {
		return "", err
	}
	// Format with leading zeros
	format := fmt.Sprintf("%%0%dd", h.userCodeLen)
	return fmt.Sprintf(format, n), nil
}

// generateAlphanumericCode generates an alphanumeric user code (e.g., "ABCD-EFGH")
// Uses a character set that avoids ambiguous characters (0/O, 1/I/l)
func (h *DeviceCodeHandler) generateAlphanumericCode() (string, error) {
	const charset = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // Exclude ambiguous chars
	const groupSize = 4
	const separator = "-"

	var code strings.Builder
	for i := 0; i < h.userCodeLen; i++ {
		if i > 0 && i%groupSize == 0 {
			code.WriteString(separator)
		}
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			return "", err
		}
		code.WriteByte(charset[n.Int64()])
	}
	return code.String(), nil
}

// DeviceAuthorizationResponse represents the response from device authorization endpoint
type DeviceAuthorizationResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval,omitempty"`
}
