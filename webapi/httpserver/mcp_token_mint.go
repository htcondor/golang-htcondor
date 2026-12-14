package httpserver

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/droppriv"
	"golang.org/x/crypto/hkdf"
)

// readSigningKeyAsRoot reads a pool signing key through droppriv, so a
// root-owned mode-0600 key is readable even after this server has
// dropped privileges. droppriv.OpenAsRoot degrades to an ordinary read
// on an unprivileged platform.
func readSigningKeyAsRoot(path string) ([]byte, error) {
	f, err := droppriv.OpenAsRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// nbfClockSkewLeeway backdates the `nbf` (not-before) claim on minted
// IDTOKENs. The schedd rejects a token whose nbf is in its future, and
// we've observed even ~1s of clock skew between this server and the
// schedd cause spurious rejections; backdating by a few seconds
// absorbs that skew without meaningfully widening the token's validity.
const nbfClockSkewLeeway = 10 * time.Second

// generateMCPAccessJWT mints an HTCondor-compatible JWT identical in
// shape to cedar's security.GenerateJWT output, PLUS a backdated `nbf`
// claim (see nbfClockSkewLeeway). We replicate cedar's logic locally
// (rather than calling its GenerateJWT) for one reason: cedar's API
// doesn't let us set nbf / arbitrary claims. When that's fixed
// upstream this function should collapse to a thin wrapper.
//
// The signing path is BYTE-IDENTICAL to cedar's:
//
//  1. Read scrambled key from keyDir/keyID
//  2. XOR-unscramble with 0xdeadbeef
//  3. If keyID == "POOL", duplicate the key bytes (an HTCondor
//     quirk required for HKDF input)
//  4. Derive a 32-byte HMAC key via HKDF(input, "htcondor",
//     "master jwt")
//  5. HS256(header || "." || payload, derived_key)
//
// Any deviation here would produce a token the schedd refuses to
// verify; this function is tested against cedar's reference output
// in TestGenerateMCPAccessJWTMatchesCedarShape.
//
// authzLimits must be non-empty. An IDTOKEN with no scope claim is not
// a token with no authorization: HTCondor reads the absence as "every
// level the subject is allowed". Every caller here means to bound the
// token, and the usual way to arrive at an empty list is a scope set
// whose condor:/* entries all map to nothing, so an empty list is
// refused rather than minted as an unrestricted token.
// errNoAuthorizationLimits is a mint refused because the caller's scopes
// map to no HTCondor authorization. The caller asked for nothing this
// server can grant, so it is a refusal of the request rather than a
// failure of the server.
var errNoAuthorizationLimits = errors.New("no authorization limits")

func generateMCPAccessJWT(
	keyDir, keyID, subject, issuer string,
	issuedAt, expiration int64,
	authzLimits []string,
) (string, error) {
	return generateMCPAccessJWTWithClaims(keyDir, keyID, subject, issuer, issuedAt, expiration, authzLimits, nil)
}

// generateMCPAccessJWTWithClaims is generateMCPAccessJWT with extra payload
// claims -- the "project" claim placementd tokens carry. An extra claim
// never replaces a standard one.
func generateMCPAccessJWTWithClaims(
	keyDir, keyID, subject, issuer string,
	issuedAt, expiration int64,
	authzLimits []string,
	extraClaims map[string]any,
) (string, error) {
	token, _, err := mintPoolJWT(poolJWTRequest{
		keyDir:      keyDir,
		keyID:       keyID,
		subject:     subject,
		issuer:      issuer,
		issuedAt:    issuedAt,
		expiration:  expiration,
		authzLimits: authzLimits,
		extraClaims: extraClaims,
	})
	return token, err
}

// poolJWTRequest is what mintPoolJWT signs.
type poolJWTRequest struct {
	keyDir, keyID   string
	subject, issuer string
	issuedAt        int64
	expiration      int64
	// authzLimits become the scope claim's condor:/<LEVEL> entries.
	authzLimits []string
	// extraScopes are appended to the scope claim after the levels.
	// HTCondor reads only condor:/ entries as levels, so an entry here
	// that starts with condor:/ is refused: it would grant a level that
	// authzLimits does not.
	extraScopes []string
	extraClaims map[string]any
	// unlimited allows no authzLimits: a token carrying every
	// authorization its subject holds. Only the short-lived per-request
	// token a session presents to the schedd is minted so.
	unlimited bool
}

// errNotPoolJWT is a token verifyPoolJWT cannot have signed: wrong
// shape, algorithm or key.
var errNotPoolJWT = errors.New("not a token signed with this pool key")

// poolJWTKey derives the HS256 key HTCondor signs and verifies IDTOKENs
// with, from the scrambled key at keyDir/keyID.
func poolJWTKey(keyDir, keyID string) ([]byte, error) {
	// Read and unscramble the signing key — same on-disk format as
	// HTCondor's passwords.d/ entries. The pool signing keys are
	// root-owned mode 0600, and this server runs with privileges
	// dropped (under condor_master), so read the key through
	// droppriv.OpenAsRoot -- the rule is that credentials are read as
	// root. On an unprivileged platform OpenAsRoot degrades to a normal
	// read, so this stays correct off the execute node too.
	keyPath := filepath.Join(keyDir, keyID)
	scrambled, err := readSigningKeyAsRoot(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read signing key %s: %w", keyPath, err)
	}
	deadbeef := []byte{0xde, 0xad, 0xbe, 0xef}
	signingKey := make([]byte, len(scrambled))
	for i := range scrambled {
		signingKey[i] = scrambled[i] ^ deadbeef[i%len(deadbeef)]
	}

	// POOL key duplication: HTCondor's POOL key derivation requires
	// the input to be doubled before HKDF. See cedar/security for
	// the original implementation.
	hkdfInputKey := signingKey
	if keyID == "POOL" {
		hkdfInputKey = make([]byte, len(signingKey)*2)
		copy(hkdfInputKey, signingKey)
		copy(hkdfInputKey[len(signingKey):], signingKey)
	}

	// Derive the HMAC key the same way cedar's GenerateJWT (and,
	// crucially, the schedd's verifier) does it. Deviating from
	// these constants — info / salt / output length — would
	// produce a signature the schedd rejects.
	const keyStrengthBytes = 32
	jwtKey := make([]byte, keyStrengthBytes)
	hkdfReader := hkdf.New(sha256.New, hkdfInputKey, []byte("htcondor"), []byte("master jwt"))
	if _, err := io.ReadFull(hkdfReader, jwtKey); err != nil {
		return nil, fmt.Errorf("derive JWT key: %w", err)
	}
	return jwtKey, nil
}

// mintPoolJWT signs req and returns the token and its jti.
func mintPoolJWT(req poolJWTRequest) (string, string, error) {
	if len(req.authzLimits) == 0 && !req.unlimited {
		return "", "", fmt.Errorf("refusing to mint an IDTOKEN for %s: %w; "+
			"it would carry every authorization %s holds", req.subject, errNoAuthorizationLimits, req.subject)
	}
	scopes := make([]string, 0, len(req.authzLimits)+len(req.extraScopes))
	for _, limit := range req.authzLimits {
		scopes = append(scopes, "condor:/"+limit)
	}
	for _, extra := range req.extraScopes {
		if strings.HasPrefix(extra, "condor:/") || strings.ContainsAny(extra, " \t\n") || extra == "" {
			return "", "", fmt.Errorf("refusing to mint an IDTOKEN for %s with scope entry %q", req.subject, extra)
		}
		scopes = append(scopes, extra)
	}

	jwtKey, err := poolJWTKey(req.keyDir, req.keyID)
	if err != nil {
		return "", "", err
	}

	// Random jti (16 bytes hex) — same as cedar.
	jtiBytes := make([]byte, 16)
	if _, err := rand.Read(jtiBytes); err != nil {
		return "", "", fmt.Errorf("generate jti: %w", err)
	}
	jti := hex.EncodeToString(jtiBytes)

	// JWT header — alg/typ/kid. Schedd reads kid to find the
	// matching key in its passwords.d/.
	header := map[string]string{
		"alg": "HS256",
		"typ": "JWT",
		"kid": req.keyID,
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		return "", "", fmt.Errorf("marshal header: %w", err)
	}
	headerB64 := base64.RawURLEncoding.EncodeToString(headerJSON)

	// Payload. Standard HTCondor IDTOKEN claims. `nbf` is backdated by
	// nbfClockSkewLeeway so the schedd doesn't reject the token over
	// small clock differences. Key insertion order doesn't matter —
	// JSON objects are unordered — but we use a map literal for clarity.
	payload := map[string]any{
		"sub": req.subject,
		"jti": jti,
		"iat": req.issuedAt,
		"nbf": req.issuedAt - int64(nbfClockSkewLeeway.Seconds()),
		"exp": req.expiration,
	}
	if req.issuer != "" {
		payload["iss"] = req.issuer
	}
	for k, v := range req.extraClaims {
		if _, standard := payload[k]; standard || k == "scope" || k == "iss" {
			continue
		}
		payload[k] = v
	}
	if len(scopes) > 0 {
		payload["scope"] = strings.Join(scopes, " ")
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", "", fmt.Errorf("marshal payload: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadJSON)

	signData := headerB64 + "." + payloadB64
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte(signData))
	signatureB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return signData + "." + signatureB64, jti, nil
}

// verifyPoolJWT checks that token is an HS256 IDTOKEN signed with the
// key at keyDir/keyID and returns its claims. It checks the signature
// only: expiry and the rest are the caller's.
func verifyPoolJWT(keyDir, keyID, token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errNotPoolJWT
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errNotPoolJWT
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerJSON, &header); err != nil || header.Alg != "HS256" || header.Kid != keyID {
		return nil, errNotPoolJWT
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errNotPoolJWT
	}
	jwtKey, err := poolJWTKey(keyDir, keyID)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, jwtKey)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, errNotPoolJWT
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errNotPoolJWT
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadJSON, &claims); err != nil {
		return nil, errNotPoolJWT
	}
	return claims, nil
}
