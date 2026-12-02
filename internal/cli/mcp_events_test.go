package cli

import (
	"strings"
	"testing"
)

func TestMCPFlagsChannelAndEventsMutuallyExclusive(t *testing.T) {
	cmd := mcpCmd()
	cmd.SetArgs([]string{"--channel", "--events"})
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when both --channel and --events are set")
	}
	if !strings.Contains(err.Error(), "channel") || !strings.Contains(err.Error(), "events") {
		t.Fatalf("unexpected error: %v", err)
	}
}
