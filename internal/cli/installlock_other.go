//go:build !unix

package cli

// lockInstallDir does nothing where a two-program install does not exist.
func lockInstallDir(string) (func(), error) { return func() {}, nil }
