//go:build !unix

package scim

import "fmt"

// readClientsFile is not supported off Unix.
func readClientsFile(path string) ([]byte, error) {
	return nil, fmt.Errorf("clients file %s: the clients file is supported on Unix only", path)
}
