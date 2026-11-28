package droppriv

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// ReadFileAsRoot reads path as root: it opens with OpenAsRoot and reads
// the whole file.
//
// This is how a daemon reads a credential -- a secret key, a token, a
// client secret, a TLS private key, an API key. The open runs with the
// thread's effective uid raised to 0, so the file's permissions are
// judged against root and only root. A process that cannot elevate (it
// never was root) opens the file as itself, because then there is only
// one identity to read as.
func ReadFileAsRoot(path string) ([]byte, error) {
	f, err := OpenAsRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// OpenMaybeAsRoot opens path as the process's current identity, and
// re-raises to root only if that open is refused for want of
// permission.
//
// Deprecated: never use this for a credential. A process that can
// become root reads credentials as root and only as root -- use
// OpenAsRoot or ReadFileAsRoot. This function tries two identities in
// turn, the daemon's own uid and then root, so which identity a read is
// authorized as depends on the file's permissions at that moment rather
// than being fixed. It is kept only because it is exported API.
func OpenMaybeAsRoot(path string) (*os.File, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path from caller
	if err == nil {
		return f, nil
	}
	if !errors.Is(err, fs.ErrPermission) {
		// Not-exist, is-a-directory, and the rest are the caller's to
		// report; root would not change the answer.
		return nil, err
	}

	rf, rootErr := OpenAsRoot(path)
	if rootErr != nil {
		// Report the original denial, noting that elevating did not
		// work either, so the message names the real problem.
		return nil, fmt.Errorf("%w (and re-reading as root failed: %w)", err, rootErr)
	}
	return rf, nil
}

// ReadFileMaybeAsRoot reads path with the same rules as
// OpenMaybeAsRoot.
//
// Deprecated: never use this for a credential; use ReadFileAsRoot. See
// OpenMaybeAsRoot.
func ReadFileMaybeAsRoot(path string) ([]byte, error) {
	f, err := OpenMaybeAsRoot(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}
