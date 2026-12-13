//go:build !darwin

package usercli

func platformKeychain() keychain { return nil }
