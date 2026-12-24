package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// In a two-program install the Go program runs as tincan-go. A service it
// sets up must run tincan, since tincan-go goes away in a later release.
func TestCompanionInstallsServicesThatRunTincan(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no relay service here")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, companion := filepath.Join(dir, "home"), filepath.Join(dir, "tincan-go")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", companion, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "tincan"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	install := exec.CommandContext(t.Context(), companion, "relay", "install", "--state-dir", filepath.Join(home, "state"))
	install.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "TS_AUTHKEY=")
	out, err := install.CombinedOutput()
	if err != nil {
		t.Fatalf("relay install: %v\n%s", err, out)
	}
	_, rest, ok := strings.Cut(string(out), "relay service definition: ")
	if !ok {
		t.Fatalf("no service definition named:\n%s", out)
	}
	path, _, _ := strings.Cut(rest, " (not started)")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), filepath.Join(dir, "tincan")) || strings.Contains(string(raw), "tincan-go") {
		t.Errorf("the service does not run tincan:\n%s", raw)
	}
	if strings.Contains(string(out), "tincan-go") {
		t.Errorf("the printed commands name tincan-go:\n%s", out)
	}
}
