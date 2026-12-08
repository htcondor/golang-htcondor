package httpserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/agentguide"
)

// Discovery documents: how a client that knows only this server's address
// finds the REST API and what to read about it.
//
//   - /.well-known/api-catalog (RFC 9727) is the machine-readable answer:
//     a linkset naming the API, its OpenAPI document, its documentation
//     and its health endpoint.
//   - /llms.txt is the answer for a language model: the same pointers,
//     followed by the guide the MCP server serves as its rest_api topic.
//
// Both are unauthenticated and readable cross-origin. They describe where
// things are, which /openapi.json and the OAuth2 metadata already say to
// anyone who asks.

const (
	apiCatalogPath = "/.well-known/api-catalog"
	llmsTxtPath    = "/llms.txt"

	// apiCatalogProfile is the profile RFC 9727 section 7.3 registers for
	// an API catalog linkset.
	apiCatalogProfile = "https://www.rfc-editor.org/info/rfc9727"

	// discoveryMaxAge is how long a cache may keep these documents. They
	// change only with the server's configuration.
	discoveryMaxAge = "public, max-age=300"
)

// apiCatalogLinkHeader is the Link header RFC 9727 section 2 requires on a
// HEAD of the catalog, and which any response may carry to advertise it.
var apiCatalogLinkHeader = fmt.Sprintf(`<%s>; rel="api-catalog"`, apiCatalogPath)

// linkTarget is one target in an RFC 9264 linkset.
type linkTarget struct {
	Href string `json:"href"`
	Type string `json:"type,omitempty"`
}

// apiCatalogContext is one linkset context: the API, anchored at its base
// URL, and the relations RFC 9727 appendix A.1 uses to describe it.
type apiCatalogContext struct {
	Anchor      string       `json:"anchor"`
	ServiceDesc []linkTarget `json:"service-desc"`
	ServiceDoc  []linkTarget `json:"service-doc"`
	Status      []linkTarget `json:"status"`
}

type apiCatalog struct {
	Linkset []apiCatalogContext `json:"linkset"`
}

// apiCatalogFor builds the catalog with absolute URLs under base.
func apiCatalogFor(base string) apiCatalog {
	return apiCatalog{Linkset: []apiCatalogContext{{
		Anchor: base + "/api/v1",
		ServiceDesc: []linkTarget{
			{Href: base + "/openapi.json", Type: "application/json"},
		},
		ServiceDoc: []linkTarget{
			{Href: base + "/docs", Type: "text/html"},
			{Href: base + llmsTxtPath, Type: "text/markdown"},
		},
		Status: []linkTarget{
			{Href: base + "/healthz", Type: "application/json"},
		},
	}}}
}

// discoveryMethodAllowed answers 405 for anything but GET and HEAD, and
// reports whether the request may proceed.
func (h *Handler) discoveryMethodAllowed(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	h.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	return false
}

// setDiscoveryHeaders sets what both documents share.
func setDiscoveryHeaders(w http.ResponseWriter, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", discoveryMaxAge)
	w.Header().Set("Link", apiCatalogLinkHeader)
}

// handleAPICatalog serves GET and HEAD /.well-known/api-catalog.
func (h *Handler) handleAPICatalog(w http.ResponseWriter, r *http.Request) {
	if !h.discoveryMethodAllowed(w, r) {
		return
	}
	setDiscoveryHeaders(w, fmt.Sprintf(`application/linkset+json; profile="%s"`, apiCatalogProfile))
	body, err := json.MarshalIndent(apiCatalogFor(h.publicBaseURLFor(r)), "", "  ")
	if err != nil {
		h.writeError(w, http.StatusInternalServerError, "Failed to encode the API catalog")
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(append(body, '\n'))
}

// handleLLMsTxt serves GET and HEAD /llms.txt.
func (h *Handler) handleLLMsTxt(w http.ResponseWriter, r *http.Request) {
	if !h.discoveryMethodAllowed(w, r) {
		return
	}
	setDiscoveryHeaders(w, "text/markdown; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(h.llmsTxt(h.publicBaseURLFor(r))))
}

// llmsTxt renders /llms.txt: a title and summary, links to the reference
// documents, then the REST API guide and the submit-file output rule.
func (h *Handler) llmsTxt(base string) string {
	var b strings.Builder
	if h.scheddName != "" {
		fmt.Fprintf(&b, "# HTCondor access point %s\n\n", h.scheddName)
	} else {
		b.WriteString("# HTCondor access point\n\n")
	}
	b.WriteString("> Submit batch jobs to an HTCondor pool, follow them, and collect their output, " +
		"through a REST API under /api/v1.\n\n")

	b.WriteString("## Reference\n\n")
	fmt.Fprintf(&b, "- [OpenAPI document](%s/openapi.json): every documented /api/v1 endpoint, "+
		"with parameters and response shapes\n", base)
	fmt.Fprintf(&b, "- [API documentation](%s/docs): the OpenAPI document as HTML\n", base)
	fmt.Fprintf(&b, "- [API catalog](%s%s): the same links as an RFC 9727 linkset\n", base, apiCatalogPath)
	if h.mcpEnabled {
		fmt.Fprintf(&b, "- [MCP endpoint](%s%s): this access point as MCP tools, "+
			"for an agent running jobs rather than writing a client\n", base, mcpPath)
	}
	b.WriteString("\n")

	b.WriteString(agentguide.RESTAPI())
	b.WriteString("\n")
	b.WriteString(agentguide.SubmitOutput())
	return b.String()
}
