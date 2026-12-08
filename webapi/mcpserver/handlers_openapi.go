package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/htcondor/golang-htcondor/webapi/openapispec"
)

// The REST API's OpenAPI document, served as resources in pieces an agent
// can afford to read: an index of every operation, and one path group at a
// time as a standalone OpenAPI document. The whole document is over half a
// megabyte.
//
// These describe the REST API, not this caller's permissions, so they are
// the same for every caller, in single-AP and multi-AP mode alike -- as
// /openapi.json is.

const (
	openAPIIndexURI         = "openapi://index"
	openAPIGroupURIPrefix   = "openapi://group/"
	openAPIGroupURITemplate = openAPIGroupURIPrefix + "{group}"
)

// ResourceTemplate is an MCP resource template.
type ResourceTemplate struct {
	URITemplate string `json:"uriTemplate"`
	Name        string `json:"name"`
	Description string `json:"description"`
	MimeType    string `json:"mimeType,omitempty"`
}

func openAPIIndexResource() Resource {
	return Resource{
		URI:  openAPIIndexURI,
		Name: "REST API index",
		Description: "Every REST API operation, one line each, grouped by the first segment " +
			"of its path. Read a group's full definitions at openapi://group/{group}.",
		MimeType: "text/markdown",
	}
}

func openAPIGroupTemplate() ResourceTemplate {
	return ResourceTemplate{
		URITemplate: openAPIGroupURITemplate,
		Name:        "REST API path group",
		Description: "One path group of the REST API as a standalone OpenAPI 3.0 document: " +
			"its paths, and the schemas and security schemes they use. " +
			"Groups: " + strings.Join(openapispec.Groups(), ", ") + ".",
		MimeType: "application/json",
	}
}

// handleListResourceTemplates answers resources/templates/list.
func (s *Server) handleListResourceTemplates(_ context.Context, _ json.RawMessage) interface{} {
	return map[string]interface{}{
		"resourceTemplates": []ResourceTemplate{openAPIGroupTemplate()},
	}
}

// readOpenAPI returns the text and MIME type of an openapi:// resource.
func (s *Server) readOpenAPI(uri string) (text, mimeType string, err error) {
	if uri == openAPIIndexURI {
		idx, err := openapispec.Index()
		if err != nil {
			return "", "", err
		}
		return idx, "text/markdown", nil
	}
	group, ok := strings.CutPrefix(uri, openAPIGroupURIPrefix)
	if !ok {
		return "", "", fmt.Errorf("unknown resource: %s; the OpenAPI resources are %s and %s",
			uri, openAPIIndexURI, openAPIGroupURITemplate)
	}
	var b []byte
	if s.openAPIOAuth2 != nil {
		b, err = openapispec.GroupWith(group, *s.openAPIOAuth2)
	} else {
		b, err = openapispec.Group(group)
	}
	if err != nil {
		return "", "", err
	}
	return string(b), "application/json", nil
}

// readOpenAPIResource serves an openapi:// resource on the built-in
// transport.
func (s *Server) readOpenAPIResource(uri string) (interface{}, error) {
	text, mimeType, err := s.readOpenAPI(uri)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"contents": []map[string]interface{}{{
			"uri":      uri,
			"mimeType": mimeType,
			"text":     text,
		}},
	}, nil
}

// addOpenAPIResources registers the resources on an SDK server.
func (s *Server) addOpenAPIResources(srv *mcp.Server) {
	idx := openAPIIndexResource()
	srv.AddResource(&mcp.Resource{
		URI:         idx.URI,
		Name:        idx.Name,
		Description: idx.Description,
		MIMEType:    idx.MimeType,
	}, s.sdkOpenAPIHandler)
	tmpl := openAPIGroupTemplate()
	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: tmpl.URITemplate,
		Name:        tmpl.Name,
		Description: tmpl.Description,
		MIMEType:    tmpl.MimeType,
	}, s.sdkOpenAPIHandler)
}

// sdkOpenAPIHandler reads an openapi:// resource for the SDK transport.
//
// An unknown group is an invalid-params error carrying the valid groups.
// The SDK's ResourceNotFoundError has a fixed message, which would drop
// the list a caller needs to correct the URI.
func (s *Server) sdkOpenAPIHandler(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	uri := req.Params.URI
	text, mimeType, err := s.readOpenAPI(uri)
	if err != nil {
		var unknown *openapispec.UnknownGroupError
		if errors.As(err, &unknown) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
		}
		return nil, err
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: mimeType, Text: text}},
	}, nil
}
