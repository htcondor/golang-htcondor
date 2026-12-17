//go:build !unix

package daemon

// socketDirUnwritable is "" off unix, where SharedPortEndpoint::UseSharedPort makes no
// check of the socket directory.
func socketDirUnwritable(string) string { return "" }
