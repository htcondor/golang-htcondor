package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/dataapi"
)

// list_data is GET /api/v1/data and /api/v1/data/{source}/list as one
// tool, so an agent can find a job's input files without submitting a
// job to run ls.

// listDataTool describes the list_data tool.
func listDataTool() Tool {
	return Tool{
		Name: "list_data",
		Description: "List data in this access point's data sources: collections in a Pelican federation such as the OSDF. " +
			"Use it to find input files instead of submitting a job to run ls. " +
			"Without source, names the sources you can list and your starting collection (root) in each. " +
			"With source, lists one collection: path defaults to your root and cannot go above it. " +
			"Each entry has its size, when it changed, whether it is a collection you can list in turn, " +
			"and its pelican:// URL, which goes into transfer_input_files as it is. " +
			"A source tied to an account (connector) is listed with the user's own token from it; " +
			"until they have connected that account, the answer says where they can connect it.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"source": map[string]interface{}{
					"type":        "string",
					"description": "A data source's name, from list_data called without one. Omit it to list the sources.",
				},
				"path": map[string]interface{}{
					"type": "string",
					"description": "The collection to list, under the source's root: a path such as an entry's path from a previous call, " +
						"a path relative to the root, or a pelican:// or osdf:/// URL such as an entry's url. Defaults to the root.",
				},
			},
		},
	}
}

// offersListData reports whether list_data belongs in the catalogue: a
// source is configured and would work.
func (s *Server) offersListData() bool {
	return s.data != nil && len(s.data.Usable()) > 0
}

// dataSourcesReport is list_data's answer without a source.
type dataSourcesReport struct {
	Sources []dataapi.Source `json:"sources"`
}

func (s *Server) toolListData(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if !s.offersListData() {
		return nil, fmt.Errorf("this access point has no data sources configured (HTTP_API_DATA_SOURCES)")
	}
	source := strings.TrimSpace(stringArg(args, "source"))
	if source == "" {
		if path := stringArg(args, "path"); path != "" {
			return nil, fmt.Errorf("path %q needs a source; call list_data without arguments to see the sources", path)
		}
		sources, err := s.data.Available(ctx)
		if err != nil {
			return nil, err
		}
		return structuredTextResult(renderDataSources(sources), dataSourcesReport{Sources: sources}), nil
	}
	listing, err := s.data.List(ctx, source, strings.TrimSpace(stringArg(args, "path")))
	if err != nil {
		return nil, err
	}
	return structuredTextResult(renderDataListing(listing), listing), nil
}

func renderDataSources(sources []dataapi.Source) string {
	if len(sources) == 0 {
		return "You have no data sources to list here."
	}
	var sb strings.Builder
	sb.WriteString("Data sources (pass one as source):\n")
	for _, d := range sources {
		fmt.Fprintf(&sb, "- %s: %s in the %s federation", d.Name, d.Root, d.Federation)
		switch {
		case d.Connector != "" && d.Connected:
			fmt.Fprintf(&sb, ", listed with your %s account", d.Connector)
		case d.Connector != "":
			fmt.Fprintf(&sb, "; needs your %s account, which you have not connected: connect it at %s", d.Connector, d.Connect)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

func renderDataListing(l dataapi.Listing) string {
	var sb strings.Builder
	if len(l.Entries) == 0 {
		fmt.Fprintf(&sb, "%s in %s is empty.\n", l.Path, l.Source)
		return sb.String()
	}
	fmt.Fprintf(&sb, "%s in %s (%d entries):\n", l.Path, l.Source, len(l.Entries))
	for _, e := range l.Entries {
		if e.Collection {
			fmt.Fprintf(&sb, "- %s/ (collection; list it with path %s)\n", e.Name, e.Path)
			continue
		}
		fmt.Fprintf(&sb, "- %s, %d bytes", e.Name, e.Size)
		if !e.Modified.IsZero() {
			fmt.Fprintf(&sb, ", changed %s", e.Modified.UTC().Format("2006-01-02 15:04 MST"))
		}
		fmt.Fprintf(&sb, ": %s\n", e.URL)
	}
	return sb.String()
}
