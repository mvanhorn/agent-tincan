//go:build tincan_record

package cli

import (
	"context"
	"log"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// openRecorder copies the relay's state and starts recording what it does
// next (contract/relay/record.md). When it cannot, the relay runs without a
// recording. Tests replace it.
var openRecorder = func(ctx context.Context, f relayFlags) relay.Recorder {
	flags, hidden := recordedFlags(f)
	rec, err := relay.OpenRecording(ctx, relay.RecordOptions{StateDir: f.stateDir, Version: Version, Flags: flags, HiddenFlags: hidden})
	if err != nil {
		log.Printf("recording is off, and the relay runs without it: %v", err)
		return relay.Recorder{}
	}
	log.Printf("recording this relay's traffic in %s", rec.Dir())
	return relay.Recorder{Tap: rec}
}

// hostFlags are the flags about the machine a relay runs on, which a replay
// must choose for itself.
var hostFlags = []string{"listen", "hostname", "state-dir", "dist", "release-url", "gateway-hostname", "gateway-listen"}

// recordedFlags are f's values by flag name, and the names left out.
func recordedFlags(f relayFlags) (map[string]string, []string) {
	var g relayFlags
	fs := pflag.NewFlagSet("relay", pflag.ContinueOnError)
	addRelayFlags(fs, &g)
	g = f // the flags in fs point into g
	flags, hidden := map[string]string{}, []string{}
	fs.VisitAll(func(fl *pflag.Flag) {
		if slices.Contains(hostFlags, fl.Name) {
			hidden = append(hidden, fl.Name)
			return
		}
		v := fl.Value.String()
		if list, ok := fl.Value.(pflag.SliceValue); ok {
			v = strings.Join(list.GetSlice(), ",")
		}
		flags[fl.Name] = v
	})
	return flags, hidden
}
