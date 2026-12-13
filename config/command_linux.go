//go:build linux

package config

import "golang.org/x/sys/unix"

func uidsDroppedFromRoot() bool {
	ruid, euid, suid := unix.Getresuid()
	return euid != 0 && (ruid == 0 || suid == 0)
}
