//go:build !tincan_record

package cli

import (
	"context"

	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// openRecorder returns the recorder that does nothing. relay_record.go has
// the one for builds with the tincan_record tag.
func openRecorder(context.Context, relayFlags) relay.Recorder { return relay.Recorder{} }
