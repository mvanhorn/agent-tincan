//go:build unix

package client

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A command with little time left does not wait longer than that for the lock.
func TestLockConfigEndsWithTheContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "client.json")
	unlock, err := lockConfig(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := lockConfig(ctx, path); err == nil || time.Since(start) > time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
}
