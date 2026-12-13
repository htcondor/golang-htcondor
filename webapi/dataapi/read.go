package dataapi

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// ErrTooLarge is a collection with more in it than one archive holds.
var ErrTooLarge = errors.New("too much to put in one archive")

const (
	// MaxArchiveFiles bounds the objects in one archive.
	MaxArchiveFiles = 5000
	// maxArchiveCollections bounds the collections an archive lists to
	// find them, each one a listing of its own.
	maxArchiveCollections = 500
)

// Download is one object, open for reading. Close Body.
type Download struct {
	pelican.Entry
	Body io.ReadCloser
}

// Open opens the object at objectPath in the source called name, for
// ctx's caller, with the same rules as List for where it may be.
func (s *Service) Open(ctx context.Context, name, objectPath string) (*Download, error) {
	a, err := s.access(ctx, name, objectPath)
	if err != nil {
		return nil, err
	}
	token, err := a.token(ctx)
	if err != nil {
		return nil, err
	}
	entry, err := s.lister().StatWithToken(ctx, a.source.Federation, a.path, token)
	if err != nil {
		return nil, a.refused(err, "read")
	}
	if entry.Collection {
		return nil, &refusal{ErrBadPath, fmt.Sprintf(
			"%s is a collection; download it as an archive instead", a.path)}
	}
	obj, err := s.lister().OpenWithToken(ctx, a.source.Federation, a.path, token)
	if err != nil {
		return nil, a.refused(err, "read")
	}
	if obj.Size >= 0 {
		entry.Size = obj.Size
	}
	return &Download{Entry: entry, Body: obj.Body}, nil
}

// Archive is a collection's objects, found but not yet read.
type Archive struct {
	// Path is the collection's.
	Path string
	// Name is the collection's last segment, which every entry in the
	// archive is under.
	Name string
	// Files are its objects, at any depth.
	Files []pelican.Entry

	a *access
}

// Archive finds every object under the collection at objectPath in the
// source called name, for ctx's caller. Nothing is read until WriteZip,
// so a collection that cannot be listed is refused before anything has
// been sent.
func (s *Service) Archive(ctx context.Context, name, objectPath string) (*Archive, error) {
	a, err := s.access(ctx, name, objectPath)
	if err != nil {
		return nil, err
	}
	out := &Archive{Path: a.path, Name: path.Base(a.path), a: a}
	if a.path == "/" {
		out.Name = "root"
	}
	pending := []string{a.path}
	listed := 0
	for len(pending) > 0 {
		dir := pending[0]
		pending = pending[1:]
		if listed++; listed > maxArchiveCollections {
			return nil, &refusal{ErrTooLarge, fmt.Sprintf(
				"%s holds more than %d collections, which is more than one archive holds", a.path, maxArchiveCollections)}
		}
		token, err := a.token(ctx)
		if err != nil {
			return nil, err
		}
		entries, err := s.lister().ListWithToken(ctx, a.source.Federation, dir, token)
		if err != nil {
			return nil, a.refusedAt(err, "list", dir)
		}
		for _, e := range entries {
			if e.Collection {
				pending = append(pending, e.Path)
				continue
			}
			if len(out.Files) == MaxArchiveFiles {
				return nil, &refusal{ErrTooLarge, fmt.Sprintf(
					"%s holds more than %d objects, which is more than one archive holds", a.path, MaxArchiveFiles)}
			}
			out.Files = append(out.Files, e)
		}
	}
	return out, nil
}

// WriteZip writes the archive to w as a zip file, each object under
// Name and at its place below Path. An error part way leaves w holding
// a zip with no directory at its end, which no reader takes for whole.
func (ar *Archive) WriteZip(ctx context.Context, w io.Writer) error {
	zw := zip.NewWriter(w)
	for _, f := range ar.Files {
		rel := strings.TrimPrefix(f.Path, strings.TrimSuffix(ar.Path, "/")+"/")
		hdr := &zip.FileHeader{Name: ar.Name + "/" + rel, Method: zip.Deflate, Modified: f.Modified}
		if err := ar.copy(ctx, zw, hdr, f.Path); err != nil {
			return err
		}
	}
	return zw.Close()
}

func (ar *Archive) copy(ctx context.Context, zw *zip.Writer, hdr *zip.FileHeader, objectPath string) error {
	token, err := ar.a.token(ctx)
	if err != nil {
		return err
	}
	obj, err := ar.a.s.lister().OpenWithToken(ctx, ar.a.source.Federation, objectPath, token)
	if err != nil {
		return ar.a.refusedAt(err, "read", objectPath)
	}
	defer func() { _ = obj.Body.Close() }()
	dst, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, obj.Body); err != nil {
		return fmt.Errorf("could not read %s: %w", objectPath, err)
	}
	return nil
}
