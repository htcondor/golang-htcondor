//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// socketDirUnwritable reports why this process cannot create its shared-port socket in
// dir, or "" when it can, as SharedPortEndpoint::UseSharedPort decides: running as root it
// assumes it can (a failure then shows up at bind); otherwise dir must be writable, or,
// when dir does not exist, its parent must be.
func socketDirUnwritable(dir string) string {
	if os.Getuid() == 0 {
		return ""
	}
	err := unix.Access(dir, unix.W_OK)
	if errors.Is(err, unix.ENOENT) {
		err = unix.Access(filepath.Dir(dir), unix.W_OK)
	}
	if err != nil {
		return fmt.Sprintf("cannot write to the DAEMON_SOCKET_DIR '%s': %v", dir, err)
	}
	return ""
}
