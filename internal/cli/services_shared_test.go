package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestServicesShared is the Go side of the refresh jobs in
// contract/shared_contract.py: one JSON job a line on standard input, one JSON
// line back. launchd is a stand-in, so no real service is touched.
func TestServicesShared(t *testing.T) {
	if os.Getenv("TINCAN_SHARED") == "" {
		t.Skip("only runs for contract/shared_contract.py")
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(nil, 1<<20)
	for in.Scan() {
		var job struct {
			Home, Program, Launcher, Own string
			Restart                      bool
			Loaded                       []string
			Fail                         int
		}
		if err := json.Unmarshal(in.Bytes(), &job); err != nil {
			t.Fatal(err)
		}
		ld := &fakeLaunchd{loaded: map[string]bool{}, failBootstrap: job.Fail}
		for _, l := range job.Loaded {
			ld.loaded[l] = true
		}
		var out strings.Builder
		r := &serviceRefresher{
			home: job.Home, exe: job.Program, revert: job.Launcher == "", restartCurrent: job.Restart, self: job.Own,
			ensure:  func() (string, error) { return job.Launcher, nil },
			verify:  func(string) error { return nil },
			launchd: ld, sleep: func() {}, out: &out,
		}
		err := r.run()
		raw, merr := json.Marshal(map[string]any{"said": out.String(), "calls": append([]string{}, ld.calls...), "failed": err != nil})
		if merr != nil {
			t.Fatal(merr)
		}
		fmt.Printf("answer %s\n", raw)
	}
}
