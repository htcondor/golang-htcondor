package mcpserver

import (
	"context"
	"strings"
	"testing"
)

func apInfoFixture() AccessPointInfo {
	return AccessPointInfo{
		URL:          "https://ap2001.chtc.wisc.edu",
		RESTAPI:      "https://ap2001.chtc.wisc.edu/api/v1",
		OpenAPI:      "https://ap2001.chtc.wisc.edu/openapi.json",
		APIReference: "https://ap2001.chtc.wisc.edu/docs",
		OAuth2: &OAuth2Info{ //nolint:gosec // G101: published endpoints, not credentials
			Issuer:        "https://ap2001.chtc.wisc.edu",
			Metadata:      "https://ap2001.chtc.wisc.edu/.well-known/oauth-authorization-server",
			TokenEndpoint: "https://ap2001.chtc.wisc.edu/oauth2/token",
			GrantTypes:    []string{"authorization_code", "urn:ietf:params:oauth:grant-type:token-exchange"},
			TokenExchangeIssuers: []TokenExchangeIssuer{{
				Issuer:         "https://token.actions.githubusercontent.com",
				Audience:       "https://ap2001.chtc.wisc.edu",
				IdentityDomain: "github",
			}},
		},
		Client: &ClientInstallInfo{
			Install:    "https://ap2001.chtc.wisc.edu/install.sh",
			InstallSSH: "https://ap2001.chtc.wisc.edu/install-ssh.sh",
		},
		SSHGateway: &SSHGatewayInfo{Host: "ap2001.chtc.wisc.edu", CertificateAuthority: true},
		IDTokens:   &IDTokenInfo{TrustDomain: "ap2001.chtc.wisc.edu", FromSignIn: true},
		Connectors: []ConnectorInfo{{ID: "builtin:gdrive", Kind: "oauth2", ConnectURL: "https://ap2001.chtc.wisc.edu/api/v1/connect/builtin:gdrive"}},
	}
}

// TestAccessPointInfoIsOfferedOnlyWithAnHTTPSide: the stdio server has
// nothing to report, so it does not list the tool.
func TestAccessPointInfoIsOfferedOnlyWithAnHTTPSide(t *testing.T) {
	ctx := context.Background()
	if (&Server{}).offeredToolNames(ctx)["get_access_point_info"] {
		t.Error("offered without an AccessPointInfo source")
	}
	s := &Server{accessPointInfoFn: func(context.Context) AccessPointInfo { return apInfoFixture() }}
	offered := s.offeredToolNames(ctx)
	if !offered["get_access_point_info"] || !offered["doc_page"] {
		t.Errorf("not offered: get_access_point_info=%v doc_page=%v", offered["get_access_point_info"], offered["doc_page"])
	}
}

// TestAccessPointInfoAnswersTheQuestionsAgentsCouldNot: the REST URL,
// the issuer, the gateway and the token exchange issuers, in the text an
// agent reads and in the structured content.
func TestAccessPointInfoAnswersTheQuestionsAgentsCouldNot(t *testing.T) {
	s := &Server{accessPointInfoFn: func(context.Context) AccessPointInfo { return apInfoFixture() }}
	res, err := s.toolGetAccessPointInfo(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := res.(map[string]interface{})
	text := m["content"].([]map[string]interface{})[0]["text"].(string)
	t.Logf("\n%s", text)
	for _, want := range []string{
		"REST API: https://ap2001.chtc.wisc.edu/api/v1",
		"OAuth2 issuer: https://ap2001.chtc.wisc.edu",
		"https://token.actions.githubusercontent.com",
		"curl -fsSL https://ap2001.chtc.wisc.edu/install-ssh.sh | sh",
		"SSH gateway: ap2001.chtc.wisc.edu, port 22",
		"token fetch https://ap2001.chtc.wisc.edu --idtoken",
		"builtin:gdrive",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q", want)
		}
	}
	if _, ok := m["structuredContent"].(AccessPointInfo); !ok {
		t.Errorf("structuredContent is %T, want AccessPointInfo", m["structuredContent"])
	}
}

// TestInstructionsNameTheURL: the initialize text says where the access
// point is, which "this host" did not.
func TestInstructionsNameTheURL(t *testing.T) {
	s := &Server{accessPointInfoFn: func(context.Context) AccessPointInfo { return apInfoFixture() }}
	s.rebuildInstructions()
	got := *s.instructions.Load()
	if !strings.Contains(got, "Its web console and REST API are at https://ap2001.chtc.wisc.edu.") {
		t.Errorf("instructions do not name the URL:\n%s", got)
	}
	if !strings.Contains(got, `doc_guide("access")`) {
		t.Errorf("instructions do not point at the access topic:\n%s", got)
	}
}

// TestDocGuideFillsInTheHost: the guide's https://<host> becomes this
// access point's URL where the server knows it.
func TestDocGuideFillsInTheHost(t *testing.T) {
	s := &Server{accessPointInfoFn: func(context.Context) AccessPointInfo { return apInfoFixture() }}
	res, err := s.toolDocGuide(context.Background(), map[string]interface{}{"topic": "rest_api"})
	if err != nil {
		t.Fatal(err)
	}
	text := res.(map[string]interface{})["structuredContent"].(map[string]interface{})["content"].(string)
	if strings.Contains(text, guideHostPlaceholder) {
		t.Error("the placeholder survived")
	}
	if !strings.Contains(text, "htcondor-api token fetch https://ap2001.chtc.wisc.edu") {
		t.Errorf("the host was not filled in:\n%s", text)
	}
}
