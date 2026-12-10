package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// The data API over HTTP: GET /api/v1/data and
// GET /api/v1/data/{source}/list. The listing itself is dataapi's, which
// the list_data MCP tool answers from too.

// newDataService is the data API for this server's configuration.
func (s *Handler) newDataService() *dataapi.Service {
	return &dataapi.Service{
		Sources: func() []connectors.DataSource { return s.connectorConfig.DataSources() },
		ForeignAccount: func(ctx context.Context, actor string) bool {
			return s.placementOutsideUIDDomain(ctx, actor)
		},
		Grants: dataGrants{s},
	}
}

// dataCaller authenticates r, or answers and reports false.
func (s *Handler) dataCaller(w http.ResponseWriter, r *http.Request) (context.Context, bool) {
	ctx, needsRedirect, err := s.requireAuthentication(r)
	if err != nil {
		if needsRedirect {
			s.redirectToLogin(w, r)
			return nil, false
		}
		s.writeError(w, http.StatusUnauthorized, fmt.Sprintf("Authentication failed: %v", err))
		return nil, false
	}
	return ctx, true
}

// dataStatus is the HTTP status for a data API error.
func dataStatus(err error) int {
	switch {
	case errors.Is(err, dataapi.ErrNoCaller):
		return http.StatusUnauthorized
	case errors.Is(err, dataapi.ErrNoSource), errors.Is(err, pelican.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, dataapi.ErrNotYours), errors.Is(err, dataapi.ErrNotConnected), errors.Is(err, dataapi.ErrReconnect),
		errors.Is(err, pelican.ErrNotPublic), errors.Is(err, pelican.ErrDenied):
		return http.StatusForbidden
	case errors.Is(err, dataapi.ErrUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, dataapi.ErrBadPath):
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

// handleDataSources answers GET /api/v1/data: the sources the caller
// can list.
func (s *Handler) handleDataSources(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	ctx, ok := s.dataCaller(w, r)
	if !ok {
		return
	}
	out, err := s.data.Available(ctx)
	if err != nil {
		s.writeError(w, dataStatus(err), err.Error())
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}

// handleDataItem answers GET /api/v1/data/{source}/list?path=..., one
// collection's contents.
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
	ctx, ok := s.dataCaller(w, r)
	if !ok {
		return
	}
	out, err := s.data.List(ctx, name, r.URL.Query().Get("path"))
	if err != nil {
		status := dataStatus(err)
		if status == http.StatusBadGateway {
			s.logger.Info(logging.DestinationHTTP, "a data source could not list a collection",
				"source", name, "path", r.URL.Query().Get("path"), "error", err)
		}
		if errors.Is(err, dataapi.ErrReconnect) {
			s.writeReconnect(w, status, name, err)
			return
		}
		s.writeError(w, status, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, out)
}

// dataReconnect is a listing refused because the caller's grant has to
// be connected again: an error, with where to go to do it.
type dataReconnect struct {
	ErrorResponse
	Connector    string `json:"connector,omitempty"`
	ConnectURL   string `json:"connect_url,omitempty"`
	NeedsConsent bool   `json:"needs_consent"`
}

// writeReconnect answers a listing of source refused with ErrReconnect.
func (s *Handler) writeReconnect(w http.ResponseWriter, status int, source string, err error) {
	out := dataReconnect{
		ErrorResponse: ErrorResponse{Error: http.StatusText(status), Message: err.Error(), Code: status},
		NeedsConsent:  true,
	}
	for _, d := range s.data.Usable() {
		if d.Name != source || d.Connector == "" {
			continue
		}
		if id, perr := connectors.ParseID(d.Connector); perr == nil {
			out.Connector = id.String()
			out.ConnectURL = connectURL(id)
		}
	}
	s.writeJSON(w, status, out)
}
