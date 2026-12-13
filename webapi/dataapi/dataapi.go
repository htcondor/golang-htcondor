// Package dataapi lists the data sources this server is configured with
// (HTTP_API_DATA_SOURCES) for an authenticated caller. It is what
// GET /api/v1/data and the list_data MCP tool both answer from.
//
// This server lists rather than the caller, so a browser page's
// Content-Security-Policy names no federation host. A source with no
// connector is listed anonymously, which restricts it to public data;
// one with a connector is listed with the caller's own token from it.
package dataapi

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/webapi/connectors"
	"github.com/htcondor/golang-htcondor/webapi/internal/usertemplate"
	"github.com/htcondor/golang-htcondor/webapi/ownerscope"
	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// Source is one data source as a caller sees it.
type Source struct {
	Name       string `json:"name"`
	Federation string `json:"federation"`
	// Root is the collection a listing starts at, for this caller.
	Root string `json:"root"`
	// List is where to list a collection in this source over HTTP.
	List string `json:"list"`
	// Connector is the account a listing uses the caller's token from;
	// empty for a source listed anonymously.
	Connector string `json:"connector,omitempty"`
	// Connected reports whether the caller has connected Connector.
	Connected bool `json:"connected,omitempty"`
	// Connect is where to connect it, while the caller has not.
	Connect string `json:"connect,omitempty"`
}

// Entry is one object or collection in a listing.
type Entry struct {
	pelican.Entry
	// URL names the object in a submit file, e.g. in transfer_input_files.
	URL string `json:"url"`
}

// Listing is a listing of one collection.
type Listing struct {
	Source  string  `json:"source"`
	Path    string  `json:"path"`
	Entries []Entry `json:"entries"`
}

// What a refused listing unwraps to, besides pelican.ErrNotFound and
// pelican.ErrNotPublic. Any other error is the federation failing.
var (
	// ErrNoCaller is a request with no authenticated caller.
	ErrNoCaller = errors.New("no authenticated caller")
	// ErrNoSource names a source that is not configured, or not usable.
	ErrNoSource = errors.New("no such data source")
	// ErrNotYours is a per-user source the caller has no area in.
	ErrNotYours = errors.New("no area in this data source")
	// ErrBadPath is a path that is not a collection under the root.
	ErrBadPath = errors.New("not a collection path under the root")
	// ErrNotConnected is a caller who has not connected the source's
	// connector, or may not use it.
	ErrNotConnected = errors.New("the data source's account is not connected")
	// ErrReconnect is a caller whose grant of the source's connector
	// the provider will no longer renew, so it has to be connected again.
	ErrReconnect = errors.New("the data source's account must be connected again")
	// ErrUnavailable is a source whose connector cannot be used: this
	// server's configuration, not the caller.
	ErrUnavailable = errors.New("the data source cannot be listed")
)

// Grants are the callers' connector grants, which a source with a
// connector is listed with.
type Grants interface {
	// Token is a current access token from actor's grant of the
	// connector. An error unwraps to ErrNotConnected when actor has not
	// connected it or may not use it, to ErrReconnect when the provider
	// will no longer renew actor's grant, and to ErrUnavailable when the
	// connector cannot be used at all.
	Token(ctx context.Context, actor string, connector connectors.ID) (string, error)
	// Connected reports whether actor holds a grant of the connector.
	Connected(ctx context.Context, actor string, connector connectors.ID) bool
	// ConnectURL is where a user connects the connector.
	ConnectURL(connector connectors.ID) string
}

// refusal is an error with its own message that unwraps to its kind.
type refusal struct {
	kind error
	msg  string
}

func (r *refusal) Error() string { return r.msg }
func (r *refusal) Unwrap() error { return r.kind }

// Refuse is an error saying msg that unwraps to kind, one of this
// package's errors, for a Grants implementation to return.
func Refuse(kind error, msg string) error { return &refusal{kind, msg} }

// ListTimeout bounds each request a listing makes. A listing is three
// requests to hosts this server does not run, made while somebody waits.
const ListTimeout = 15 * time.Second

// osdfFederation is the federation an osdf:// or stash:// URL names.
const osdfFederation = "osg-htc.org"

// resolvePath turns what a caller wrote into a path in federation:
//
//   - empty is root;
//   - pelican://<federation>/path, and osdf:///path or stash:///path
//     when federation is the OSDF, are the URLs a submit file uses;
//   - a path without a leading slash is relative to root;
//   - any other path is a path in the federation.
//
// Trailing slashes are dropped. It reports false for a URL that names
// another federation or another scheme; the caller still checks that the
// result is clean and under root.
func resolvePath(federation, root, raw string) (string, bool) {
	p := raw
	switch {
	case p == "":
		return root, true
	case strings.Contains(p, "://") || urlScheme(p):
		u, err := url.Parse(p)
		if err != nil || !strings.Contains(p, "://") || strings.ContainsAny(p, "?#") || u.User != nil {
			return "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "pelican":
			if !strings.EqualFold(u.Host, federation) {
				return "", false
			}
		case "osdf", "stash":
			if u.Host != "" || !strings.EqualFold(federation, osdfFederation) {
				return "", false
			}
		default:
			return "", false
		}
		p = u.Path
	case !strings.HasPrefix(p, "/"):
		p = strings.TrimSuffix(root, "/") + "/" + p
	}
	for len(p) > 1 && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	return p, true
}

// urlScheme reports a path that starts with a scheme resolvePath knows,
// however it goes on: osdf:/x is a malformed URL, not a relative path.
func urlScheme(p string) bool {
	lower := strings.ToLower(p)
	for _, scheme := range []string{"pelican:", "osdf:", "stash:"} {
		if strings.HasPrefix(lower, scheme) {
			return true
		}
	}
	return false
}

// ListPath is where a source's collections are listed over HTTP.
func ListPath(source string) string {
	return "/api/v1/data/" + url.PathEscape(source) + "/list"
}

// Service answers for the configured data sources.
type Service struct {
	// Sources returns the configured sources. It is called on every
	// request, so a reconfigure takes effect.
	Sources func() []connectors.DataSource
	// ForeignAccount reports a caller whose Owner is shared with a local
	// user of the same name: a placementd account outside UID_DOMAIN.
	// Such a caller gets no per-user root. Nil means there are none.
	ForeignAccount func(ctx context.Context, actor string) bool
	// Lister lists collections. Nil means one with ListTimeout, built on
	// first use; a test sets one that can reach its own federation.
	Lister *pelican.Lister
	// Grants supplies the tokens a source with a connector is listed
	// with. Nil makes every such source unavailable.
	Grants Grants

	listerOnce sync.Once
}

func (s *Service) lister() *pelican.Lister {
	s.listerOnce.Do(func() {
		if s.Lister == nil {
			s.Lister = pelican.New(ListTimeout)
		}
	})
	return s.Lister
}

// Usable are the configured sources that would work.
func (s *Service) Usable() []connectors.DataSource {
	if s == nil || s.Sources == nil {
		return nil
	}
	var out []connectors.DataSource
	for _, d := range s.Sources() {
		if len(d.Problems()) == 0 {
			out = append(out, d)
		}
	}
	return out
}

// Root is the collection actor may list from in d.
//
// A per-user root is filled with the caller's Owner, the bare local
// name, which is what a per-user area on this access point is named
// by. A placementd account outside UID_DOMAIN shares its Owner with a
// local user of the same name, so it gets no per-user root at all.
func (s *Service) Root(ctx context.Context, actor string, d connectors.DataSource) (string, error) {
	if usertemplate.PerUser(d.Root) && s.ForeignAccount != nil && s.ForeignAccount(ctx, actor) {
		return "", &refusal{ErrNotYours,
			fmt.Sprintf("the data source %q is per-user, and %s is not an account on this access point", d.Name, actor)}
	}
	root, err := d.RootFor(ownerscope.Owner(actor))
	if err != nil {
		return "", &refusal{ErrNotYours, err.Error()}
	}
	return root, nil
}

func caller(ctx context.Context) (string, error) {
	actor := htcondor.GetAuthenticatedUserFromContext(ctx)
	if actor == "" {
		return "", &refusal{ErrNoCaller, "no authenticated user"}
	}
	return actor, nil
}

// Available are the sources ctx's caller can list, each with the
// caller's own root. A per-user source the caller has no area in is
// left out.
func (s *Service) Available(ctx context.Context) ([]Source, error) {
	actor, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	out := []Source{}
	for _, d := range s.Usable() {
		root, err := s.Root(ctx, actor, d)
		if err != nil {
			continue
		}
		src := Source{Name: d.Name, Federation: d.Federation, Root: root, List: ListPath(d.Name)}
		if d.Connector != "" {
			id, err := connectors.ParseID(d.Connector)
			if err != nil || s.Grants == nil {
				continue
			}
			src.Connector = d.Connector
			src.Connected = s.Grants.Connected(ctx, actor, id)
			if !src.Connected {
				src.Connect = s.Grants.ConnectURL(id)
			}
		}
		out = append(out, src)
	}
	return out, nil
}

// token is what a listing of d sends: none for a source listed
// anonymously, else actor's token from its connector.
func (s *Service) token(ctx context.Context, actor string, d connectors.DataSource) (string, error) {
	if d.Connector == "" {
		return "", nil
	}
	id, err := connectors.ParseID(d.Connector)
	if err != nil || s.Grants == nil {
		return "", &refusal{ErrUnavailable, fmt.Sprintf(
			"the data source %q uses the connector %q, which this access point cannot use", d.Name, d.Connector)}
	}
	return s.Grants.Token(ctx, actor, id)
}

// List is what one collection of the source called name holds, for
// ctx's caller. objectPath defaults to the caller's root and must lie
// under it, so a source cannot be used to browse the rest of the
// federation.
func (s *Service) List(ctx context.Context, name, objectPath string) (Listing, error) {
	a, err := s.access(ctx, name, objectPath)
	if err != nil {
		return Listing{}, err
	}
	token, err := a.token(ctx)
	if err != nil {
		return Listing{}, err
	}
	entries, err := s.lister().ListWithToken(ctx, a.source.Federation, a.path, token)
	if err != nil {
		return Listing{}, a.refused(err, "list")
	}
	out := Listing{Source: name, Path: a.path, Entries: make([]Entry, 0, len(entries))}
	for _, e := range entries {
		out.Entries = append(out.Entries, Entry{Entry: e, URL: a.source.URL(e.Path)})
	}
	return out, nil
}

// access is a caller's use of one path in one source.
type access struct {
	s      *Service
	actor  string
	name   string
	source connectors.DataSource
	root   string
	path   string
}

// access checks that ctx's caller may use objectPath in the source
// called name: a path under the caller's root there, which an empty
// objectPath is.
func (s *Service) access(ctx context.Context, name, objectPath string) (*access, error) {
	actor, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	var source connectors.DataSource
	found := false
	for _, d := range s.Usable() {
		if d.Name == name {
			source, found = d, true
			break
		}
	}
	if !found {
		return nil, &refusal{ErrNoSource, fmt.Sprintf("no data source named %q", name)}
	}
	root, err := s.Root(ctx, actor, source)
	if err != nil {
		return nil, err
	}
	resolved, ok := resolvePath(source.Federation, root, objectPath)
	if !ok || !pelican.CleanPath(resolved) || !pelican.Within(root, resolved) {
		return nil, &refusal{ErrBadPath, fmt.Sprintf(
			"path must be under %s: a path in the federation, one relative to %s, "+
				"or a %s URL, written without '.', '..' or empty segments",
			root, root, source.ReferencePrefix())}
	}
	return &access{s: s, actor: actor, name: name, source: source, root: root, path: resolved}, nil
}

// token is the caller's token for the source, asked for each time, so
// a long download goes on with a renewed one.
func (a *access) token(ctx context.Context) (string, error) {
	return a.s.token(ctx, a.actor, a.source)
}

// refused words what the federation refused when asked to verb a.path:
// "list" or "read".
func (a *access) refused(err error, verb string) error {
	return a.refusedAt(err, verb, a.path)
}

func (a *access) refusedAt(err error, verb, objectPath string) error {
	switch {
	case errors.Is(err, pelican.ErrNotFound):
		return &refusal{err, fmt.Sprintf("%s does not exist in %s", objectPath, a.source.Federation)}
	case errors.Is(err, pelican.ErrNotPublic):
		return &refusal{err, fmt.Sprintf(
			"%s is not public; the data source %q reads only what anybody may read", objectPath, a.name)}
	case errors.Is(err, pelican.ErrDenied):
		return &refusal{err, fmt.Sprintf(
			"your %s account does not allow you to %s %s", a.source.Connector, verb, objectPath)}
	default:
		return fmt.Errorf("could not %s %s: %w", verb, objectPath, err)
	}
}
