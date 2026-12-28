package sandbox

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/PelicanPlatform/classad/classad"
	"github.com/htcondor/golang-htcondor/droppriv"
	"github.com/htcondor/golang-htcondor/internal/nullfile"
)

// ErrNotOwner is returned by CreateOutputSandboxTar when it cannot read
// files as the job's owner: the droppriv manager is disabled and this
// process runs as some other account.
var ErrNotOwner = errors.New("sandbox: cannot read files as the job's owner")

// CreateOutputSandboxTar writes a tarball of a finished job's output
// files as they now sit on disk, for a job whose output went back to its
// submit directory rather than to the schedd's spool.
//
// It reads the files from where the shadow put them:
//   - each TransferOutput entry under its transferred name -- the base
//     name, or the relative path when PreserveRelativePaths is set --
//     placed in Iwd, or wherever TransferOutputRemaps sends that name;
//     an entry that is a directory is included with its contents
//   - Out and Err, unless they are the null file or TransferOut /
//     TransferErr is false
//   - with no TransferOutput, the files named in SpooledOutputFiles,
//     handled the same way: the starter records there what its final
//     output transfer sent, for every job and not only spooled ones
//   - with neither, the remap targets that exist, since the names of the
//     other files the job wrote back are not in the ad
//
// Entries remapped to a URL went elsewhere and are left out, as are
// files that do not exist (a job may finish without writing an output
// it lists, or its output may since have been removed).
//
// A file under Iwd is named in the tarball by its path relative to Iwd,
// which is where ExtractOutputSandbox would put it back; one outside
// Iwd is named by its base name. When two files would share a name the
// first is kept.
//
// Files are read only as the job's owner: through an enabled droppriv
// manager, or by a process already running as that account. Otherwise
// the call returns ErrNotOwner before reading anything. Deciding that
// the requester may see this job's output is the caller's job.
func CreateOutputSandboxTar(ctx context.Context, jobAd *classad.ClassAd, w io.Writer) (err error) {
	iwd, ok := classad.GetAs[string](jobAd, "Iwd")
	if !ok || iwd == "" {
		return fmt.Errorf("iwd is not a string in job ad")
	}
	if !filepath.IsAbs(iwd) {
		return fmt.Errorf("iwd %q is not an absolute path", iwd)
	}

	userName, err := getSandboxUser(jobAd)
	if err != nil {
		return err
	}
	mgr := droppriv.DefaultManager()
	if !writesAsOwner(mgr, userName) {
		return fmt.Errorf("%w %q", ErrNotOwner, userName)
	}

	tw := tar.NewWriter(w)
	defer func() {
		if cerr := tw.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}()

	r := &outputReader{
		ctx:      ctx,
		tw:       tw,
		mgr:      mgr,
		userName: userName,
		iwd:      filepath.Clean(iwd),
		seen:     make(map[string]bool),
	}
	for _, p := range outputPaths(jobAd, r.iwd) {
		if err := r.add(p); err != nil {
			return err
		}
	}
	return nil
}

// outputPaths lists, in order, the absolute paths where the job ad says
// its output files were written back.
func outputPaths(jobAd *classad.ClassAd, iwd string) []string {
	var remaps []remap
	for _, attr := range []string{"TransferOutputRemaps", "SUBMIT_TransferOutputRemaps"} {
		s, ok := classad.GetAs[string](jobAd, attr)
		if !ok || s == "" {
			continue
		}
		remaps = parseRemaps(strings.Trim(s, "\""))
		break
	}
	preserve, _ := classad.GetAs[bool](jobAd, "PreserveRelativePaths")

	var paths []string
	place := func(p string) {
		if p == "" || isURL(p) {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(iwd, p)
		}
		paths = append(paths, filepath.Clean(p))
	}

	for _, s := range []struct{ path, transfer string }{{"Out", "TransferOut"}, {"Err", "TransferErr"}} {
		p, ok := classad.GetAs[string](jobAd, s.path)
		if !ok || p == "" || nullfile.Is(p) {
			continue
		}
		if t, ok := classad.GetAs[bool](jobAd, s.transfer); ok && !t {
			continue
		}
		place(p)
	}

	// The transferred names: what the starter sent, before the shadow
	// applied any remap.
	var names []string
	if transferOutput, _ := classad.GetAs[string](jobAd, "TransferOutput"); transferOutput != "" {
		for _, entry := range parseFileList(transferOutput) {
			if isURL(entry) {
				continue
			}
			name := path.Base(filepath.ToSlash(entry))
			if preserve && !filepath.IsAbs(entry) {
				name = path.Clean(filepath.ToSlash(entry))
			}
			names = append(names, name)
		}
	} else if spooled, ok := classad.GetAs[string](jobAd, "SpooledOutputFiles"); ok {
		// The starter lists the top-level names its final transfer
		// sent -- a directory by its own name, stdout, stderr and URL
		// uploads left out -- and the shadow commits the list at
		// termination. Empty means nothing else came back.
		for _, entry := range parseFileList(spooled) {
			if filepath.IsAbs(entry) || isURL(entry) {
				continue
			}
			names = append(names, path.Clean(filepath.ToSlash(entry)))
		}
	} else {
		for _, rm := range remaps {
			place(rm.Dest)
		}
		return paths
	}

	for _, name := range names {
		if dest, ok := remapOutputName(name, remaps); ok {
			place(dest)
			continue
		}
		if escapesIwd(name) {
			continue
		}
		place(name)
	}
	return paths
}

// remapOutputName applies TransferOutputRemaps to a transferred name: an
// exact match, or a remapped directory the name lies under.
func remapOutputName(name string, remaps []remap) (string, bool) {
	for _, rm := range remaps {
		if name == rm.Source {
			return rm.Dest, true
		}
		if rest, ok := strings.CutPrefix(name, strings.TrimSuffix(rm.Source, "/")+"/"); ok {
			if isURL(rm.Dest) {
				return strings.TrimSuffix(rm.Dest, "/") + "/" + rest, true
			}
			return filepath.Join(rm.Dest, rest), true
		}
	}
	return "", false
}

type outputReader struct {
	ctx      context.Context
	tw       *tar.Writer
	mgr      *droppriv.Manager
	userName string
	iwd      string
	seen     map[string]bool
}

// tarName is the name a file at the absolute path p gets in the tarball.
func (r *outputReader) tarName(p string) string {
	if underDir(r.iwd, p) {
		if rel, err := filepath.Rel(r.iwd, p); err == nil && rel != "." {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(p)
}

// add writes the file or directory at p, as listed by the job ad.
func (r *outputReader) add(p string) error {
	return r.addAs(p, r.tarName(p))
}

// addAs writes the file or directory at p under the tarball name name.
func (r *outputReader) addAs(p, name string) error {
	if err := r.ctx.Err(); err != nil {
		return fmt.Errorf("context cancelled: %w", err)
	}
	if r.seen[name] {
		return nil
	}

	// Non-blocking, so that a FIFO where a file is expected cannot stall
	// the open waiting for a writer; it is then skipped as not regular.
	f, err := r.mgr.OpenFile(r.userName, p, os.O_RDONLY|openNonBlock, 0) // #nosec G304 - path comes from the job ad, read as its owner
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", p, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat %s: %w", p, err)
	}
	switch {
	case info.IsDir():
		r.seen[name] = true
		return r.addDir(f, p, name, info)
	case info.Mode().IsRegular():
		r.seen[name] = true
		return r.addFile(f, name, info)
	}
	return nil
}

func (r *outputReader) addFile(f *os.File, name string, info fs.FileInfo) error {
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("failed to create tar header for %s: %w", name, err)
	}
	header.Name = name
	scrubOwner(header)
	if err := r.tw.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar header for %s: %w", name, err)
	}
	// A file that grew since the stat would overrun the header's size;
	// copy exactly that many bytes.
	if _, err := io.CopyN(r.tw, f, info.Size()); err != nil {
		return fmt.Errorf("failed to write contents of %s: %w", name, err)
	}
	return nil
}

func (r *outputReader) addDir(f *os.File, p, name string, info fs.FileInfo) error {
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("failed to create tar header for %s: %w", name, err)
	}
	header.Name = name + "/"
	scrubOwner(header)
	if err := r.tw.WriteHeader(header); err != nil {
		return fmt.Errorf("failed to write tar header for %s: %w", name, err)
	}
	children, err := f.ReadDir(-1)
	if err != nil {
		return fmt.Errorf("failed to list %s: %w", p, err)
	}
	for _, c := range children {
		if !c.IsDir() && !c.Type().IsRegular() {
			// Symbolic links and special files inside a listed
			// directory are not followed: a link could point anywhere,
			// including back up the tree.
			continue
		}
		if err := r.addAs(filepath.Join(p, c.Name()), name+"/"+c.Name()); err != nil {
			return err
		}
	}
	return nil
}

// scrubOwner drops the numeric and named owner from a header: they
// describe this machine's accounts, which mean nothing to the reader.
func scrubOwner(h *tar.Header) {
	h.Uid, h.Gid = 0, 0
	h.Uname, h.Gname = "", ""
}
