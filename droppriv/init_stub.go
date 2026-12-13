//go:build !linux

package droppriv

func dropPrivileges(_ Identity) error {
	return ErrUnsupported
}

func restorePrivileges(_ Identity, _ []int) error {
	return ErrUnsupported
}
