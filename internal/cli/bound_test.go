package cli

import (
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/client"
)

func TestBoundTo(t *testing.T) {
	cfg := client.Config{Agent: "muse", Relay: "http://relay:8787"}
	for bound, ok := range map[string]bool{
		"":                                  true,
		"muse http://relay:8787":            true,
		"muse http://relay:8787/":           true,
		"muse http://old http://relay:8787": true,
		"muse http://other:8787":            false,
		"muse":                              false,
		"ann http://relay:8787":             false,
	} {
		if err := boundTo(bound, cfg); (err == nil) != ok {
			t.Errorf("%q: %v", bound, err)
		}
	}
}
