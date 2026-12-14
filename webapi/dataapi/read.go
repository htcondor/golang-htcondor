package dataapi

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/htcondor/golang-htcondor/webapi/pelican"
)

// ErrTooLarge is a collection with more in it than one zip holds.
var ErrTooLarge = errors.New("too much to put in one zip")

const (
	// MaxArchiveFiles bounds the objects in one zip: they are all
	// found before the first is sent, and its directory names each.
	MaxArchiveFiles = 5000
	// maxArchiveCollections bounds the collections a zip lists to find
	// them, each one a listing of its own, all before anything is sent.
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

// Check is whether ctx's caller can download objectPath in the source
// called name: as one object, or with collection as everything under a
// collection. It asks the origin about objectPath alone, reading and
// listing nothing, so a URL for a download can be refused when it is
// asked for rather than when it is used. The entry's Path is the path
// objectPath resolves to.
func (s *Service) Check(ctx context.Context, name, objectPath string, collection bool) (pelican.Entry, error) {
	a, err := s.access(ctx, name, objectPath)
	if err != nil {
		return pelican.Entry{}, err
	}
	token, err := a.token(ctx)
	if err != nil {
		return pelican.Entry{}, err
	}
	verb := "read"
	if collection {
		verb = "list"
	}
	entry, err := s.lister().StatWithToken(ctx, a.source.Federation, a.path, token)
	if err != nil {
		return pelican.Entry{}, a.refused(err, verb)
	}
	switch {
	case entry.Collection && !collection:
		return pelican.Entry{}, &refusal{ErrBadPath, fmt.Sprintf(
			"%s is a collection; download it as an archive instead", a.path)}
	case !entry.Collection && collection:
		return pelican.Entry{}, &refusal{ErrBadPath, fmt.Sprintf(
			"%s is an object, not a collection; download it as one object instead", a.path)}
	}
	return entry, nil
}

// Archive is a collection, listed but none of its objects read yet.
type Archive struct {
	// Path is the collection's.
	Path string
	// Name is the collection's last segment, which every entry in the
	// archive is under.
	Name string

	top []pelican.Entry
	a   *access
}

// Archive lists the collection at objectPath in the source called name,
// for ctx's caller, so a collection that cannot be listed is refused
// before anything has been sent. What is under it is listed as it is
// written.
func (s *Service) Archive(ctx context.Context, name, objectPath string) (*Archive, error) {
	a, err := s.access(ctx, name, objectPath)
	if err != nil {
		return nil, err
	}
	token, err := a.token(ctx)
	if err != nil {
		return nil, err
	}
	top, err := s.lister().ListWithToken(ctx, a.source.Federation, a.path, token)
	if err != nil {
		return nil, a.refusedAt(err, "list", a.path)
	}
	out := &Archive{Path: a.path, Name: path.Base(a.path), top: top, a: a}
	if a.path == "/" {
		out.Name = "root"
	}
	return out, nil
}

// walk calls fn for everything under the collection, depth first, a
// collection before what it holds. Each collection is listed when the
// walk reaches it, so what is held at once is one listing per level.
func (ar *Archive) walk(ctx context.Context, fn func(pelican.Entry) error) error {
	stack := [][]pelican.Entry{ar.top}
	for len(stack) > 0 {
		level := stack[len(stack)-1]
		if len(level) == 0 {
			stack = stack[:len(stack)-1]
			continue
		}
		e := level[0]
		stack[len(stack)-1] = level[1:]
		if err := fn(e); err != nil {
			return err
		}
		if !e.Collection {
			continue
		}
		token, err := ar.a.token(ctx)
		if err != nil {
			return err
		}
		entries, err := ar.a.s.lister().ListWithToken(ctx, ar.a.source.Federation, e.Path, token)
		if err != nil {
			return ar.a.refusedAt(err, "list", e.Path)
		}
		stack = append(stack, entries)
	}
	return nil
}

// entryName is where the object or collection at objectPath goes in
// the archive.
func (ar *Archive) entryName(objectPath string) string {
	return ar.Name + "/" + strings.TrimPrefix(objectPath, strings.TrimSuffix(ar.Path, "/")+"/")
}

// Files is every object under the collection, for a zip, which names
// them all in a directory at its end. It is refused with ErrTooLarge
// past MaxArchiveFiles objects or maxArchiveCollections collections.
func (ar *Archive) Files(ctx context.Context) ([]pelican.Entry, error) {
	var files []pelican.Entry
	collections := 1
	err := ar.walk(ctx, func(e pelican.Entry) error {
		if e.Collection {
			if collections++; collections > maxArchiveCollections {
				return &refusal{ErrTooLarge, fmt.Sprintf(
					"%s holds more than %d collections, which is more than one zip holds; download it as a tar.gz instead", ar.Path, maxArchiveCollections)}
			}
			return nil
		}
		if len(files) == MaxArchiveFiles {
			return &refusal{ErrTooLarge, fmt.Sprintf(
				"%s holds more than %d objects, which is more than one zip holds; download it as a tar.gz instead", ar.Path, MaxArchiveFiles)}
		}
		files = append(files, e)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// WriteZip writes files, from Files, to w as a zip. An error part way
// leaves w holding a zip with no directory at its end, which no reader
// takes for whole.
func (ar *Archive) WriteZip(ctx context.Context, w io.Writer, files []pelican.Entry) error {
	zw := zip.NewWriter(w)
	for _, f := range files {
		hdr := &zip.FileHeader{Name: ar.entryName(f.Path), Method: zip.Deflate, Modified: f.Modified}
		if err := ar.copyZip(ctx, zw, hdr, f.Path); err != nil {
			return err
		}
	}
	return zw.Close()
}

func (ar *Archive) copyZip(ctx context.Context, zw *zip.Writer, hdr *zip.FileHeader, objectPath string) error {
	obj, err := ar.open(ctx, objectPath)
	if err != nil {
		return err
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

// WriteTarGz writes everything under the collection to w as a gzipped
// tar, listing each collection as it gets to it, with no bound on how
// much. An error part way leaves w holding a tar with no end, which
// tar reports.
func (ar *Archive) WriteTarGz(ctx context.Context, w io.Writer) error {
	gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(tarDir(ar.Name+"/", time.Time{})); err != nil {
		return err
	}
	err = ar.walk(ctx, func(e pelican.Entry) error {
		if e.Collection {
			return tw.WriteHeader(tarDir(ar.entryName(e.Path)+"/", e.Modified))
		}
		return ar.copyTar(ctx, tw, e)
	})
	if err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func tarDir(name string, modified time.Time) *tar.Header {
	return &tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755, ModTime: tarTime(modified)}
}

// tarTime is modified, or now where the origin gave no time: a tar
// header has no way to say there is none.
func tarTime(modified time.Time) time.Time {
	if modified.IsZero() {
		return time.Now()
	}
	return modified
}

// copyTar writes the object e to tw. A tar header gives the size before
// the content, so an object whose size is not known, or whose content
// is not that size, is an error.
func (ar *Archive) copyTar(ctx context.Context, tw *tar.Writer, e pelican.Entry) error {
	obj, err := ar.open(ctx, e.Path)
	if err != nil {
		return err
	}
	defer func() { _ = obj.Body.Close() }()
	size := obj.Size
	if size < 0 {
		size = e.Size
	}
	if size < 0 {
		return fmt.Errorf("could not read %s: its size is not known", e.Path)
	}
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: ar.entryName(e.Path), Mode: 0o644, Size: size, ModTime: tarTime(e.Modified)}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	n, err := io.Copy(tw, obj.Body)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", e.Path, err)
	}
	if n != size {
		return fmt.Errorf("could not read %s: it is %d bytes, not the %d it was", e.Path, n, size)
	}
	return nil
}

func (ar *Archive) open(ctx context.Context, objectPath string) (*pelican.Object, error) {
	token, err := ar.a.token(ctx)
	if err != nil {
		return nil, err
	}
	obj, err := ar.a.s.lister().OpenWithToken(ctx, ar.a.source.Federation, objectPath, token)
	if err != nil {
		return nil, ar.a.refusedAt(err, "read", objectPath)
	}
	return obj, nil
}
