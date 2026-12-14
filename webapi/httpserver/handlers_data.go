package httpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/logging"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/dataapi"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
	"github.com/htcondor/golang-htcondor/webapi/shareurl"
)

// The data API over HTTP: GET /api/v1/data, and for one source
// GET /api/v1/data/{source}/list, .../object and .../archive. What they
// answer is dataapi's, which the list_data MCP tool answers from too.
// GET /api/v1/share/data serves the last two for a signed URL that
// create_data_download_url mints.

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
	case errors.Is(err, dataapi.ErrTooLarge):
		return http.StatusUnprocessableEntity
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

// handleDataItem answers GET /api/v1/data/{source}/{verb}?path=...:
// list for one collection's contents, object for one object's content,
// archive for everything under a collection, as a zip or a tar.gz.
func (s *Handler) handleDataItem(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/data/")
	name, verb, _ := strings.Cut(rest, "/")
	if name == "" || (verb != "list" && verb != "object" && verb != "archive") {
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
	objectPath := r.URL.Query().Get("path")
	switch verb {
	case "object":
		s.serveDataObject(ctx, w, name, objectPath)
	case "archive":
		s.serveDataArchive(ctx, w, name, objectPath, r.URL.Query().Get("format"))
	default:
		out, err := s.data.List(ctx, name, objectPath)
		if err != nil {
			s.writeDataError(w, name, objectPath, "list a collection", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, out)
	}
}

// writeDataError answers a data API request the source refused, or
// failed to do.
func (s *Handler) writeDataError(w http.ResponseWriter, name, objectPath, doing string, err error) {
	status := dataStatus(err)
	if status == http.StatusBadGateway {
		s.logger.Info(logging.DestinationHTTP, "a data source could not "+doing,
			"source", name, "path", objectPath, "error", err)
	}
	if errors.Is(err, dataapi.ErrReconnect) {
		s.writeReconnect(w, status, name, err)
		return
	}
	s.writeError(w, status, err.Error())
}

// setDownloadHeaders makes a response a download of filename that a
// browser saves and never renders: an object's content is the user's,
// and rendered here it would run with this server's origin.
func setDownloadHeaders(w http.ResponseWriter, contentType, filename string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	if disposition == "" {
		disposition = "attachment"
	}
	h.Set("Content-Disposition", disposition)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
}

// downloadStall is how long a download may go without writing before
// the connection is dropped.
const downloadStall = 2 * time.Minute

// progressWriter moves the response's write deadline on with every
// write, so a download outlasts the server's write timeout for as long
// as it is making progress and no longer.
type progressWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newProgressWriter(w http.ResponseWriter) *progressWriter {
	p := &progressWriter{w: w, rc: http.NewResponseController(w)}
	p.extend()
	return p
}

func (p *progressWriter) extend() { _ = p.rc.SetWriteDeadline(time.Now().Add(downloadStall)) }

func (p *progressWriter) Write(b []byte) (int, error) {
	p.extend()
	return p.w.Write(b)
}

// serveDataObject answers GET /api/v1/data/{source}/object?path=...,
// and a share URL for one object, as ctx's caller.
func (s *Handler) serveDataObject(ctx context.Context, w http.ResponseWriter, name, objectPath string) {
	obj, err := s.data.Open(ctx, name, objectPath)
	if err != nil {
		s.writeDataError(w, name, objectPath, "read an object", err)
		return
	}
	defer func() { _ = obj.Body.Close() }()
	setDownloadHeaders(w, "application/octet-stream", obj.Name)
	if obj.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	if !obj.Modified.IsZero() {
		w.Header().Set("Last-Modified", obj.Modified.UTC().Format(http.TimeFormat))
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(newProgressWriter(w), obj.Body); err != nil {
		s.logger.Info(logging.DestinationHTTP, "a data object download ended early",
			"source", name, "path", obj.Path, "error", err)
		// The status is sent; ending the connection is how the browser
		// learns the download is not whole.
		panic(http.ErrAbortHandler)
	}
}

// serveDataArchive answers GET /api/v1/data/{source}/archive?path=...,
// and a share URL for a collection, as ctx's caller, with format zip,
// the default, or tar.gz. A zip's objects are all found before it is
// sent, so it is bounded; a tar.gz is listed as it is written, and is
// not.
func (s *Handler) serveDataArchive(ctx context.Context, w http.ResponseWriter, name, objectPath, format string) {
	if format != "" && format != "zip" && format != "tar.gz" {
		s.writeError(w, http.StatusBadRequest, "format must be zip or tar.gz")
		return
	}
	// Moves the deadline on while the collection is listed, too.
	pw := newProgressWriter(w)
	ar, err := s.data.Archive(ctx, name, objectPath)
	if err != nil {
		s.writeDataError(w, name, objectPath, "list a collection to archive", err)
		return
	}
	if format == "tar.gz" {
		setDownloadHeaders(w, "application/gzip", ar.Name+".tar.gz")
		w.WriteHeader(http.StatusOK)
		err = ar.WriteTarGz(ctx, pw)
	} else {
		files, ferr := ar.Files(ctx)
		if ferr != nil {
			s.writeDataError(w, name, objectPath, "list a collection to archive", ferr)
			return
		}
		setDownloadHeaders(w, "application/zip", ar.Name+".zip")
		w.WriteHeader(http.StatusOK)
		err = ar.WriteZip(ctx, pw, files)
	}
	if err != nil {
		s.logger.Info(logging.DestinationHTTP, "a data archive download ended early",
			"source", name, "path", ar.Path, "format", format, "error", err)
		// The status is sent; ending the connection is how the browser
		// learns the download is not whole.
		panic(http.ErrAbortHandler)
	}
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

// handleSharedData handles GET /api/v1/share/data?t=<token>: the
// download a create_data_download_url token names, read as its owner.
//
// Possession of the URL is the only auth; any session cookie on the
// request is ignored. The token fixes the source, the path and the
// format, and nothing else in the request is read, so a holder cannot
// turn it to anything its owner did not ask for. The path goes through
// the same checks as an authenticated download, against the owner's
// root and with the owner's grant as they are now: a grant revoked
// since the URL was minted refuses it.
//
// HEAD is refused rather than answered: the body is an origin's read
// or a whole archive, which a HEAD would start only to throw away.
func (s *Handler) handleSharedData(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if s.shareSigner == nil {
		s.writeError(w, http.StatusNotImplemented, "Share URLs are not configured")
		return
	}
	tok := r.URL.Query().Get("t")
	if tok == "" {
		s.writeError(w, http.StatusBadRequest, "Missing token")
		return
	}
	payload, err := s.verifyShareToken(tok, shareurl.KindData)
	if err != nil {
		// Don't leak which check failed (signature vs expiry vs kind).
		s.logger.Info(logging.DestinationHTTP, "Data share token rejected", "error", err)
		s.writeError(w, http.StatusUnauthorized, "Invalid or expired token")
		return
	}

	// The owner is the data API's caller, named as an MCP bearer caller
	// is: by name, with a placementd account's own scope.
	ctx := htcondor.WithAuthenticatedUser(r.Context(), payload.Owner)
	ctx = s.withPlacementOwnerScope(ctx, nil, payload.Owner)
	if payload.Archive == "" {
		s.serveDataObject(ctx, w, payload.Source, payload.Path)
		return
	}
	s.serveDataArchive(ctx, w, payload.Source, payload.Path, payload.Archive)
}
