package selfexe

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPublicOf(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	public, companion := filepath.Join(dir, Public), filepath.Join(dir, Companion)
	if err := os.WriteFile(companion, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := PublicOf(companion); got != companion {
		t.Errorf("companion alone = %q, want itself", got)
	}
	if err := os.WriteFile(public, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := PublicOf(companion); got != public {
		t.Errorf("companion beside tincan = %q, want %q", got, public)
	}
	if got := PublicOf(public); got != public {
		t.Errorf("tincan = %q, want itself", got)
	}
	other := filepath.Join(dir, "tincan-dev")
	if got := PublicOf(other); got != other {
		t.Errorf("another name = %q, want itself", got)
	}
	link := filepath.Join(t.TempDir(), "linked")
	if err := os.Symlink(companion, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if got := PublicOf(link); got != public {
		t.Errorf("link to the companion = %q, want %q", got, public)
	}
}
