package httpserver

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/version"
	"github.com/htcondor/golang-htcondor/webapi/httpserver/webui"
	"github.com/htcondor/golang-htcondor/webapi/mcpserver"
)

// Discovery documents for the MCP endpoint: the MCP Server Card (an
// experimental MCP extension, github.com/modelcontextprotocol/ext-server-card)
// and the AI Catalog (v0.9 release candidate, ai-catalog.io/spec). Neither
// format is final; every value taken from the two specs is here.
const (
	// mcpServerCardPath is the card's location: the streamable HTTP
	// endpoint's URL plus "/server-card".
	mcpServerCardPath        = mcpPath + "/server-card"
	mcpServerCardSchema      = "https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json"
	mcpServerCardMediaType   = "application/mcp-server-card+json"
	mcpServerCardCacheHeader = "public, max-age=3600"
	mcpServerCardTitleMax    = 100
	mcpServerCardDescMax     = 100
	mcpServerCardNameMax     = 200
	mcpServerCardNameSuffix  = "/htcondor"

	aiCatalogPath        = "/.well-known/ai-catalog.json"
	aiCatalogMediaType   = "application/ai-catalog+json"
	aiCatalogSpecVersion = "0.9"
	aiCatalogCacheHeader = "public, max-age=300"

	discoveryAllowOrigin   = "*"
	discoveryAllowMethods  = "GET"
	discoveryAllowHeaders  = "Content-Type, If-None-Match"
	discoveryExposeHeaders = "ETag"
)

// mcpServerCardNamePattern is the card schema's pattern for name.
var mcpServerCardNamePattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)

// mcpServerCard is the card document. Auth is not described here: a client
// learns it from the endpoint's 401 and the protected-resource metadata.
type mcpServerCard struct {
	Schema      string                `json:"$schema"`
	Name        string                `json:"name"`
	Version     string                `json:"version"`
	Description string                `json:"description"`
	Title       string                `json:"title,omitempty"`
	WebsiteURL  string                `json:"websiteUrl,omitempty"`
	Remotes     []mcpServerCardRemote `json:"remotes,omitempty"`
}

type mcpServerCardRemote struct {
	Type                      string   `json:"type"`
	URL                       string   `json:"url"`
	SupportedProtocolVersions []string `json:"supportedProtocolVersions,omitempty"`
}

type aiCatalog struct {
	SpecVersion string           `json:"specVersion"`
	Host        *aiCatalogHost   `json:"host,omitempty"`
	Entries     []aiCatalogEntry `json:"entries"`
}

type aiCatalogHost struct {
	DisplayName string `json:"displayName"`
}

type aiCatalogEntry struct {
	Identifier string `json:"identifier"`
	Type       string `json:"type"`
	URL        string `json:"url"`
}

// setDiscoveryCORS sets the headers both documents carry on every response.
func setDiscoveryCORS(w http.ResponseWriter) {
	w.Header().Set("Access-Control-Allow-Origin", discoveryAllowOrigin)
	w.Header().Set("Access-Control-Allow-Methods", discoveryAllowMethods)
	w.Header().Set("Access-Control-Allow-Headers", discoveryAllowHeaders)
	w.Header().Set("Access-Control-Expose-Headers", discoveryExposeHeaders)
}

// handleMCPServerCard serves GET/HEAD/OPTIONS mcpServerCardPath.
func (h *Handler) handleMCPServerCard(w http.ResponseWriter, r *http.Request) {
	h.serveDiscoveryDocument(w, r, mcpServerCardMediaType, mcpServerCardCacheHeader, h.mcpServerCardFor(r))
}

// handleAICatalog serves GET/HEAD/OPTIONS aiCatalogPath.
func (h *Handler) handleAICatalog(w http.ResponseWriter, r *http.Request) {
	h.serveDiscoveryDocument(w, r, aiCatalogMediaType, aiCatalogCacheHeader, h.aiCatalogFor(r))
}

// serveDiscoveryDocument writes doc as JSON with a strong ETag over the
// body, answering If-None-Match with 304.
func (h *Handler) serveDiscoveryDocument(w http.ResponseWriter, r *http.Request, mediaType, cacheControl string, doc any) {
	setDiscoveryCORS(w)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	body, err := json.Marshal(doc)
	if err != nil {
		h.logger.Error(logging.DestinationHTTP, "Failed to encode a discovery document", "path", r.URL.Path, "error", err)
		h.writeError(w, http.StatusInternalServerError, "Failed to encode the document")
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControl)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}

// etagMatches applies If-None-Match's weak comparison (RFC 9110 13.1.2).
func etagMatches(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

// mcpServerCardFor builds the card for the URL this request reached.
func (h *Handler) mcpServerCardFor(r *http.Request) mcpServerCard {
	base := h.publicBaseURLFor(r)
	host, isIP := discoveryHost(base)
	card := mcpServerCard{
		Schema:      mcpServerCardSchema,
		Name:        mcpServerCardName(host, isIP),
		Version:     mcpServerCardVersion(version.Get().Version),
		Description: "Submit, monitor and manage HTCondor batch jobs on this access point.",
		Title:       "HTCondor access point " + h.scheddName,
		WebsiteURL:  base,
		Remotes: []mcpServerCardRemote{{
			Type:                      "streamable-http",
			URL:                       base + mcpPath,
			SupportedProtocolVersions: mcpserver.SupportedProtocolVersions(h.mcpUseSDK && h.mcpServer != nil),
		}},
	}
	if h.multi != nil {
		card.Description = "Submit, monitor and manage HTCondor batch jobs across several access points."
		card.Title = "HTCondor access points served by " + host
	}
	card.Title = truncateRunes(strings.TrimSpace(card.Title), mcpServerCardTitleMax)
	card.Description = truncateRunes(card.Description, mcpServerCardDescMax)
	return card
}

// aiCatalogFor lists this server's one MCP endpoint. The host is named by
// the site's configured name, else by the card's title.
func (h *Handler) aiCatalogFor(r *http.Request) aiCatalog {
	base := h.publicBaseURLFor(r)
	host, _ := discoveryHost(base)
	card := h.mcpServerCardFor(r)
	display := card.Title
	if h.branding != nil {
		if name := strings.TrimSpace(h.branding.current().SiteName); name != "" && name != webui.DefaultSiteName {
			display = name
		}
	}
	return aiCatalog{
		SpecVersion: aiCatalogSpecVersion,
		Host:        &aiCatalogHost{DisplayName: display},
		Entries: []aiCatalogEntry{{
			Identifier: "urn:air:" + host + ":htcondor:mcp",
			Type:       mcpServerCardMediaType,
			URL:        base + mcpServerCardPath,
		}},
	}
}

// discoveryHost is the public base URL's host name, lower-cased, without
// a port, and reduced to [a-z0-9.-]: an IPv6 literal's colons and any
// other character become '-'. isIP reports that the host was an IP
// address. "localhost" when there is no host.
func discoveryHost(base string) (host string, isIP bool) {
	u, err := url.Parse(base)
	if err != nil {
		return "localhost", false
	}
	raw := u.Hostname()
	_, ipErr := netip.ParseAddr(raw)
	isIP = ipErr == nil
	var b strings.Builder
	for _, c := range strings.Trim(strings.ToLower(raw), ".") {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '-':
			b.WriteRune(c)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "localhost", false
	}
	return b.String(), isIP
}

// mcpServerCardName is the host's DNS labels reversed plus "/htcondor":
// ap.example.org becomes org.example.ap/htcondor. An IP address is not
// reversed. Falls back to localhost/htcondor if the result would not
// match the schema.
func mcpServerCardName(host string, isIP bool) string {
	labels := slices.DeleteFunc(strings.Split(host, "."), func(l string) bool { return l == "" })
	if !isIP {
		slices.Reverse(labels)
	}
	namespace := strings.Join(labels, ".")
	if limit := mcpServerCardNameMax - len(mcpServerCardNameSuffix); len(namespace) > limit {
		namespace = strings.Trim(namespace[:limit], ".")
	}
	name := namespace + mcpServerCardNameSuffix
	if !mcpServerCardNamePattern.MatchString(name) {
		return "localhost" + mcpServerCardNameSuffix
	}
	return name
}

// mcpServerCardVersion is the server's version as the card wants it:
// without a leading "v" before a digit, and never empty.
func mcpServerCardVersion(v string) string {
	v = strings.TrimSpace(v)
	if len(v) > 1 && v[0] == 'v' && v[1] >= '0' && v[1] <= '9' {
		v = v[1:]
	}
	if v == "" {
		return "dev"
	}
	return v
}

// truncateRunes shortens s to at most n characters.
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
