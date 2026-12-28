//go:build !unix

package sandbox

// openNonBlock is a no-op where FIFOs do not block an open.
const openNonBlock = 0
