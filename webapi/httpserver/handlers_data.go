package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/internal/usertemplate"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// The data API: collections in a Pelican federation that this server
// lists for its users, configured by HTTP_API_DATA_SOURCES.
//
// This server lists rather than the caller, so a browser page's
// Content-Security-Policy names no federation host. A listing carries
// no credential: the federation is asked anonymously, which is what
// restricts a source to public data.

// DataSourceInfo is one data source as a caller sees it.
type DataSourceInfo struct {
	Name       string `json:"name"`
	Federation string `json:"federation"`
	// Root is the collection a listing starts at, for this caller.
	Root string `json:"root"`
	// List is where to list a collection in this source.
	List string `json:"list"`
}

// DataEntry is one object or collection in a listing.
type DataEntry struct {
	pelican.Entry
	// URL names the object in a submit file, e.g. in transfer_input_files.
	URL string `json:"url"`
}

// DataListing is a listing of one collection.
type DataListing struct {
	Source  string      `json:"source"`
	Path    string      `json:"path"`
	Entries []DataEntry `json:"entries"`
}

// dataListPath is where a source's collections are listed.
func dataListPath(source string) string {
	return "/api/v1/data/" + url.PathEscape(source) + "/list"
}

// dataCaller authenticates r and names its caller, or answers and
// reports false.
func (s *Handler) dataCaller(w http.ResponseWriter, r *http.Request) (context.Context, string, bool) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return nil, "", false
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return nil, "", false
	}
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		s.writeError(w, http.StatusUnauthorized, "no authenticated user")
		return nil, "", false
	}
	return ctx, actor, true
}

// dataRoot is the collection actor may list from in d.
//
// A per-user root is filled with the caller's Owner, the bare local
// name, which is what a per-user area on this access point is named
// by. A placementd account outside UID_DOMAIN shares its Owner with a
// local user of the same name, so it gets no per-user root at all.
func (s *Handler) dataRoot(ctx context.Context, actor string, d connectors.DataSource) (string, error) {
	if usertemplate.PerUser(d.Root) && s.placementOutsideUIDDomain(ctx, actor) {
		return "", fmt.Errorf("the data source %q is per-user, and %s is not an account on this access point", d.Name, actor)
	}
	return d.RootFor(ownerFromActor(actor))
}

// usableDataSources are the configured sources that would work.
func (s *Handler) usableDataSources() []connectors.DataSource {
	var out []connectors.DataSource
	for _, d := range s.connectorConfig.DataSources() {
		if len(d.Problems()) == 0 {
			out = append(out, d)
		}
	}
	return out
}

// handleDataSources answers GET /api/v1/data: the sources the caller
// can list.
func (s *Handler) handleDataSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, actor, ok := s.dataCaller(w, r)
	if !ok {
		return
	}
	out := []DataSourceInfo{}
	for _, d := range s.usableDataSources() {
		root, err := s.dataRoot(ctx, actor, d)
		if err != nil {
			// A per-user root this caller's name cannot fill is not
			// theirs to list.
			continue
		}
		out = append(out, DataSourceInfo{Name: d.Name, Federation: d.Federation, Root: root, List: dataListPath(d.Name)})
	}
	s.writeJSON(w, http.StatusOK, out)
}

// pelicanListTimeout bounds each request a listing makes. A listing is
// three requests to hosts this server does not run, made while somebody
// waits.
const pelicanListTimeout = 15 * time.Second

func (s *Handler) publicLister() *pelican.Lister {
	s.pelicanListerOnce.Do(func() {
		if s.pelicanLister == nil {
			s.pelicanLister = pelican.New(pelicanListTimeout)
		}
	})
	return s.pelicanLister
}

// handleDataItem answers GET /api/v1/data/{source}/list?path=..., one
// collection's contents. path defaults to the source's root, and must
// lie under it, so the endpoint cannot be used to browse the rest of
// the federation.
func (s *Handler) handleDataItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/data/")
	name, verb, _ := strings.Cut(rest, "/")
	if verb != "list" || name == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, actor, ok := s.dataCaller(w, r)
	if !ok {
		return
	}

	var source connectors.DataSource
	found := false
	for _, d := range s.usableDataSources() {
		if d.Name == name {
			source, found = d, true
			break
		}
	}
	if !found {
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("no data source named %q", name))
		return
	}
	root, err := s.dataRoot(ctx, actor, source)
	if err != nil {
		s.writeError(w, http.StatusForbidden, err.Error())
		return
	}

	objectPath := r.URL.Query().Get("path")
	if objectPath == "" {
		objectPath = root
	}
	if !pelican.CleanPath(objectPath) || !pelican.Within(root, objectPath) {
		s.writeError(w, http.StatusBadRequest,
			fmt.Sprintf("path must be a collection under %s, written without '.', '..', empty segments or a trailing slash", root))
		return
	}

	entries, err := s.publicLister().List(r.Context(), source.Federation, objectPath)
	switch {
	case errors.Is(err, pelican.ErrNotFound):
		s.writeError(w, http.StatusNotFound, fmt.Sprintf("%s does not exist in %s", objectPath, source.Federation))
		return
	case errors.Is(err, pelican.ErrNotPublic):
		s.writeError(w, http.StatusForbidden,
			fmt.Sprintf("%s is not public; the data source %q lists only collections anybody may read", objectPath, name))
		return
	case err != nil:
		s.logger.Info(logging.DestinationHTTP, "a data source could not list a collection",
			"source", name, "path", objectPath, "error", err)
		s.writeError(w, http.StatusBadGateway, "could not list "+objectPath+": "+err.Error())
		return
	}

	out := DataListing{Source: name, Path: objectPath, Entries: make([]DataEntry, 0, len(entries))}
	for _, e := range entries {
		out.Entries = append(out.Entries, DataEntry{Entry: e, URL: source.URL(e.Path)})
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, out)
}
