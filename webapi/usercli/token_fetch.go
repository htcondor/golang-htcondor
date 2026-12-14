package usercli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/htcondor/golang-htcondor/config"
)

// TokenInfo is what the token store holds for one trust domain. The access
// token is carried in memory only: it is written to the HTCondor token
// directory, not to the store.
type TokenInfo struct {
	TrustDomain  string    `json:"trust_domain"`
	ClientID     string    `json:"client_id"`
	ClientSecret string    `json:"client_secret"`
	AccessToken  string    `json:"-"`
	RefreshToken string    `json:"refresh_token"`
	TokenType    string    `json:"token_type"`
	ExpiresAt    time.Time `json:"expires_at"`
	Scopes       []string  `json:"scopes"`
	IssuerURL    string    `json:"issuer_url"`
}

// TokenFetchConfig holds configuration for fetching tokens
type TokenFetchConfig struct {
	IssuerURL    string
	TrustDomain  string
	Scopes       []string
	ClientID     string
	ClientSecret string
	// IDToken asks for the access token as an HTCondor IDTOKEN.
	IDToken bool
	// Project asks for the IDTOKEN to name this project.
	Project string
}

// printTokenFetchHelp prints comprehensive help for the token fetch command
func printTokenFetchHelp() {
	helpText := `USAGE:
    htcondor-api token fetch <issuer-url> [OPTIONS]

DESCRIPTION:
    Fetch an OAuth2 access token using the device code flow (RFC 8628).
    This command initiates a device authorization flow where you'll receive
    a verification URL to authenticate in your browser. After successful
    authentication, the token is stored locally for future use.

    Run it again whenever you need a token. If the access token on disk is
    good for at least five more minutes it stops there; if it has expired
    but the refresh token has not, it refreshes without a browser. Nothing
    refreshes tokens in the background.

ARGUMENTS:
    <issuer-url>    OAuth2 issuer URL (e.g., https://localhost:8080)

OPTIONS:
    --trust-domain DOMAIN
                    Trust domain for the token. If not specified, defaults
                    to the host (and port) of the issuer URL.

    --scopes SCOPES
                    Comma-separated list of OAuth2 scopes to request,
                    replacing the defaults. A bare HTCondor authorization
                    level such as READ becomes condor:/READ.

                    Default scopes:
                      - openid (OpenID Connect identity)
                      - offline_access (refresh without signing in again)
                      - mcp:read (MCP read access)
                      - mcp:write (MCP write access)
                      - condor:/READ (HTCondor read access)
                      - condor:/WRITE (HTCondor write access)

    --idtoken       Ask for the access token as an HTCondor IDTOKEN, which
                    condor_q, condor_submit and the other HTCondor tools
                    can use. It expires with the access token; run this
                    command again to refresh it. Adds htcondor:idtoken and
                    offline_access to the requested scopes.

    --project NAME  Ask for the IDTOKEN to name project NAME, which must be one
                    of your projects on the access point. The schedd then
                    requires every job the token submits to belong to it.
                    Without it the token names your default project, if
                    you have one. Implies --idtoken.

    --protect MODE
                    How to protect the token store: keychain (macOS only),
                    passphrase, or none. A new store gets keychain on macOS
                    and passphrase elsewhere; an existing one keeps what it
                    has unless this is given, which re-encrypts it. Use none
                    for tokens a cron job or other unattended script must
                    refresh, since nothing can type a passphrase for it.

    --help, -h      Show this help message

EXAMPLES:
    # Basic usage - fetch token with default scopes
    htcondor-api token fetch https://localhost:8080

    # Specify custom trust domain
    htcondor-api token fetch https://localhost:8080 --trust-domain my-domain.com

    # Request specific scopes (automatically prefixed with condor:/)
    htcondor-api token fetch https://localhost:8080 --scopes openid,READ,WRITE

    # Get a token HTCondor's own tools can use
    htcondor-api token fetch https://localhost:8080 --idtoken

    # Keep the refresh token unencrypted, for a script run from cron
    htcondor-api token fetch https://localhost:8080 --protect none

TOKEN STORAGE:
    The access token is written to your HTCondor token directory
    (SEC_TOKEN_DIRECTORY, or ~/.condor/tokens.d) in a file named after the
    trust domain, where HTCondor tools and scripts can read it.

    The refresh token and OAuth2 client registration are kept in
    ~/.condor/htcondor-api/tokens.json, encrypted by default:
      macOS   with a random key held in your login Keychain
      other   with a key derived from a passphrase you choose. On Linux,
              the key is cached in the kernel session keyring for about a
              day after you enter it, so you are not asked every time.

AUTHENTICATION FLOW:
    1. Command initiates device authorization request
    2. You receive a verification URL and user code
    3. Visit the URL in your browser and enter the code
    4. Authenticate and consent to the requested scopes
    5. Token is automatically retrieved and stored

SEE ALSO:
    htcondor-api token list    List stored tokens
    htcondor-api token delete  Delete stored tokens
`
	fmt.Print(helpText)
}

// defaultFetchScopes includes offline_access because the server issues a
// refresh token only for a grant that holds it.
var defaultFetchScopes = []string{"openid", "offline_access", "mcp:read", "mcp:write", "condor:/READ", "condor:/WRITE"}

// parseTokenFetchArgs parses the arguments of "token fetch". It returns a
// nil config when help was asked for.
func parseTokenFetchArgs(args []string) (*TokenFetchConfig, tokenProtection, error) {
	fs := flag.NewFlagSet("token fetch", flag.ContinueOnError)
	trustDomain := fs.String("trust-domain", "", "")
	scopes := fs.String("scopes", "", "")
	protect := fs.String("protect", "", "")
	idToken := fs.Bool("idtoken", false, "")
	project := fs.String("project", "", "")
	help := fs.Bool("help", false, "")
	fs.BoolVar(help, "h", false, "")
	positional, err := parseCommandFlags(fs, args)
	if err != nil {
		return nil, "", err
	}
	if *help {
		return nil, "", nil
	}
	if len(positional) != 1 {
		return nil, "", errors.New("usage: htcondor-api token fetch <issuer-url> [--trust-domain DOMAIN] [--scopes SCOPES] [--idtoken] [--project NAME] [--protect MODE]")
	}

	cfg := &TokenFetchConfig{IssuerURL: positional[0], TrustDomain: *trustDomain, Scopes: defaultFetchScopes}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["scopes"] {
		cfg.Scopes = transformScopes(strings.Split(*scopes, ","))
		if len(cfg.Scopes) == 0 {
			return nil, "", errors.New("--scopes names no scopes")
		}
	}
	if set["project"] {
		cfg.Project = strings.TrimSpace(*project)
		if cfg.Project == "" || strings.ContainsAny(cfg.Project, " \t.") {
			return nil, "", fmt.Errorf("--project %q is not a project name", *project)
		}
		cfg.Scopes = append(slices.Clone(cfg.Scopes), projectScopePrefix+cfg.Project)
		*idToken = true
	}
	if *idToken {
		cfg.IDToken = true
		// offline_access too: the token lasts as long as an access token,
		// so without a refresh token every renewal is a new sign-in.
		for _, scope := range []string{"offline_access", idTokenScope} {
			if !slices.Contains(cfg.Scopes, scope) {
				cfg.Scopes = append(slices.Clone(cfg.Scopes), scope)
			}
		}
	}
	if set["trust-domain"] && cfg.TrustDomain == "" {
		return nil, "", errors.New("--trust-domain is empty")
	}
	if cfg.TrustDomain == "" {
		u, err := url.Parse(cfg.IssuerURL)
		if err != nil || u.Host == "" {
			return nil, "", fmt.Errorf("invalid issuer URL %q", cfg.IssuerURL)
		}
		cfg.TrustDomain = u.Host
	}

	var protection tokenProtection
	if set["protect"] {
		protection, err = parseProtection(*protect)
		if err != nil {
			return nil, "", err
		}
		if protection == protectionKeychain && platformKeychain() == nil {
			return nil, "", errors.New("--protect keychain is available only on macOS")
		}
	}
	return cfg, protection, nil
}

// runTokenFetch implements the "token fetch" subcommand
//
//nolint:gocyclo // CLI command handlers are inherently complex
func runTokenFetch(args []string) error {
	config, protection, err := parseTokenFetchArgs(args)
	if err != nil {
		return err
	}
	if config == nil {
		printTokenFetchHelp()
		return nil
	}
	trustDomain := config.TrustDomain

	store, err := openDefaultTokenStore()
	if err != nil {
		return err
	}
	store.requested = protection

	// A still-valid access token needs neither the network nor the
	// store's key, so this answer never asks for a passphrase.
	existingToken, err := checkExistingToken(trustDomain)
	hasValidToken := err == nil && existingToken != ""
	if config.IDToken {
		// Only an IDTOKEN will do. The one this command wrote is checked
		// on its own: its issuer is the pool's trust domain, which need
		// not be the issuer URL's host that checkExistingToken compares.
		hasValidToken = validAccessIDTokenAt(trustDomain)
	}
	if config.Project != "" && hasValidToken && !strings.EqualFold(storedTokenProject(trustDomain), config.Project) {
		// The token on disk names another project, or none.
		hasValidToken = false
	}
	if hasValidToken && !store.needsRewrite() {
		tokenPath, err := getAccessTokenPath(trustDomain)
		if err != nil {
			return fmt.Errorf("failed to get token path: %w", err)
		}
		fmt.Println("Found existing valid token in tokens.d")
		fmt.Printf("Token is valid for at least 5 more minutes\n")
		fmt.Printf("Token location: %s\n", tokenPath)
		return nil
	}

	// Unlock the store, or set up its key, before signing in: a sign-in
	// whose refresh token could not then be saved would be wasted.
	if err := store.prepare(); err != nil {
		return err
	}

	if hasValidToken {
		if err := store.save(); err != nil {
			return err
		}
		tokenPath, err := getAccessTokenPath(trustDomain)
		if err != nil {
			return fmt.Errorf("failed to get token path: %w", err)
		}
		fmt.Printf("Token store: %s\n", describeStore(store))
		fmt.Println("Found existing valid token in tokens.d")
		fmt.Printf("Token location: %s\n", tokenPath)
		return nil
	}

	// Check if we have a valid token for this trust domain
	tokenInfo, exists := store.tokens[trustDomain]
	// A grant made without the scope refreshes to another opaque token,
	// so asking for an IDTOKEN means signing in again -- through a new
	// registration, since a client registered by an older version of
	// this command lacks offline_access and would get no refresh token.
	switch {
	case exists && config.IDToken && !slices.Contains(tokenInfo.Scopes, idTokenScope):
		fmt.Println("The stored sign-in was made without --idtoken; signing in again")
		exists = false
	case exists && config.Project != "" && !slices.Contains(tokenInfo.Scopes, projectScopePrefix+config.Project):
		fmt.Printf("The stored sign-in was not made for project %s; signing in again\n", config.Project)
		exists = false
	case exists && tokenInfo.RefreshToken != "":
		// Try to refresh the token
		fmt.Println("Found existing refresh token, attempting to refresh...")
		newTokenInfo, err := refreshToken(tokenInfo)
		if err == nil {
			fmt.Println("Successfully refreshed access token!")
			return storeFetchedIDToken(store, newTokenInfo, config.IDToken)
		}
		fmt.Printf("Refresh failed: %v, falling back to device code flow\n", err)
	}

	// No valid refresh token, use device code flow
	fmt.Println("Initiating device code flow...")

	// Register client if needed
	if !exists || tokenInfo.ClientID == "" {
		fmt.Println("Registering new OAuth2 client...")
		clientID, clientSecret, err := registerClient(config)
		if err != nil {
			return fmt.Errorf("failed to register client: %w", err)
		}
		config.ClientID = clientID
		config.ClientSecret = clientSecret
		fmt.Printf("Client registered: %s\n", clientID)
	} else {
		config.ClientID = tokenInfo.ClientID
		config.ClientSecret = tokenInfo.ClientSecret
	}

	// Perform device code flow
	newTokenInfo, err := performDeviceCodeFlow(config)
	if err != nil {
		return fmt.Errorf("device code flow failed: %w", err)
	}
	fmt.Println("Successfully obtained tokens!")
	return storeFetchedIDToken(store, newTokenInfo, config.IDToken)
}

// storeFetchedIDToken is storeFetchedToken, which then fails if an
// IDTOKEN was asked for and the server issued an opaque token instead.
func storeFetchedIDToken(store *tokenStore, info *TokenInfo, wantIDToken bool) error {
	if err := storeFetchedToken(store, info); err != nil {
		return err
	}
	if wantIDToken && !isAccessIDToken(info.AccessToken) {
		return errors.New("the server did not issue an IDTOKEN: it does not issue them, or not to this client. " +
			"The access token was saved, but HTCondor tools cannot use it")
	}
	return nil
}

// storeFetchedToken writes a new access token to the token directory and
// the rest to the token store. The access token goes first: if the store
// cannot be written, the token in hand is still usable.
func storeFetchedToken(store *tokenStore, info *TokenInfo) error {
	if err := saveAccessToken(info); err != nil {
		return fmt.Errorf("failed to save access token: %w", err)
	}
	tokenPath, err := getAccessTokenPath(info.TrustDomain)
	if err != nil {
		return fmt.Errorf("failed to get access token path: %w", err)
	}
	fmt.Printf("Access token saved to: %s\n", tokenPath)

	store.put(info)
	if err := store.save(); err != nil {
		return fmt.Errorf("failed to save the refresh token: %w", err)
	}
	fmt.Printf("Refresh token saved to: %s\n", describeStore(store))
	return nil
}

// oauth2Endpoints are the URLs of the OAuth2 endpoints this tool uses.
type oauth2Endpoints struct {
	register        string
	deviceAuthorize string
	token           string
}

// discoverOAuth2Endpoints reads the issuer's RFC 8414 metadata.
//
// The paths are not fixed: a server advertises /oauth2/ or /mcp/oauth2/
// depending on what it serves, and one without MCP does not route the
// /mcp/ spelling at all. A server whose metadata cannot be read gets the
// /mcp/oauth2/ paths, which every server that served OAuth2 before the
// metadata existed routes.
func discoverOAuth2Endpoints(issuer string) oauth2Endpoints {
	base := strings.TrimSuffix(issuer, "/")
	eps := oauth2Endpoints{
		register:        base + "/mcp/oauth2/register",
		deviceAuthorize: base + "/mcp/oauth2/device/authorize",
		token:           base + "/mcp/oauth2/token",
	}
	ctx, cancel := context.WithTimeout(context.Background(), httpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return eps
	}
	resp, err := getHTTPClient().Do(req)
	if err != nil {
		return eps
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return eps
	}
	var md struct {
		Registration        string `json:"registration_endpoint"`
		DeviceAuthorization string `json:"device_authorization_endpoint"`
		Token               string `json:"token_endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&md); err != nil {
		return eps
	}
	if md.Registration != "" {
		eps.register = md.Registration
	}
	if md.DeviceAuthorization != "" {
		eps.deviceAuthorize = md.DeviceAuthorization
	}
	if md.Token != "" {
		eps.token = md.Token
	}
	return eps
}

// registerClient registers a new OAuth2 client with the server
func registerClient(config *TokenFetchConfig) (string, string, error) {
	registerURL := discoverOAuth2Endpoints(config.IssuerURL).register

	reqBody := map[string]interface{}{
		"client_name":   "HTCondor API CLI",
		"grant_types":   []string{"urn:ietf:params:oauth:grant-type:device_code", "refresh_token"},
		"scope":         config.Scopes,
		"redirect_uris": []string{"http://localhost"},
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return "", "", err
	}

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, "POST", registerURL, bytes.NewBuffer(bodyBytes))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")

	client := getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to close response body: %v\n", err)
		}
	}()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return "", "", fmt.Errorf("registration failed: %s (status: %d)", string(body), resp.StatusCode)
	}

	var result struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", "", err
	}

	return result.ClientID, result.ClientSecret, nil
}

// performDeviceCodeFlow executes the OAuth2 device code flow
func performDeviceCodeFlow(config *TokenFetchConfig) (*TokenInfo, error) {
	eps := discoverOAuth2Endpoints(config.IssuerURL)

	// Step 1: Request device code
	deviceAuthURL := eps.deviceAuthorize

	data := url.Values{}
	data.Set("client_id", config.ClientID)
	data.Set("scope", strings.Join(config.Scopes, " "))

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, "POST", deviceAuthURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to close response body: %v\n", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("device authorization failed: %s", string(body))
	}

	var deviceResp struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&deviceResp); err != nil {
		return nil, err
	}

	// Display instructions to user
	verificationURL := fmt.Sprintf("%s?user_code=%s", deviceResp.VerificationURI, deviceResp.UserCode)
	fmt.Println("\n==================================================")
	fmt.Printf("Please visit: %s\n", verificationURL)
	fmt.Printf("(Code: %s)\n", deviceResp.UserCode)
	fmt.Println("==================================================")
	fmt.Println()

	// Step 2: Poll for token
	tokenURL := eps.token
	pollInterval := time.Duration(deviceResp.Interval) * time.Second
	if pollInterval < 5*time.Second {
		pollInterval = 5 * time.Second
	}

	timeout := time.After(time.Duration(deviceResp.ExpiresIn) * time.Second)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	fmt.Println("Waiting for authorization...")

	for {
		select {
		case <-timeout:
			return nil, fmt.Errorf("device code expired")
		case <-ticker.C:
			tokenData := url.Values{}
			tokenData.Set("grant_type", "urn:ietf:params:oauth:grant-type:device_code")
			tokenData.Set("device_code", deviceResp.DeviceCode)
			tokenData.Set("client_id", config.ClientID)
			// Dynamic registration hands back a secret even for a client
			// that asked for token_endpoint_auth_method "none", so send it
			// when we have one. The server does not require it yet; sending
			// it now is what lets it start to.
			if config.ClientSecret != "" {
				tokenData.Set("client_secret", config.ClientSecret)
			}

			tokenReq, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(tokenData.Encode()))
			if err != nil {
				return nil, err
			}
			tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			client := getHTTPClient()
			tokenResp, err := client.Do(tokenReq)
			if err != nil {
				return nil, err
			}

			body, _ := io.ReadAll(tokenResp.Body)
			if err := tokenResp.Body.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to close response body: %v\n", err)
			}

			if tokenResp.StatusCode == http.StatusOK {
				var tokenResult struct {
					AccessToken  string `json:"access_token"`
					RefreshToken string `json:"refresh_token"`
					TokenType    string `json:"token_type"`
					ExpiresIn    int    `json:"expires_in"`
					Scope        string `json:"scope"`
				}

				if err := json.Unmarshal(body, &tokenResult); err != nil {
					return nil, err
				}

				scopes := strings.Split(tokenResult.Scope, " ")
				expiresAt := time.Now().Add(time.Duration(tokenResult.ExpiresIn) * time.Second)

				return &TokenInfo{
					TrustDomain:  config.TrustDomain,
					ClientID:     config.ClientID,
					ClientSecret: config.ClientSecret,
					AccessToken:  tokenResult.AccessToken,
					RefreshToken: tokenResult.RefreshToken,
					TokenType:    tokenResult.TokenType,
					ExpiresAt:    expiresAt,
					Scopes:       scopes,
					IssuerURL:    config.IssuerURL,
				}, nil
			}

			var errorResp struct {
				Error            string `json:"error"`
				ErrorDescription string `json:"error_description"`
			}

			if err := json.Unmarshal(body, &errorResp); err == nil {
				if errorResp.Error == "authorization_pending" {
					fmt.Print(".")
					continue
				}
				return nil, fmt.Errorf("token error: %s - %s", errorResp.Error, errorResp.ErrorDescription)
			}

			return nil, fmt.Errorf("unexpected response: %s", string(body))
		}
	}
}

// refreshToken refreshes an access token using a refresh token
func refreshToken(tokenInfo *TokenInfo) (*TokenInfo, error) {
	tokenURL := discoverOAuth2Endpoints(tokenInfo.IssuerURL).token

	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", tokenInfo.RefreshToken)
	data.Set("client_id", tokenInfo.ClientID)
	data.Set("client_secret", tokenInfo.ClientSecret)

	ctx := context.Background()
	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to close response body: %v\n", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("refresh failed: %s", string(body))
	}

	var tokenResult struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
		Scope        string `json:"scope"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&tokenResult); err != nil {
		return nil, err
	}

	scopes := strings.Split(tokenResult.Scope, " ")
	expiresAt := time.Now().Add(time.Duration(tokenResult.ExpiresIn) * time.Second)

	// Use new refresh token if provided, otherwise keep the old one
	refreshToken := tokenResult.RefreshToken
	if refreshToken == "" {
		refreshToken = tokenInfo.RefreshToken
	}

	return &TokenInfo{
		TrustDomain:  tokenInfo.TrustDomain,
		ClientID:     tokenInfo.ClientID,
		ClientSecret: tokenInfo.ClientSecret,
		AccessToken:  tokenResult.AccessToken,
		RefreshToken: refreshToken,
		TokenType:    tokenResult.TokenType,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
		IssuerURL:    tokenInfo.IssuerURL,
	}, nil
}

// getAccessTokenPath returns the path where access token should be saved
func getAccessTokenPath(trustDomain string) (string, error) {
	tokensDir, err := getTokenDirectory()
	if err != nil {
		return "", err
	}
	// Sanitize trust domain for filename
	safeDomain := strings.ReplaceAll(trustDomain, ":", "_")
	safeDomain = strings.ReplaceAll(safeDomain, "/", "_")
	return filepath.Join(tokensDir, safeDomain), nil
}

// saveAccessToken saves the access token to tokens.d directory
func saveAccessToken(tokenInfo *TokenInfo) error {
	tokenPath, err := getAccessTokenPath(tokenInfo.TrustDomain)
	if err != nil {
		return err
	}
	// Atomically: "token refresh" rewrites this file while HTCondor tools
	// may be reading it.
	return writeFileAtomic(tokenPath, []byte(tokenInfo.AccessToken))
}

// checkExistingToken checks if there's a valid token in tokens.d for the specific trust domain that won't expire for at least 5 minutes
func checkExistingToken(trustDomain string) (string, error) {
	tokensDir, err := getTokenDirectory()
	if err != nil {
		return "", err
	}

	// Check if tokens.d directory exists
	entries, err := os.ReadDir(tokensDir)
	if err != nil {
		return "", fmt.Errorf("failed to read tokens.d directory: %w", err)
	}

	// Scan all files in tokens.d directory
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		tokenPath := filepath.Join(tokensDir, entry.Name())
		//nolint:gosec // G304: Token path is constructed from user's .condor directory
		tokenData, err := os.ReadFile(tokenPath)
		if err != nil {
			continue // Skip files we can't read
		}

		// Parse file line by line
		lines := strings.Split(string(tokenData), "\n")
		for _, line := range lines {
			// Trim whitespace
			line = strings.TrimSpace(line)

			// Skip empty lines and comments
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}

			// Try to parse and validate this token for the specific trust domain
			if isValidTokenForDomain(line, trustDomain) {
				return line, nil
			}
		}
	}

	return "", fmt.Errorf("no valid token found in tokens.d for trust domain %s", trustDomain)
}

// idTokenScope asks the server for the access token as an HTCondor
// IDTOKEN.
const idTokenScope = "htcondor:idtoken"

// isAccessIDToken reports whether token is an IDTOKEN-form access token:
// a JWT whose scope claim lists idTokenScope.
func isAccessIDToken(token string) bool {
	var claims struct {
		Scope string `json:"scope"`
		jwt.RegisteredClaims
	}
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	if _, _, err := parser.ParseUnverified(token, &claims); err != nil {
		return false
	}
	return slices.Contains(strings.Fields(claims.Scope), idTokenScope)
}

// projectScopePrefix starts the scope asking for an IDTOKEN naming a
// project.
const projectScopePrefix = "htcondor:project."

// storedTokenProject is the project claim of the token this command saved
// for trustDomain, or "".
func storedTokenProject(trustDomain string) string {
	path, err := getAccessTokenPath(trustDomain)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: our own file in the user's token directory
	if err != nil {
		return ""
	}
	var claims struct {
		Project string `json:"project"`
		jwt.RegisteredClaims
	}
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	if _, _, err := parser.ParseUnverified(strings.TrimSpace(string(data)), &claims); err != nil {
		return ""
	}
	return claims.Project
}

// validAccessIDTokenAt reports whether the token this command saved for
// trustDomain is an IDTOKEN-form access token good for five more minutes.
func validAccessIDTokenAt(trustDomain string) bool {
	path, err := getAccessTokenPath(trustDomain)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: our own file in the user's token directory
	if err != nil {
		return false
	}
	token := strings.TrimSpace(string(data))
	if !isAccessIDToken(token) {
		return false
	}
	var claims jwt.RegisteredClaims
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	if _, _, err := parser.ParseUnverified(token, &claims); err != nil || claims.ExpiresAt == nil {
		return false
	}
	return claims.ExpiresAt.After(time.Now().Add(5 * time.Minute))
}

// isValidTokenForDomain checks if a token is valid JWT for the specific trust domain and won't expire for at least 5 minutes
func isValidTokenForDomain(token, trustDomain string) bool {
	// Parse the JWT without verifying its signature — we only need the
	// issuer and expiry claims to decide whether this cached token is
	// still usable. Signature verification happens later at the schedd.
	var claims jwt.RegisteredClaims
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	if _, _, err := parser.ParseUnverified(token, &claims); err != nil {
		return false
	}

	// Check if token's issuer matches the trust domain.
	// The issuer URL should contain the trust domain as its host.
	if !strings.Contains(claims.Issuer, trustDomain) {
		return false
	}

	// Check if token expires in more than 5 minutes.
	if claims.ExpiresAt == nil {
		return false
	}
	return claims.ExpiresAt.After(time.Now().Add(5 * time.Minute))
}

// getTokenDirectory returns the token directory path from SEC_TOKEN_DIRECTORY or ~/.condor/tokens.d
// Never falls back to /tmp - returns error if no valid directory is found
func getTokenDirectory() (string, error) {
	// Try SEC_TOKEN_DIRECTORY from HTCondor config
	cfg, err := config.New()
	if err == nil {
		if tokenDir, ok := cfg.Get("SEC_TOKEN_DIRECTORY"); ok {
			// Verify directory exists or can be created
			if err := os.MkdirAll(tokenDir, 0700); err != nil {
				return "", fmt.Errorf("SEC_TOKEN_DIRECTORY %s is not accessible: %w", tokenDir, err)
			}
			return tokenDir, nil
		}
	}

	// Fall back to ~/.condor/tokens.d
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory and SEC_TOKEN_DIRECTORY not set: %w", err)
	}

	tokensDir := filepath.Join(homeDir, ".condor", "tokens.d")
	// Verify directory exists or can be created
	if err := os.MkdirAll(tokensDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create token directory %s: %w", tokensDir, err)
	}

	return tokensDir, nil
}

// transformScopes converts user-requested scopes to condor:/ format
// For example: "READ" -> "condor:/READ", "WRITE" -> "condor:/WRITE"
// Scopes already in condor:/ format or other formats (openid, mcp:*) are preserved
func transformScopes(userScopes []string) []string {
	// Standard OAuth2 scopes that should not be prefixed
	standardScopes := map[string]bool{
		"openid":         true,
		"profile":        true,
		"email":          true,
		"address":        true,
		"phone":          true,
		"offline_access": true,
	}

	transformed := make([]string, 0, len(userScopes))
	for _, scope := range userScopes {
		scope = strings.TrimSpace(scope)
		if scope == "" {
			continue
		}

		// Preserve standard OAuth2 scopes
		if standardScopes[scope] {
			transformed = append(transformed, scope)
			continue
		}

		// If scope already has a prefix (contains :), preserve it
		if strings.Contains(scope, ":") {
			transformed = append(transformed, scope)
			continue
		}

		// If scope contains /, it might be a path - preserve it
		if strings.Contains(scope, "/") {
			transformed = append(transformed, scope)
			continue
		}

		// Otherwise, it's a bare HTCondor scope - add condor:/ prefix
		transformed = append(transformed, "condor:/"+scope)
	}
	return transformed
}

// getHTTPClient returns an HTTP client with the specified security settings
func getHTTPClient() *http.Client {
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	// Load config to check for AUTH_SSL_CLIENT_CAFILE
	cfg, err := config.New()
	if err == nil {
		if caFile, ok := cfg.Get("AUTH_SSL_CLIENT_CAFILE"); ok && caFile != "" {
			// Load CA cert
			//nolint:gosec // Path is from config, admin-controlled
			caCert, err := os.ReadFile(caFile)
			if err == nil {
				caCertPool := x509.NewCertPool()
				if caCertPool.AppendCertsFromPEM(caCert) {
					tlsConfig.RootCAs = caCertPool
				} else {
					fmt.Fprintf(os.Stderr, "Warning: failed to parse CA certificate from %s\n", caFile)
				}
			} else {
				fmt.Fprintf(os.Stderr, "Warning: failed to read CA certificate file %s: %v\n", caFile, err)
			}
		}
	}

	transport := &http.Transport{
		TLSClientConfig: tlsConfig,
	}
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: transport,
	}
}

// httpTimeout bounds each request. The unattended commands shorten it:
// "ssh refresh" holds up an ssh connection while it runs.
var httpTimeout = 30 * time.Second
