//go:build !linux

package usercli

func platformKeyCache() keyCache { return noKeyCache{} }

// noKeyCache caches nothing: the passphrase is asked for on every unlock.
type noKeyCache struct{}

func (noKeyCache) get(string) []byte  { return nil }
func (noKeyCache) put(string, []byte) {}
func (noKeyCache) drop(string)        {}
