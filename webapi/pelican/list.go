// Package pelican lists collections in a Pelican federation, and reads
// objects from it, on a user's behalf.
//
// A request carries a token only when the caller gives one, and then
// only to the origin. A listing takes three requests, each to a host this server did not choose
// itself: the federation's discovery document names its director, the
// director redirects a PROPFIND to the origin holding the namespace,
// and the origin answers it. Every request therefore goes through a
// client that dials public addresses only, and the director's redirect
// is followed here, by hand, rather than by the HTTP client.
package pelican

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/internal/publicdial"
)

// Entry is one object or collection in a listing.
type Entry struct {
	// Name is the last element of Path.
	Name string `json:"name"`
	// Path is the object's path in the federation.
	Path string `json:"path"`
	// Collection reports a collection, which can itself be listed.
	Collection bool `json:"collection"`
	// Size is the object's length in bytes; 0 for a collection.
	Size int64 `json:"size"`
	// Modified is when the origin says the object last changed, and
	// the zero time when it does not say.
	Modified time.Time `json:"modified,omitzero"`
}

// URL is how a submit file names the object at objectPath in a
// federation: pelican://<federation><path>.
func URL(federation, objectPath string) string {
	return (&url.URL{Scheme: "pelican", Host: federation, Path: objectPath}).String()
}

var (
	// ErrNotFound is an object or collection the federation does not have.
	ErrNotFound = errors.New("no such object or collection")
	// ErrNotPublic is an object or collection that cannot be read without a token.
	ErrNotPublic = errors.New("not public")
	// ErrDenied is a request the token given does not allow.
	ErrDenied = errors.New("the token does not allow this")
	// ErrBadPath is an object path CleanPath refuses.
	ErrBadPath = errors.New("not a clean object path")
)

const (
	// maxListing bounds one PROPFIND response. A collection large
	// enough to exceed it is not one anybody browses on a submit page.
	maxListing = 8 << 20
	// maxDiscovery bounds the discovery document, which is a few
	// hundred bytes.
	maxDiscovery = 64 << 10
	// directorTTL is how long a federation's director is remembered.
	directorTTL = 15 * time.Minute
)

// Lister lists collections. The zero value is not usable; use New.
type Lister struct {
	client *http.Client
	// reader is client with no overall timeout, for reading an object,
	// which takes as long as the object is large.
	reader *http.Client
	now    func() time.Time

	mu        sync.Mutex
	directors map[string]director
}

type director struct {
	url     *url.URL
	fetched time.Time
}

// New returns a Lister that dials public addresses only.
func New(timeout time.Duration) *Lister {
	return NewWithClient(publicdial.Client(timeout))
}

// NewWithClient returns a Lister using client, for a test serving the
// federation from loopback. The client's redirect policy is replaced:
// a Lister follows the director's redirect itself.
func NewWithClient(client *http.Client) *Lister {
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	r := c
	r.Timeout = 0
	return &Lister{client: &c, reader: &r, now: time.Now, directors: map[string]director{}}
}

// List returns what the collection at objectPath holds, in the
// federation whose discovery host is federation, such as "osg-htc.org".
// The collection's own entry, which PROPFIND also returns, is not
// included, and neither is anything the origin names outside it.
func (l *Lister) List(ctx context.Context, federation, objectPath string) ([]Entry, error) {
	return l.ListWithToken(ctx, federation, objectPath, "")
}

// ListWithToken is List with a bearer token, for a collection that is
// not public. The token goes to the origin the director names, as a
// Pelican client sends it, and never to the discovery host or the
// director. An empty token lists anonymously.
func (l *Lister) ListWithToken(ctx context.Context, federation, objectPath, token string) ([]Entry, error) {
	if !CleanPath(objectPath) {
		return nil, fmt.Errorf("%q: %w", objectPath, ErrBadPath)
	}
	dir, err := l.director(ctx, federation)
	if err != nil {
		return nil, err
	}
	origin, err := l.resolve(ctx, dir, objectPath)
	if err != nil {
		return nil, err
	}
	all, err := l.propfindDepth(ctx, origin, token, "1")
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(all))
	for _, e := range all {
		if e.Path != objectPath && Within(objectPath, e.Path) {
			out = append(out, e)
		}
	}
	return out, nil
}

// director returns the federation's director endpoint, from its
// discovery document.
func (l *Lister) director(ctx context.Context, federation string) (*url.URL, error) {
	if err := CheckFederation(federation); err != nil {
		return nil, fmt.Errorf("federation %q: %w", federation, err)
	}
	l.mu.Lock()
	cached, ok := l.directors[federation]
	l.mu.Unlock()
	if ok && l.now().Sub(cached.fetched) < directorTTL {
		return cached.url, nil
	}

	discovery := &url.URL{Scheme: "https", Host: federation, Path: "/.well-known/pelican-configuration"}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discovery.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := l.client.Do(req) //nolint:gosec // G704: operator-configured federation, public-address-only client
	if err != nil {
		return nil, fmt.Errorf("could not reach the federation's discovery document at %s: %w", discovery, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the federation's discovery document at %s answered %s", discovery, resp.Status)
	}
	var doc struct {
		DirectorEndpoint string `json:"director_endpoint"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDiscovery)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("the federation's discovery document at %s is not JSON: %w", discovery, err)
	}
	u, err := httpsURL(doc.DirectorEndpoint)
	if err != nil {
		return nil, fmt.Errorf("the federation's discovery document names director %q: %w", doc.DirectorEndpoint, err)
	}

	l.mu.Lock()
	l.directors[federation] = director{url: u, fetched: l.now()}
	l.mu.Unlock()
	return u, nil
}

// resolve asks the director which origin holds objectPath.
func (l *Lister) resolve(ctx context.Context, dir *url.URL, objectPath string) (*url.URL, error) {
	target := dir.JoinPath(objectPath)
	resp, err := l.do(ctx, target, "", "1")
	if err != nil {
		return nil, fmt.Errorf("could not reach the federation's director: %w", err)
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTemporaryRedirect, http.StatusFound, http.StatusMovedPermanently, http.StatusPermanentRedirect:
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, fmt.Errorf("the federation's director answered %s for %s", resp.Status, objectPath)
	}
	loc, err := resp.Location()
	if err != nil {
		return nil, fmt.Errorf("the federation's director redirected %s nowhere: %w", objectPath, err)
	}
	if loc.Scheme != "https" || loc.Host == "" {
		return nil, fmt.Errorf("the federation's director redirected %s to %s, which is not an https URL", objectPath, loc.Redacted())
	}
	// The origin may serve the namespace under a prefix of its own, but
	// the object has to be the one asked for.
	p := loc.Path
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	if !CleanPath(p) || (objectPath != "/" && !strings.HasSuffix(p, objectPath)) {
		return nil, fmt.Errorf("the federation's director redirected %s to %s, which names another object", objectPath, loc.Redacted())
	}
	return loc, nil
}

// propfindDepth describes what is at u, and with depth "1" what a
// collection there holds, with token when it is not empty.
func (l *Lister) propfindDepth(ctx context.Context, u *url.URL, token, depth string) ([]Entry, error) {
	resp, err := l.do(ctx, u, token, depth)
	if err != nil {
		return nil, fmt.Errorf("could not reach the origin at %s: %w", u.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusMultiStatus, http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		if token != "" {
			return nil, ErrDenied
		}
		return nil, ErrNotPublic
	case http.StatusNotFound:
		return nil, ErrNotFound
	default:
		return nil, fmt.Errorf("the origin at %s answered %s", u.Host, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxListing+1))
	if err != nil {
		return nil, fmt.Errorf("reading the listing from %s: %w", u.Host, err)
	}
	if len(body) > maxListing {
		return nil, fmt.Errorf("the listing from %s is larger than %d bytes", u.Host, maxListing)
	}
	return parseMultistatus(body)
}

// do sends a PROPFIND with depth, carrying token when it is not empty.
func (l *Lister) do(ctx context.Context, u *url.URL, token, depth string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Depth", depth)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return l.client.Do(req) //nolint:gosec // G704: URL from the federation's own director, public-address-only client
}

// multistatus is the part of a WebDAV PROPFIND response a listing uses.
// Origins put the properties in the DAV: namespace under their own
// prefixes, which encoding/xml resolves.
type multistatus struct {
	Responses []struct {
		Href      string `xml:"DAV: href"`
		Propstats []struct {
			Status string `xml:"DAV: status"`
			Prop   struct {
				ContentLength string `xml:"DAV: getcontentlength"`
				LastModified  string `xml:"DAV: getlastmodified"`
				ResourceType  struct {
					Collection *struct{} `xml:"DAV: collection"`
				} `xml:"DAV: resourcetype"`
				IsCollection string `xml:"DAV: iscollection"`
			} `xml:"DAV: prop"`
		} `xml:"DAV: propstat"`
	} `xml:"DAV: response"`
}

func parseMultistatus(body []byte) ([]Entry, error) {
	var ms multistatus
	if err := xml.Unmarshal(body, &ms); err != nil {
		return nil, fmt.Errorf("the origin's listing is not a WebDAV multistatus document: %w", err)
	}
	out := make([]Entry, 0, len(ms.Responses))
	for _, r := range ms.Responses {
		p, ok := objectPath(r.Href)
		if !ok {
			continue
		}
		e := Entry{Name: path.Base(p), Path: p}
		for _, ps := range r.Propstats {
			if !strings.Contains(ps.Status, " 200 ") && ps.Status != "" {
				continue
			}
			prop := ps.Prop
			if n, err := strconv.ParseInt(strings.TrimSpace(prop.ContentLength), 10, 64); err == nil && n >= 0 {
				e.Size = n
			}
			if t, err := http.ParseTime(strings.TrimSpace(prop.LastModified)); err == nil {
				e.Modified = t.UTC()
			}
			e.Collection = prop.ResourceType.Collection != nil || strings.TrimSpace(prop.IsCollection) == "1"
		}
		if e.Collection {
			e.Size = 0
		}
		out = append(out, e)
	}
	return out, nil
}

// objectPath turns a response's href into the object path it names.
// WebDAV allows an absolute URL as well as a path, and escapes both; a
// collection's href may end in a slash. An href that does not come out
// as a clean path is dropped rather than passed to the page.
func objectPath(href string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(href))
	if err != nil {
		return "", false
	}
	p := u.Path
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	if !CleanPath(p) {
		return "", false
	}
	return p, true
}

// CleanPath reports whether p is an absolute object path written the
// one way this package writes it: no empty, "." or ".." segments, no
// trailing slash, and no control characters.
//
// It also refuses a segment that a server on the way could still read
// as "." or "..": one that is a dot segment once percent-decoded, once
// or more; with a backslash taken as a separator; with a ";" parameter
// dropped; or written with a lookalike dot. Percent-decoding a segment
// must not produce a control character either.
func CleanPath(p string) bool {
	if p == "" || p[0] != '/' || path.Clean(p) != p {
		return false
	}
	if hasControl(p) {
		return false
	}
	for _, segment := range strings.Split(p[1:], "/") {
		if readsAsDots(segment) {
			return false
		}
	}
	return true
}

// maxDecodes is how many times readsAsDots percent-decodes a segment;
// no server on a listing's way decodes more often than that.
const maxDecodes = 4

// readsAsDots reports a segment that some server could read as "." or
// "..", or as a name with a control character in it.
func readsAsDots(segment string) bool {
	for range maxDecodes + 1 {
		if hasControl(segment) {
			return true
		}
		for _, part := range strings.FieldsFunc(segment, func(r rune) bool { return r == '/' || r == '\\' }) {
			part, _, _ = strings.Cut(part, ";")
			part = lookalikeDots.Replace(part)
			if part == "." || part == ".." {
				return true
			}
		}
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == segment {
			return false
		}
		segment = decoded
	}
	return true
}

// lookalikeDots spells a dot the ways some servers fold into one: the
// fullwidth and one-dot-leader characters, and an overlong UTF-8 dot.
var lookalikeDots = strings.NewReplacer("\uff0e", ".", "\u2024", ".", "\xc0\xae", ".")

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// Within reports whether p is root or inside it. Either one not clean
// is not within anything.
func Within(root, p string) bool {
	if !CleanPath(root) || !CleanPath(p) {
		return false
	}
	return root == "/" || p == root || strings.HasPrefix(p, root+"/")
}

// CheckFederation accepts a federation's discovery host: a bare host or
// host:port, such as osg-htc.org.
func CheckFederation(h string) error {
	if h == "" {
		return errors.New("is empty")
	}
	host := h
	if strings.Contains(h, ":") {
		var port string
		var err error
		if host, port, err = net.SplitHostPort(h); err != nil {
			return fmt.Errorf("is not a host or host:port: %w", err)
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("has port %q, which is not a port number", port)
		}
	}
	u, err := url.Parse("https://" + h)
	if err != nil || u.Host != h || host == "" || u.Path != "" {
		return errors.New("is not a host or host:port")
	}
	return nil
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("not an https URL")
	}
	return u, nil
}
