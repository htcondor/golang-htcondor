package httpserver

import (
	"context"
	"slices"
	"sort"
	"strings"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/siteagent"
	"github.com/htcondor/golang-htcondor/webapi/mcpserver"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
	"github.com/htcondor/golang-htcondor/webapi/sshgateway"
)

// mcpAccessPointInfo answers the MCP get_access_point_info tool, and
// gives doc_page the address to fill commands in with.
//
// Each part is read from what the corresponding endpoint serves or
// gates on -- the discovery document, clientInstallURL, the SSH CA
// handler's gateway address, siteAgentsOffered, the connect listing --
// so the tool reports what a client would actually find.
func (h *Handler) mcpAccessPointInfo(ctx context.Context) mcpserver.AccessPointInfo {
	var info mcpserver.AccessPointInfo
	base := h.mcpPublicURL()
	if base != "" {
		info.URL = base
		info.RESTAPI = base + "/api/v1"
		info.OpenAPI = base + "/openapi.json"
		info.APIReference = base + "/docs"
		if h.webUIEnabled {
			info.UserGuide = base + "/docs/user"
		}
	}

	if h.oauth2Provider != nil {
		info.OAuth2 = h.mcpOAuth2Info()
	}

	if install := h.clientInstallURL(false); install != "" {
		info.Client = &mcpserver.ClientInstallInfo{Install: install, InstallSSH: h.clientInstallURL(true)}
	}

	if h.sshToJobEnabled() && (h.sshGateway != nil || h.sshCASigner != nil || h.sshGatewayPublicHost != "") {
		host, port := sshgateway.ParseGatewayAddress(h.sshGatewayPublicHost)
		info.SSHGateway = &mcpserver.SSHGatewayInfo{
			Host:                 host,
			Port:                 port,
			CertificateAuthority: h.sshCASigner != nil,
		}
	}

	if h.multi == nil && h.signingKeyPath != "" && h.trustDomain != "" {
		t := &mcpserver.IDTokenInfo{
			TrustDomain: h.trustDomain,
			FromSignIn:  h.oauth2Provider != nil && h.grantIDTokensAvailable(),
		}
		if len(h.jobIDTokenScopes) > 0 && len(h.jobIDTokenGroups) > 0 {
			t.JobSandboxLevels = append([]string(nil), h.jobIDTokenScopes...)
			t.JobSandboxMaxLifetime = h.jobIDTokenMaxLifetimeOrDefault().String()
		}
		info.IDTokens = t
	}

	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		// Instructions are built with no caller: only what is the same
		// for everybody.
		return info
	}
	placement := ownerscope.UserScoped(ctx)
	groups, answered := h.liveGroupsFor(ctx, actor)

	if h.siteAgentsOffered() && !placement {
		everyone := slices.Contains(h.siteAgentGroups, jobIDTokenEveryone)
		switch {
		case everyone || (answered && groupListMatches(h.siteAgentGroups, groups)):
			info.SiteAgents = &mcpserver.SiteAgentInfo{Install: h.siteAgentServerURL() + siteagent.PathInstallScript}
		case !answered && len(h.siteAgentGroups) > 0:
			info.SiteAgents = &mcpserver.SiteAgentInfo{
				Install: h.siteAgentServerURL() + siteagent.PathInstallScript,
				Note:    "enrolling an agent is limited to some groups, which are checked when you approve it in the browser",
			}
		}
	}
	info.Annexes = h.annexEnabled && h.multi == nil && !placement

	info.Connectors, info.ConnectorsNote = h.mcpConnectors(ctx, actor, groups, answered)
	return info
}

// mcpPublicURL is where this access point's console and API are:
// HTTP_API_BASE_URL, or else the OAuth2 issuer, which agents and the
// command-line client are already told to reach it at.
func (h *Handler) mcpPublicURL() string {
	if u := strings.TrimRight(strings.TrimSpace(h.httpBaseURL), "/"); u != "" {
		return u
	}
	return h.siteAgentServerURL()
}

// mcpOAuth2Info is the discovery document, plus the token-exchange
// issuers it does not list.
func (h *Handler) mcpOAuth2Info() *mcpserver.OAuth2Info {
	md := h.oauth2Metadata()
	str := func(k string) string { s, _ := md[k].(string); return s }
	strs := func(k string) []string { s, _ := md[k].([]string); return s }
	o := &mcpserver.OAuth2Info{
		Issuer:                      str("issuer"),
		AuthorizationEndpoint:       str("authorization_endpoint"),
		TokenEndpoint:               str("token_endpoint"),
		DeviceAuthorizationEndpoint: str("device_authorization_endpoint"),
		RegistrationEndpoint:        str("registration_endpoint"),
		GrantTypes:                  strs("grant_types_supported"),
		Scopes:                      strs("scopes_supported"),
		PKCEMethods:                 strs("code_challenge_methods_supported"),
	}
	o.ClientIDMetadataDocuments, _ = md["client_id_metadata_document_supported"].(bool)
	o.Metadata = strings.TrimRight(o.Issuer, "/") + wellKnownAuthServer
	if h.extIssuers != nil {
		for _, it := range h.extIssuers.issuers {
			o.TokenExchangeIssuers = append(o.TokenExchangeIssuers, mcpserver.TokenExchangeIssuer{
				Issuer:         it.Issuer,
				Audience:       it.Audience,
				IdentityDomain: it.IdentityDomain,
				AllowedScopes:  append([]string(nil), it.AllowedScopes...),
			})
		}
		sort.Slice(o.TokenExchangeIssuers, func(i, j int) bool {
			return o.TokenExchangeIssuers[i].Issuer < o.TokenExchangeIssuers[j].Issuer
		})
	}
	return o
}

// mcpConnectors is the connect listing for a caller with no browser
// session: enabled connectors their groups permit, each with whether
// they have connected it. Where their groups cannot be read, a
// group-restricted connector is listed and the note says so; connecting
// happens in a browser session, which checks.
func (h *Handler) mcpConnectors(ctx context.Context, actor string, groups []string, answered bool) ([]mcpserver.ConnectorInfo, string) {
	if h.connectorStore() == nil {
		return nil, ""
	}
	grants := dataGrants{h: h}
	var out []mcpserver.ConnectorInfo
	unchecked := false
	for _, d := range h.connectorDefinitions() {
		if !d.Enabled {
			continue
		}
		allowed, note := connectorStillPermitted(d, groups, answered)
		if !allowed {
			continue
		}
		if note != "" {
			unchecked = true
		}
		c := mcpserver.ConnectorInfo{
			ID:         d.ID.String(),
			Kind:       string(d.Kind),
			Connected:  grants.Connected(ctx, actor, d.ID),
			ConnectURL: h.mcpPublicURL() + connectURL(d.ID),
			Transfer:   string(d.Transfer),
		}
		if d.Credd {
			c.CreddService = d.Service
		}
		out = append(out, c)
	}
	if unchecked {
		return out, "Some of these are limited to groups this server cannot check for you; connecting one checks."
	}
	return out, ""
}
