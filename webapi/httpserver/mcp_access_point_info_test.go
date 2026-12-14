package httpserver

import (
	"context"
	"slices"
	"testing"

	htcondor "github.com/htcondor/golang-htcondor"
)

// TestMCPAccessPointInfoMatchesTheDiscoveryDocument: the tool reports the
// endpoints and grant types /.well-known/oauth-authorization-server
// advertises, plus the token-exchange issuers that document leaves out.
func TestMCPAccessPointInfoMatchesTheDiscoveryDocument(t *testing.T) {
	f := newReauthFixture(t, Config{})
	defer func() { _ = f.server.oauth2Provider.Close() }()
	h := f.server

	issuers, err := parseTrustedIssuers(`[{"issuer":"https://token.actions.githubusercontent.com",` +
		`"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks",` +
		`"audience":"htcondor","identity_domain":"github"}]`)
	if err != nil {
		t.Fatal(err)
	}
	h.extIssuers = newExtIssuerValidator(issuers, nil)
	h.sshGatewayPublicHost = "ssh.example.edu:2222"

	info := h.mcpAccessPointInfo(context.Background())
	doc := metadataDoc(t, h.handleOAuth2Metadata, "/.well-known/oauth-authorization-server")

	if info.OAuth2 == nil {
		t.Fatal("no OAuth2 section with a provider configured")
	}
	if info.OAuth2.Issuer != doc["issuer"] || info.OAuth2.TokenEndpoint != doc["token_endpoint"] ||
		info.OAuth2.DeviceAuthorizationEndpoint != doc["device_authorization_endpoint"] {
		t.Errorf("endpoints differ from the discovery document:\n info %+v\n doc  %v", info.OAuth2, doc)
	}
	if got, want := info.OAuth2.GrantTypes, strs(t, doc, "grant_types_supported"); !slices.Equal(got, want) {
		t.Errorf("grant types %v, document says %v", got, want)
	}
	if len(info.OAuth2.TokenExchangeIssuers) != 1 ||
		info.OAuth2.TokenExchangeIssuers[0].Audience != "htcondor" ||
		info.OAuth2.TokenExchangeIssuers[0].IdentityDomain != "github" {
		t.Errorf("token exchange issuers = %+v", info.OAuth2.TokenExchangeIssuers)
	}
	// No HTTP_API_BASE_URL in the fixture: the issuer is the address.
	if info.URL == "" || info.URL != info.OAuth2.Issuer {
		t.Errorf("URL = %q, want the issuer %q", info.URL, info.OAuth2.Issuer)
	}
	if info.RESTAPI != info.URL+"/api/v1" {
		t.Errorf("RESTAPI = %q", info.RESTAPI)
	}
	if g := info.SSHGateway; g == nil || g.Host != "ssh.example.edu" || g.Port != 2222 {
		t.Errorf("SSH gateway = %+v, want ssh.example.edu:2222", g)
	}

	// Turning SSH into jobs off withdraws the gateway, as the CA
	// endpoint does.
	h.sshToJobOff.Store(true)
	if g := h.mcpAccessPointInfo(context.Background()).SSHGateway; g != nil {
		t.Errorf("gateway reported with SSH to jobs off: %+v", g)
	}
}

// TestMCPAccessPointInfoPrefersTheBaseURL: HTTP_API_BASE_URL names the
// console where it is set, and the per-caller parts need a caller.
func TestMCPAccessPointInfoPrefersTheBaseURL(t *testing.T) {
	f := newReauthFixture(t, Config{})
	defer func() { _ = f.server.oauth2Provider.Close() }()
	h := f.server
	h.httpBaseURL = "https://ap.example.edu/"

	if got := h.mcpAccessPointInfo(context.Background()).URL; got != "https://ap.example.edu" {
		t.Errorf("URL = %q, want the base URL without its slash", got)
	}

	h.annexEnabled = true
	if h.mcpAccessPointInfo(context.Background()).Annexes {
		t.Error("annexes reported for no caller")
	}
	ctx := htcondor.WithAuthenticatedUser(context.Background(), "alice@example.edu")
	if !h.mcpAccessPointInfo(ctx).Annexes {
		t.Error("annexes not reported for a caller with annexes on")
	}
}
