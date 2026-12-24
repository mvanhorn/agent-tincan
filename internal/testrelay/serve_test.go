package testrelay

import (
	"os"
	"os/signal"
	"syscall"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// TestServe runs a loopback relay for the suites in contract/, which compare
// two built tincan programs. It writes the URL each agent uses, muse's,
// instinct's, then grokbot's, to the file TINCAN_TESTRELAY_OUT names, and serves until it is
// stopped. TINCAN_TESTRELAY_DIST names a directory to serve releases from.
func TestServe(t *testing.T) {
	out := os.Getenv("TINCAN_TESTRELAY_OUT")
	if out == "" {
		t.Skip("only runs for the suites in contract/")
	}
	m := New(t, relay.Config{})
	m.Server.SetAttachmentDir(t.TempDir())
	m.Server.SetDist(os.Getenv("TINCAN_TESTRELAY_DIST"))
	if err := os.WriteFile(out, []byte(m.URL("muse")+"\n"+m.URL("instinct")+"\n"+m.URL("grokbot")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}
