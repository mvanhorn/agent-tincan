// Package selfexe names the tincan program that services, browser helpers
// and upgrades should record.
//
// An install can hold two programs: tincan, written in Blood, and tincan-go,
// which tincan hands the commands it does not handle to. Users and services
// only ever name tincan. A command that runs as tincan-go must therefore not
// record its own path, which a later release may remove.
package selfexe

import (
	"os"
	"path/filepath"
)

const (
	// Public is the program users and services run.
	Public = "tincan"
	// Companion is the Go program beside it in a two-program install.
	Companion = "tincan-go"
)

// Path is the tincan program to record: os.Executable, or the tincan beside
// it when this process is the companion.
func Path() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return PublicOf(exe), nil
}

// PublicOf is the tincan program beside exe when exe is a companion with
// one, else exe.
func PublicOf(exe string) string {
	real := exe
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		real = p
	}
	if filepath.Base(real) != Companion {
		return exe
	}
	public := filepath.Join(filepath.Dir(real), Public)
	if fi, err := os.Stat(public); err != nil || !fi.Mode().IsRegular() {
		return exe
	}
	return public
}
