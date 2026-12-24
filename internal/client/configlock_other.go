//go:build !unix

package client

import "context"

// lockConfig is a no-op where flock is not available; config writes there
// are not serialized between processes.
func lockConfig(context.Context, string) (func(), error) { return func() {}, nil }
