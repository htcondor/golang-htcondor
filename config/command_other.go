//go:build !linux

package config

import "os"

// uidsDroppedFromRoot sees only the real and effective uids: the saved uid is
// not readable here. os.Getuid is -1 on Windows, so this is false there.
func uidsDroppedFromRoot() bool {
	return os.Geteuid() != 0 && os.Getuid() == 0
}
