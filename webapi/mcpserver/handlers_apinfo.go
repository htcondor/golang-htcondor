package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Where this access point is and how to reach it from outside the
// conversation: its URLs, how to sign in, the SSH gateway, the
// installers, IDTOKENs, site agents and the connectors.
//
// An agent asked to set up a CI job or a laptop against this access
// point needs these facts, and before this tool none of them was
// reachable from MCP: the instructions said "this host" without naming
// it, and the OAuth2 metadata, the gateway's address and the connector
// list were all behind endpoints an MCP client does not call.
//
// The facts belong to the HTTP side of the daemon, so they arrive
// through Config.AccessPointInfo rather than being recomputed here.
// A server built without one (the stdio CLI) does not offer the tool.

// AccessPointInfo is what get_access_point_info reports. Every field is
// optional: absent means this access point does not offer it, or does
// not know it.
type AccessPointInfo struct {
	// URL is the web console's address, which also serves the REST API
	// and the documentation.
	URL string `json:"url,omitempty"`
	// RESTAPI is the REST API's base, OpenAPI its OpenAPI document and
	// APIReference that document as HTML.
	RESTAPI      string `json:"rest_api,omitempty"`
	OpenAPI      string `json:"openapi,omitempty"`
	APIReference string `json:"api_reference,omitempty"`
	// UserGuide is where the web console serves the user guide; doc_page
	// reads the same pages.
	UserGuide string `json:"user_guide,omitempty"`

	OAuth2     *OAuth2Info        `json:"oauth2,omitempty"`
	Client     *ClientInstallInfo `json:"command_line_client,omitempty"`
	SSHGateway *SSHGatewayInfo    `json:"ssh_gateway,omitempty"`
	IDTokens   *IDTokenInfo       `json:"idtokens,omitempty"`
	SiteAgents *SiteAgentInfo     `json:"site_agents,omitempty"`
	// Annexes reports that this caller may launch annexes here.
	Annexes bool `json:"annexes"`
	// Connectors are the accounts elsewhere this caller may connect, and
	// ConnectorsNote says why the list may be incomplete.
	Connectors     []ConnectorInfo `json:"connectors,omitempty"`
	ConnectorsNote string          `json:"connectors_note,omitempty"`
}

// OAuth2Info is this access point's OAuth2 authorization server.
type OAuth2Info struct {
	Issuer                      string   `json:"issuer"`
	Metadata                    string   `json:"metadata"`
	AuthorizationEndpoint       string   `json:"authorization_endpoint,omitempty"`
	TokenEndpoint               string   `json:"token_endpoint,omitempty"`
	DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint,omitempty"`
	RegistrationEndpoint        string   `json:"registration_endpoint,omitempty"`
	GrantTypes                  []string `json:"grant_types_supported,omitempty"`
	Scopes                      []string `json:"scopes_supported,omitempty"`
	PKCEMethods                 []string `json:"code_challenge_methods_supported,omitempty"`
	// ClientIDMetadataDocuments reports that an https:// URL serving a
	// client metadata document is accepted as a client_id.
	ClientIDMetadataDocuments bool `json:"client_id_metadata_documents"`
	// TokenExchangeIssuers are the outside issuers whose JWTs this server
	// exchanges for its own tokens (RFC 8693). Empty means only tokens
	// this server issued can be exchanged.
	TokenExchangeIssuers []TokenExchangeIssuer `json:"token_exchange_issuers,omitempty"`
}

// TokenExchangeIssuer is one outside issuer token exchange accepts.
type TokenExchangeIssuer struct {
	Issuer string `json:"issuer"`
	// Audience is the aud the presented token must carry.
	Audience string `json:"audience"`
	// IdentityDomain is the domain the token's sub is placed in:
	// the exchanged token acts as <sub>@<identity_domain>.
	IdentityDomain string   `json:"identity_domain,omitempty"`
	AllowedScopes  []string `json:"allowed_scopes,omitempty"`
}

// ClientInstallInfo is the command-line client, htcondor-api.
type ClientInstallInfo struct {
	// Install installs it and signs the user in; InstallSSH also sets up
	// the SSH gateway. Each is run as `curl -fsSL <url> | sh`.
	Install    string `json:"install,omitempty"`
	InstallSSH string `json:"install_ssh,omitempty"`
}

// SSHGatewayInfo is the SSH gateway into jobs and the access point.
type SSHGatewayInfo struct {
	// Host and Port are where clients connect. Port zero means the
	// operator did not state one, which is the SSH default, 22.
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// CertificateAuthority reports that this access point signs SSH
	// certificates, which is how a user authenticates to the gateway.
	CertificateAuthority bool `json:"certificate_authority"`
}

// IDTokenInfo is how a user can get an HTCondor IDTOKEN here, which
// condor_q, condor_submit and the other HTCondor tools accept.
type IDTokenInfo struct {
	// TrustDomain is the issuer IDTOKENs from here carry.
	TrustDomain string `json:"trust_domain,omitempty"`
	// FromSignIn reports that an OAuth2 grant holding the
	// htcondor:idtoken scope gets IDTOKENs as its access tokens
	// (`htcondor-api token fetch --idtoken`).
	FromSignIn bool `json:"from_sign_in"`
	// JobSandboxLevels are the authorization levels an IDTOKEN spooled
	// into a job's sandbox may carry, and JobSandboxMaxLifetime how long
	// it may live. Empty when this access point does not mint them.
	JobSandboxLevels      []string `json:"job_sandbox_levels,omitempty"`
	JobSandboxMaxLifetime string   `json:"job_sandbox_max_lifetime,omitempty"`
}

// SiteAgentInfo is the site agent, which runs a user's jobs on a cluster
// of their own.
type SiteAgentInfo struct {
	// Install is the agent's install script, present when this caller
	// may enroll one.
	Install string `json:"install,omitempty"`
	// Note qualifies Install, e.g. that enrolling is limited to groups
	// this server could not check for the caller.
	Note string `json:"note,omitempty"`
}

// ConnectorInfo is one account elsewhere this caller may connect.
type ConnectorInfo struct {
	ID        string `json:"id"`
	Kind      string `json:"kind,omitempty"`
	Connected bool   `json:"connected"`
	// ConnectURL is where the user connects it, in a browser.
	ConnectURL string `json:"connect_url,omitempty"`
	// Transfer is how jobs use it: spool, or direct through a credd
	// service named CreddService.
	Transfer     string `json:"transfer,omitempty"`
	CreddService string `json:"credd_service,omitempty"`
}

func accessPointInfoTool() Tool {
	return Tool{
		Name: "get_access_point_info",
		Description: "This access point's addresses and the ways to reach it from outside this conversation: " +
			"the web console and REST API URLs, the OAuth2 issuer and what it supports (device flow, " +
			"dynamic registration, token exchange and the outside issuers it trusts), the command-line " +
			"client's install scripts, the SSH gateway's host and port, how to get an HTCondor IDTOKEN, " +
			"site agents and annexes, and the accounts you can connect. Read it before writing a script, " +
			"a CI job or an SSH setup for this access point. doc_guide(\"access\") says which to use when.",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{},
		},
	}
}

// accessPointInfo asks the HTTP side, or reports nothing.
func (s *Server) accessPointInfo(ctx context.Context) AccessPointInfo {
	if s.accessPointInfoFn == nil {
		return AccessPointInfo{}
	}
	return s.accessPointInfoFn(ctx)
}

func (s *Server) toolGetAccessPointInfo(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
	info := s.accessPointInfo(ctx)
	text := renderAccessPointInfo(info)
	raw, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal access point info: %w", err)
	}
	return structuredTextResult(text+"\n"+string(raw), info), nil
}

// renderAccessPointInfo is the prose half of the answer.
func renderAccessPointInfo(info AccessPointInfo) string {
	var b strings.Builder
	line := func(format string, args ...interface{}) { fmt.Fprintf(&b, format+"\n", args...) }

	if info.URL != "" {
		line("Web console: %s", info.URL)
	}
	if info.RESTAPI != "" {
		line("REST API: %s (OpenAPI: %s; reference: %s)", info.RESTAPI, info.OpenAPI, info.APIReference)
	}
	if info.UserGuide != "" {
		line("User guide: %s (read it here with doc_page)", info.UserGuide)
	}

	if o := info.OAuth2; o != nil {
		line("")
		line("OAuth2 issuer: %s (metadata: %s)", o.Issuer, o.Metadata)
		line("  Grant types: %s", strings.Join(o.GrantTypes, ", "))
		if o.RegistrationEndpoint != "" {
			line("  Dynamic client registration: %s", o.RegistrationEndpoint)
		}
		if o.ClientIDMetadataDocuments {
			line("  An https:// URL serving a client metadata document is accepted as a client_id.")
		}
		if len(o.TokenExchangeIssuers) > 0 {
			line("  Token exchange accepts JWTs from:")
			for _, it := range o.TokenExchangeIssuers {
				line("    - %s (aud %q; acts as <sub>@%s)", it.Issuer, it.Audience, it.IdentityDomain)
			}
			line("  Exchanging needs a confidential client with the token_exchange grant, which an administrator creates.")
		} else {
			line("  Token exchange accepts no outside issuer's tokens.")
		}
	} else {
		line("")
		line("No OAuth2 server here: no device-flow sign-in, install scripts or token exchange.")
	}

	if c := info.Client; c != nil && c.Install != "" {
		line("")
		line("Command-line client (htcondor-api): curl -fsSL %s | sh", c.Install)
		if c.InstallSSH != "" {
			line("  With the SSH gateway set up too: curl -fsSL %s | sh", c.InstallSSH)
		}
	}

	if g := info.SSHGateway; g != nil {
		line("")
		switch {
		case g.Host != "" && g.Port != 0:
			line("SSH gateway: %s, port %d", g.Host, g.Port)
		case g.Host != "":
			line("SSH gateway: %s, port 22", g.Host)
		default:
			line("SSH gateway: offered, but its address is not configured here; ask the administrator.")
		}
		if !g.CertificateAuthority {
			line("  This access point issues no SSH certificates.")
		}
	} else {
		line("")
		line("No SSH gateway here.")
	}

	if t := info.IDTokens; t != nil {
		line("")
		if t.FromSignIn {
			line("IDTOKENs for the HTCondor tools: htcondor-api token fetch %s --idtoken (issuer %s).", info.URL, t.TrustDomain)
		} else {
			line("Sign-in does not yield IDTOKENs here.")
		}
		if len(t.JobSandboxLevels) > 0 {
			line("  IDTOKENs into a job's sandbox: levels %s, at most %s.",
				strings.Join(t.JobSandboxLevels, ", "), t.JobSandboxMaxLifetime)
		}
	}

	line("")
	if sa := info.SiteAgents; sa != nil && sa.Install != "" {
		line("Site agent: curl -fsSL %s | sh, on a login node of your cluster.", sa.Install)
		if sa.Note != "" {
			line("  Note: %s.", sa.Note)
		}
	} else {
		line("Site agents: not offered to you here.")
	}
	if info.Annexes {
		line("Annexes: you may launch them here.")
	} else {
		line("Annexes: not offered to you here.")
	}

	if len(info.Connectors) > 0 || info.ConnectorsNote != "" {
		line("")
		line("Connectors (accounts elsewhere that jobs can use; connect them in a browser):")
		for _, c := range info.Connectors {
			state := "not connected"
			if c.Connected {
				state = "connected"
			}
			line("  - %s (%s, %s): %s", c.ID, c.Kind, state, c.ConnectURL)
		}
		if info.ConnectorsNote != "" {
			line("  %s", info.ConnectorsNote)
		}
	}
	return b.String()
}
