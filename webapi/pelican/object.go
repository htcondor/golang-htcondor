package pelican

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// maxRedirects bounds the redirects an origin may send a read through.
const maxRedirects = 3

// StatWithToken is the entry for the object or collection at
// objectPath, from its origin, with token when it is not empty.
func (l *Lister) StatWithToken(ctx context.Context, federation, objectPath, token string) (Entry, error) {
	if !CleanPath(objectPath) {
		return Entry{}, fmt.Errorf("%q: %w", objectPath, ErrBadPath)
	}
	origin, err := l.origin(ctx, federation, objectPath)
	if err != nil {
		return Entry{}, err
	}
	all, err := l.propfindDepth(ctx, origin, token, "0")
	if err != nil {
		return Entry{}, err
	}
	for _, e := range all {
		if e.Path == objectPath {
			return e, nil
		}
	}
	return Entry{}, fmt.Errorf("the origin at %s did not describe %s", origin.Host, objectPath)
}

// Object is an object's content, open for reading. Close Body.
type Object struct {
	Body io.ReadCloser
	// Size is the length the origin gave, or -1 when it gave none.
	Size int64
}

// OpenWithToken opens the object at objectPath for reading, sending
// token, when it is not empty, to the origin the director names. It
// does not check that objectPath is an object: an origin answers a
// read of a collection with a page about it, so ask StatWithToken
// first.
//
// An origin may redirect the read within its own host, which is
// followed with the token. A redirect to another host is refused
// rather than followed, since the token would go with it.
func (l *Lister) OpenWithToken(ctx context.Context, federation, objectPath, token string) (*Object, error) {
	if !CleanPath(objectPath) {
		return nil, fmt.Errorf("%q: %w", objectPath, ErrBadPath)
	}
	u, err := l.origin(ctx, federation, objectPath)
	if err != nil {
		return nil, err
	}
	host := u.Host
	for range maxRedirects + 1 {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := l.reader.Do(req) //nolint:gosec // G704: URL from the federation's own director, public-address-only client
		if err != nil {
			return nil, fmt.Errorf("could not reach the origin at %s: %w", u.Host, err)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			return &Object{Body: resp.Body, Size: resp.ContentLength}, nil
		case http.StatusTemporaryRedirect, http.StatusFound, http.StatusMovedPermanently, http.StatusPermanentRedirect:
			_ = resp.Body.Close()
			next, err := resp.Location()
			if err != nil || next.Scheme != "https" || next.Host != host {
				return nil, fmt.Errorf("the origin at %s redirected %s to another host", host, objectPath)
			}
			u = next
			continue
		case http.StatusUnauthorized, http.StatusForbidden:
			_ = resp.Body.Close()
			if token != "" {
				return nil, ErrDenied
			}
			return nil, ErrNotPublic
		case http.StatusNotFound:
			_ = resp.Body.Close()
			return nil, ErrNotFound
		default:
			_ = resp.Body.Close()
			return nil, fmt.Errorf("the origin at %s answered %s", u.Host, resp.Status)
		}
	}
	return nil, fmt.Errorf("the origin at %s redirected %s more than %d times", host, objectPath, maxRedirects)
}

// origin is the URL of objectPath at the origin that holds it.
func (l *Lister) origin(ctx context.Context, federation, objectPath string) (*url.URL, error) {
	dir, err := l.director(ctx, federation)
	if err != nil {
		return nil, err
	}
	return l.resolve(ctx, dir, objectPath)
}
