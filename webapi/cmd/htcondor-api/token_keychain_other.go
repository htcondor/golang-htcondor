//go:build !darwin

package main

func platformKeychain() keychain { return nil }
