//go:build unix

package audit

import (
	"os"
	"syscall"
)

// noFollow makes opening the journal's files fail on a symbolic link, so a
// link planted at the path cannot redirect the daemon's writes.
const noFollow = syscall.O_NOFOLLOW

// syncDir makes a rename or create in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: the journal's own directory
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}
