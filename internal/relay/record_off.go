//go:build !tincan_record

package relay

import (
	"context"
	"net/http"

	"github.com/mvanhorn/agent-tincan/internal/identity"
)

// Recorder is empty here: every method does nothing and compiles away. The
// build tag tincan_record swaps in the one in record.go, which writes down
// the relay's traffic (contract/relay/record.md).
type Recorder struct{}

func (Recorder) Client(_ string, c *http.Client) *http.Client     { return c }
func (Recorder) Resolver(who identity.Resolver) identity.Resolver { return who }
func (Recorder) Handler(_, _ string, h http.Handler) http.Handler { return h }
func (Recorder) Timed(string)                                     {}
func (Recorder) Serving(_ context.Context, _ any, _, _ []string)  {}
func (Recorder) Stopping()                                        {}
func (Recorder) Close()                                           {}

// NoteAgent does nothing without the tincan_record tag.
func NoteAgent(context.Context, string) {}
