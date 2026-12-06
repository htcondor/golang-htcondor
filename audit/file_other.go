//go:build !unix

package audit

const noFollow = 0

func syncDir(string) error { return nil }
