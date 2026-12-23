//go:build !unix

package runner

func matchDirOwner(string) error { return nil }
