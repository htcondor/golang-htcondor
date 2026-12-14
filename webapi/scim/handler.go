// Package scim serves SCIM 2.0 (RFC 7643, RFC 7644) over an access point's
// user and project records: a façade with no directory state of its own.
// Users are the schedd's owner records; Groups are the placementd's projects
// with the schedd project records of the same name. Reads prefer the
// htcondordb mirror of the records when it is fresh; writes go to the schedd
// and the placementd, and answer from a fresh read of them.
//
// htcondor-api mounts a Handler at /scim/v2/, supplying a Directory and an
// Authorizer.
package scim

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/audit"
)

// DefaultMaxResults is HTTP_API_SCIM_MAX_RESULTS's default.
const DefaultMaxResults = 200

// maxBodyBytes bounds a request body.
const maxBodyBytes = 1 << 20

// contentType is SCIM's media type.
const contentType = "application/scim+json"

// Caller is an authorized SCIM client on one request.
type Caller struct {
	// Holder is the person or service the credential acts for: an API
	// key's creator or an OAuth2 token's subject.
	Holder string
	// Credential names the credential: "apikey:<id>" or "oauth2:<client>".
	Credential string
	// Read and Write are the scopes it holds; Write includes Read.
	Read, Write bool
	// Constraint is whether it may use the constraint= extension: it
	// passed the administrator check on this request.
	Constraint bool
}

// Authorizer authenticates a request and decides what it may do. It runs on
// every request; a nil Caller with a nil error is never returned.
type Authorizer interface {
	Authorize(r *http.Request) (*Caller, *Error)
}

// Config configures a Handler.
type Config struct {
	Directory  Directory
	Authorizer Authorizer
	// BasePath is where the handler is mounted, e.g. "/scim/v2".
	BasePath string
	// BaseURL, when set, is the absolute URL BasePath is reached at, for
	// meta.location and Location; otherwise it is built from the request.
	BaseURL string
	// MaxResults is the largest page. Zero means DefaultMaxResults.
	MaxResults int
	// DocumentationURI is the ServiceProviderConfig's documentationUri.
	DocumentationURI string
	// Audit records each write.
	Audit audit.AppRecorder
	// Peer names a request's client for the audit record; nil uses the
	// connection's remote address.
	Peer func(r *http.Request) string
	// Log records a request line; a constraint read records the
	// expression with it. Nil logs nothing.
	Log func(r *http.Request, msg string, kv ...any)
	// Protected, when set, names accounts SCIM must not create, enable,
	// disable or delete: it returns why id is protected, or "".
	Protected func(ctx context.Context, id string) string
}

// Handler serves SCIM under Config.BasePath.
type Handler struct {
	dir        Directory
	auth       Authorizer
	base       string
	baseURL    string
	maxResults int
	docURI     string
	audit      audit.AppRecorder
	peer       func(r *http.Request) string
	log        func(r *http.Request, msg string, kv ...any)
	protected  func(ctx context.Context, id string) string
}

// NewHandler returns a SCIM handler.
func NewHandler(cfg Config) *Handler {
	h := &Handler{
		dir:        cfg.Directory,
		auth:       cfg.Authorizer,
		base:       strings.TrimSuffix(cfg.BasePath, "/"),
		baseURL:    strings.TrimSuffix(cfg.BaseURL, "/"),
		maxResults: cfg.MaxResults,
		docURI:     cfg.DocumentationURI,
		audit:      cfg.Audit,
		peer:       cfg.Peer,
		log:        cfg.Log,
		protected:  cfg.Protected,
	}
	if h.maxResults <= 0 {
		h.maxResults = DefaultMaxResults
	}
	if h.docURI == "" {
		h.docURI = DefaultDocumentationURI
	}
	if h.peer == nil {
		h.peer = func(r *http.Request) string { return r.RemoteAddr }
	}
	return h
}

type baseURLKey struct{}

// url is the absolute URL of path under the base.
func (h *Handler) url(path string) string {
	return h.baseURL + "/" + path
}

func (h *Handler) urlFor(r *http.Request, path string) string {
	if b, ok := r.Context().Value(baseURLKey{}).(string); ok {
		return b + "/" + path
	}
	return h.url(path)
}

func (h *Handler) requestBase(r *http.Request) string {
	if h.baseURL != "" {
		return h.baseURL
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p == "https" || p == "http" {
		scheme = p
	}
	return scheme + "://" + r.Host + h.base
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(context.WithValue(r.Context(), baseURLKey{}, h.requestBase(r)))
	rest := strings.TrimPrefix(r.URL.EscapedPath(), h.base)
	rest = strings.Trim(rest, "/")
	caller, aerr := h.auth.Authorize(r)
	if aerr != nil {
		h.writeError(w, aerr)
		return
	}
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	if !isRead {
		sw := &statusWriter{ResponseWriter: w}
		st := &requestState{}
		r = r.WithContext(context.WithValue(r.Context(), requestStateKey{}, st))
		w = sw
		defer h.recordRefusal(r, caller, rest, sw, st)
	}
	if !caller.Write && (!isRead || !caller.Read) {
		h.writeError(w, errorf(http.StatusForbidden, "", "this credential does not hold %s", map[bool]string{true: "scim:read", false: "scim:write"}[isRead]))
		return
	}
	segs := strings.Split(rest, "/")
	for i, s := range segs {
		u, err := url.PathUnescape(s)
		if err != nil {
			h.writeError(w, errorf(http.StatusNotFound, "", "no such endpoint"))
			return
		}
		segs[i] = u
	}
	switch {
	case rest == "ServiceProviderConfig":
		h.onlyGet(w, r, func() { h.writeJSON(w, http.StatusOK, h.withLocations(r, h.serviceProviderConfig())) })
	case segs[0] == "ResourceTypes":
		h.onlyGet(w, r, func() { h.serveResourceTypes(w, r, segs[1:]) })
	case segs[0] == "Schemas":
		h.onlyGet(w, r, func() { h.serveSchemas(w, r, segs[1:]) })
	case rest == "Bulk" || rest == "Me" || strings.HasPrefix(rest, "Me/") || rest == ".search" ||
		(len(segs) == 2 && segs[1] == ".search"):
		h.writeError(w, errorf(http.StatusNotImplemented, "", "/%s is not supported", rest))
	case segs[0] == "Users" && len(segs) <= 2:
		h.serveUsers(w, r, caller, segs[1:])
	case segs[0] == "Groups" && len(segs) <= 2:
		h.serveGroups(w, r, caller, segs[1:])
	default:
		h.writeError(w, errorf(http.StatusNotFound, "", "no such endpoint"))
	}
}

func (h *Handler) onlyGet(w http.ResponseWriter, r *http.Request, f func()) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w, "GET")
		return
	}
	f()
}

func (h *Handler) methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	h.writeError(w, errorf(http.StatusMethodNotAllowed, "", "method not allowed; use %s", allow))
}

func (h *Handler) serveResourceTypes(w http.ResponseWriter, r *http.Request, rest []string) {
	names := []string{"User"}
	if h.dir.GroupsServed(r.Context()) {
		names = append(names, "Group")
	}
	if len(rest) == 1 {
		if !slices.Contains(names, rest[0]) {
			h.writeError(w, errorf(http.StatusNotFound, "", "no resource type %q", rest[0]))
			return
		}
		h.writeJSON(w, http.StatusOK, h.withLocations(r, h.resourceType(rest[0])))
		return
	}
	var res []any
	for _, n := range names {
		res = append(res, h.withLocations(r, h.resourceType(n)))
	}
	h.writeList(w, res, len(res), 1)
}

func (h *Handler) serveSchemas(w http.ResponseWriter, r *http.Request, rest []string) {
	all := h.schemas(h.dir.GroupsServed(r.Context()))
	if len(rest) == 1 {
		for _, s := range all {
			if s["id"] == rest[0] {
				h.writeJSON(w, http.StatusOK, h.withLocations(r, s))
				return
			}
		}
		h.writeError(w, errorf(http.StatusNotFound, "", "no schema %q", rest[0]))
		return
	}
	var res []any
	for _, s := range all {
		res = append(res, h.withLocations(r, s))
	}
	h.writeList(w, res, len(res), 1)
}

// withLocations rewrites a discovery document's meta.location against the
// request's base URL.
func (h *Handler) withLocations(r *http.Request, doc map[string]any) map[string]any {
	meta, ok := doc["meta"].(map[string]any)
	if !ok {
		return doc
	}
	loc, _ := meta["location"].(string)
	m := map[string]any{}
	for k, v := range meta {
		m[k] = v
	}
	m["location"] = h.urlFor(r, strings.TrimPrefix(loc, h.baseURL+"/"))
	out := map[string]any{}
	for k, v := range doc {
		out[k] = v
	}
	out["meta"] = m
	return out
}

// --- responses -------------------------------------------------------------

func (h *Handler) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) writeError(w http.ResponseWriter, e *Error) {
	if sw, ok := w.(*statusWriter); ok {
		sw.err = e
	}
	if e.ETag != "" {
		w.Header().Set("ETag", e.ETag)
	}
	if e.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	}
	if e.Status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="scim"`)
	}
	body := map[string]any{
		"schemas": []any{SchemaError},
		"status":  strconv.Itoa(e.Status),
		"detail":  e.Detail,
	}
	if e.ScimType != "" {
		body["scimType"] = e.ScimType
	}
	h.writeJSON(w, e.Status, body)
}

func (h *Handler) writeList(w http.ResponseWriter, res []any, total, start int) {
	if res == nil {
		res = []any{}
	}
	h.writeJSON(w, http.StatusOK, map[string]any{
		"schemas":      []any{SchemaListResponse},
		"totalResults": total,
		"startIndex":   start,
		"itemsPerPage": len(res),
		"Resources":    res,
	})
}

// setReadHeaders sets Age for a mirror-served read, and a Warning when that
// mirror was past the tolerance.
func setReadHeaders(w http.ResponseWriter, info ReadInfo) {
	if !info.FromMirror {
		return
	}
	w.Header().Set("Age", strconv.FormatInt(info.Age, 10))
	if info.Stale {
		w.Header().Set("Warning", `110 - "Response is Stale"`)
	}
}

// noCache reports whether the client asked for the authoritative answer.
func noCache(r *http.Request) bool {
	for _, v := range r.Header.Values("Cache-Control") {
		for _, d := range strings.Split(v, ",") {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "no-cache" || d == "max-age=0" {
				return true
			}
		}
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Pragma")), "no-cache")
}

// withMeta adds meta to a representation, returning it and its ETag.
func (h *Handler) withMeta(r *http.Request, rep map[string]any, resourceType, id string) (map[string]any, string) {
	etag := computeETag(rep)
	meta := map[string]any{
		"resourceType": resourceType,
		"location":     h.urlFor(r, resourceType+"s/"+url.PathEscape(id)),
		"version":      etag,
	}
	// meta.created is the record's creation time, where it carries one.
	for _, schema := range []string{SchemaUserExtension, SchemaGroupExtension} {
		if ext, ok := rep[schema].(map[string]any); ok {
			if created, ok := ext["created"].(string); ok {
				meta["created"] = created
			}
		}
	}
	rep["meta"] = meta
	return rep, etag
}

// readBody decodes a JSON request body into a generic object.
func readBody(r *http.Request) (map[string]any, *Error) {
	if ct := r.Header.Get("Content-Type"); ct != "" {
		mt, _, err := mime.ParseMediaType(ct)
		if err != nil || (mt != contentType && mt != "application/json") {
			return nil, errorf(http.StatusUnsupportedMediaType, "", "the body must be %s or application/json", contentType)
		}
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "reading the body: %v", err)
	}
	if len(data) > maxBodyBytes {
		return nil, errorf(http.StatusRequestEntityTooLarge, "", "the body is larger than %d bytes", maxBodyBytes)
	}
	var body map[string]any
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, errorf(http.StatusBadRequest, ScimTypeInvalidSyntax, "the body is not a JSON object: %v", err)
	}
	return body, nil
}

// lookupKey finds an attribute in a SCIM object, case-insensitively.
func lookupKey(m map[string]any, key string) (any, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

// asBool reads a boolean; some clients send "True" and "False".
func asBool(v any, attr string) (bool, *Error) {
	switch b := v.(type) {
	case bool:
		return b, nil
	case string:
		switch strings.ToLower(b) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
	}
	return false, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be a boolean", attr)
}

// asString reads a string attribute and checks it can be stored.
func asString(v any, attr string) (string, *Error) {
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s must be a string", attr)
	}
	if err := checkFilterString(s); err != nil {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s %s", attr, err.Error())
	}
	if len(s) > 1024 {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s is longer than 1024 bytes", attr)
	}
	return s, nil
}

// nameRE is what a new account or project name may be: the characters an
// HTCondor owner name and a project name share.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

func checkName(v any, attr string) (string, *Error) {
	s, ok := v.(string)
	if !ok || s == "" {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue, "%s is required and must be a string", attr)
	}
	if !nameRE.MatchString(s) {
		return "", errorf(http.StatusBadRequest, ScimTypeInvalidValue,
			"%s %q is not a valid name: letters, digits, '.', '_' and '-', not starting with '.' or '-', at most 128", attr, s)
	}
	return s, nil
}

// --- list parameters --------------------------------------------------------

// listQuery reads filter, constraint, startIndex and count.
func (h *Handler) listQuery(r *http.Request, caller *Caller, spec *resourceSpec) (Query, int, int, bool, *Error) {
	params := r.URL.Query()
	var q Query
	if f := params.Get("filter"); f != "" {
		n, err := parseFilter(f, spec)
		if err != nil {
			return q, 0, 0, false, err
		}
		q.filter, q.Filter = n, toClassAd(n)
	}
	if c := params.Get("constraint"); c != "" {
		if !caller.Constraint {
			return q, 0, 0, false, errorf(http.StatusForbidden, "", "constraint is for administrators only")
		}
		text, err := parseConstraint(c)
		if err != nil {
			return q, 0, 0, false, err
		}
		q.Constraint = text
		if h.log != nil {
			h.log(r, "SCIM constraint read", "constraint", text, "holder", caller.Holder, "credential", caller.Credential)
		}
	}
	start := 1
	if s := params.Get("startIndex"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return q, 0, 0, false, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "startIndex must be an integer")
		}
		if n > 1 {
			start = n
		}
	}
	count, hasCount := h.maxResults, false
	if s := params.Get("count"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil {
			return q, 0, 0, false, errorf(http.StatusBadRequest, ScimTypeInvalidValue, "count must be an integer")
		}
		hasCount = true
		count = max(0, min(n, h.maxResults))
	}
	return q, start, count, hasCount, nil
}

// page slices a sorted result.
func (h *Handler) page(total, start, count int, hasCount bool) (lo, hi int, err *Error) {
	if !hasCount && start == 1 && total > h.maxResults {
		return 0, 0, errorf(http.StatusBadRequest, ScimTypeTooMany,
			"%d results match, more than the %d this server returns at once; page with startIndex and count", total, h.maxResults)
	}
	lo = min(start-1, total)
	hi = min(lo+count, total)
	return lo, hi, nil
}

// --- conditional requests ---------------------------------------------------

// checkIfMatch enforces If-Match against the current ETag.
func checkIfMatch(r *http.Request, current string) *Error {
	h := r.Header.Get("If-Match")
	if h == "" {
		return nil
	}
	if strongMatch(parseETagList(h), current) {
		return nil
	}
	return &Error{Status: http.StatusPreconditionFailed, Detail: "If-Match does not match the resource's current version", ETag: current}
}

func conditional(r *http.Request) bool { return r.Header.Get("If-Match") != "" }

// --- audit ----------------------------------------------------------------

type auditRecord struct {
	typ, op, target, reason string
	res                     WriteResult
	err                     *Error
}

func (h *Handler) record(r *http.Request, caller *Caller, a auditRecord) {
	if h.audit == nil {
		return
	}
	e := audit.NewAppEvent(a.typ, caller.Holder)
	e.Time = time.Now()
	e.Peer = h.peer(r)
	e.Target = a.target
	e.Subject = caller.Credential
	e.Outcome = audit.OutcomeSuccess
	details := map[string]any{"Op": a.op, "Credential": caller.Credential}
	if a.reason != "" {
		details["DisableReason"] = a.reason
	}
	if len(a.res.Members) > 0 {
		m := map[string]any{}
		for k, v := range a.res.Members {
			m[k] = v
		}
		details["APs"] = m
	}
	if len(a.res.Added) > 0 {
		details["Added"] = slices.Clone(a.res.Added)
	}
	if len(a.res.Removed) > 0 {
		details["Removed"] = slices.Clone(a.res.Removed)
	}
	if a.err != nil {
		e.Outcome = audit.OutcomeFailure
		if a.err.Status == http.StatusPreconditionFailed || a.err.Status == http.StatusForbidden {
			e.Outcome = audit.OutcomeDenied
		}
		e.Error = a.err.Detail
		e.Reason = strconv.Itoa(a.err.Status)
		if a.err.ScimType != "" {
			e.Reason += " " + a.err.ScimType
		}
	}
	e.Details = details
	if st, ok := r.Context().Value(requestStateKey{}).(*requestState); ok {
		st.recorded = true
	}
	h.audit.RecordApp(r.Context(), e)
}

// statusWriter remembers a write request's status and SCIM error.
type statusWriter struct {
	http.ResponseWriter
	status int
	err    *Error
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// requestState carries whether a write request was audited.
type requestState struct{ recorded bool }

type requestStateKey struct{}

// recordRefusal audits a write refused before it reached the directory:
// a bad body, a protected account, a read-only credential.
func (h *Handler) recordRefusal(r *http.Request, caller *Caller, rest string, w *statusWriter, st *requestState) {
	if st.recorded || w.status < 400 || h.audit == nil {
		return
	}
	segs := strings.SplitN(rest, "/", 2)
	typ := audit.AppSCIMUser
	switch segs[0] {
	case "Users":
	case "Groups":
		typ = audit.AppSCIMGroup
	default:
		return
	}
	target := ""
	if len(segs) == 2 {
		target, _ = url.PathUnescape(segs[1])
	}
	e := w.err
	if e == nil {
		e = &Error{Status: w.status, Detail: http.StatusText(w.status)}
	}
	h.record(r, caller, auditRecord{typ: typ, op: "refused", target: target, err: e})
}

// refuseProtected answers 403 for an account SCIM must not change.
func (h *Handler) refuseProtected(w http.ResponseWriter, r *http.Request, id string) bool {
	if h.protected == nil {
		return false
	}
	why := h.protected(r.Context(), id)
	if why == "" {
		return false
	}
	h.writeError(w, errorf(http.StatusForbidden, "", "account %q is protected: %s; SCIM does not create, enable, disable or delete it", id, why))
	return true
}

// errAs is asError, keeping a nil.
func errAs(err error) *Error {
	if err == nil {
		return nil
	}
	return asError(err)
}
