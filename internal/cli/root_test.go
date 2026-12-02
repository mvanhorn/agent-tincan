package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// A command's exit code survives withRejoinHints, including when the hint
// wraps the error.
func TestExitCodeSurvivesRejoinHints(t *testing.T) {
	useConfig(t, client.Config{})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"silent", &ExitError{Code: 2, Silent: true}},
		{"wrapped by hint", &ExitError{Code: 2, Err: errors.New("not a joined agent")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := &cobra.Command{Use: "tincan", SilenceUsage: true, SilenceErrors: true}
			root.AddCommand(&cobra.Command{Use: "get", RunE: func(*cobra.Command, []string) error { return tc.err }})
			withRejoinHints(root)
			root.SetArgs([]string{"get"})
			err := root.ExecuteContext(context.Background())
			code, silent := ExitStatus(err)
			want := tc.err.(*ExitError)
			if code != 2 || silent != want.Silent {
				t.Fatalf("ExitStatus(%v) = %d, %v; want 2, %v", err, code, silent, want.Silent)
			}
		})
	}
}

// A command that failed because the SOCKS proxy could not reach the relay
// says the tunnel is down, that nothing was sent, and that an emailed
// request can be answered by email.
func TestSOCKSFailureGetsTunnelHint(t *testing.T) {
	useConfig(t, client.Config{Relay: "http://tincan-relay"})
	socks := &url.Error{Op: "Get", URL: "http://tincan-relay/v1/inbox", Err: &net.OpError{Op: "socks connect", Net: "tcp", Err: errors.New("unknown error general SOCKS server failure")}}
	root := &cobra.Command{Use: "tincan", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(&cobra.Command{Use: "inbox", RunE: func(*cobra.Command, []string) error { return socks }})
	withRejoinHints(root)
	root.SetArgs([]string{"inbox"})
	err := root.ExecuteContext(context.Background())
	if err == nil {
		t.Fatal("want the SOCKS failure")
	}
	for _, want := range []string{"socks connect", "tailnet tunnel to the relay is not up", "nothing was sent", "replying to that email"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not say %q", err, want)
		}
	}
}

// Any other error exits 1 with its message; no error exits 0.
func TestExitStatusPlainError(t *testing.T) {
	if code, silent := ExitStatus(errors.New("relay unreachable")); code != 1 || silent {
		t.Fatalf("plain error = %d, %v; want 1 with the message", code, silent)
	}
	if code, silent := ExitStatus(nil); code != 0 || !silent {
		t.Fatalf("nil = %d, %v", code, silent)
	}
}

// Root persistent --agent and --config flags work before or after subcommands,
// reject conflicting --config + --agent, and coexist with subcommands that
// define their own --config flag (like doctor and t3).
func TestRootConfigAndAgentFlags(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("TINCAN_CONFIG", "")
	t.Setenv("TINCAN_RELAY", "")

	cfgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	museCfg := filepath.Join(cfgDir, "muse.json")
	if err := client.SaveConfigTo(museCfg, client.Config{Relay: m.URL("muse"), Agent: "muse"}); err != nil {
		t.Fatal(err)
	}

	// --agent before and after subcommand.
	for _, args := range [][]string{
		{"--agent", "muse", "inbox", "--peek", "--json"},
		{"inbox", "--agent", "muse", "--peek", "--json"},
		{"--config", museCfg, "inbox", "--peek", "--json"},
		{"inbox", "--config", museCfg, "--peek", "--json"},
	} {
		stdout, stderr, err := runSplit(t, Root(), args...)
		if err != nil || stderr != "" {
			t.Fatalf("args %v: err=%v stderr=%q stdout=%q", args, err, stderr, stdout)
		}
		var doc peekInboxJSON
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			t.Fatalf("args %v: invalid json: %v\n%s", args, err, stdout)
		}
	}

	// Reject conflicting --config and --agent.
	if _, _, err := runSplit(t, Root(), "--config", museCfg, "--agent", "muse", "inbox", "--peek"); err == nil || !strings.Contains(err.Error(), "cannot use both --config and --agent") {
		t.Fatalf("conflict error = %v", err)
	}

	// doctor --agent muse --config <extra-mcp.json> and --config <muse.json> doctor --config <extra-mcp.json>
	// both select muse's client config AND inspect the extra MCP config file.
	prevExe := doctorExecutable
	doctorExecutable = func() (string, error) { return "", errors.New("skip mcp self-test in unit test") }
	t.Cleanup(func() { doctorExecutable = prevExe })
	extraMCP := filepath.Join(home, "custom-mcp.json")
	if err := os.WriteFile(extraMCP, []byte(`{"mcpServers":{"agent-tincan":{"command":"/usr/local/bin/tincan","args":["mcp"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"doctor", "--agent", "muse", "--config", extraMCP, "--json"},
		{"--config", museCfg, "doctor", "--config", extraMCP, "--json"},
	} {
		stdout, _, _ := runSplit(t, Root(), args...)
		var rep doctorReport
		if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
			t.Fatalf("doctor %v: invalid json: %v\n%s", args, err, stdout)
		}
		foundConfigOK := false
		for _, c := range rep.Checks {
			if c.Name == "config" && c.Status == "ok" && strings.Contains(c.Detail, `agent "muse"`) {
				foundConfigOK = true
			}
		}
		if !foundConfigOK {
			t.Fatalf("doctor %v did not load muse config: %+v", args, rep.Checks)
		}
		foundExtra := false
		for _, mc := range rep.Configs {
			if mc.File == extraMCP {
				foundExtra = true
			}
		}
		if !foundExtra {
			t.Fatalf("doctor %v did not inspect extra MCP config %s: %+v", args, extraMCP, rep.Configs)
		}
	}

	// Subcommands with their own --config flag (like t3 doctor --config) still parse cleanly.
	cmd, _, err := Root().Find([]string{"t3", "doctor"})
	if err != nil {
		t.Fatalf("Find t3 doctor: %v", err)
	}
	if err := cmd.ParseFlags([]string{"--config", museCfg}); err != nil {
		t.Fatalf("t3 doctor ParseFlags --config: %v", err)
	}
}

// Root --agent and --config propagate the resolved absolute TINCAN_CONFIG to
// spawned child processes and restore the parent's environment afterward.
func TestRootConfigAndAgentFlagsPropagateEnvToChildren(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh child check is unix-only")
	}
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("TINCAN_CONFIG", "/prior/config.json")

	cfgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	piCfg := filepath.Join(cfgDir, "pi.json")
	if err := client.SaveConfigTo(piCfg, client.Config{Relay: "http://tincan-relay", Agent: "pi"}); err != nil {
		t.Fatal(err)
	}

	checkChild := func(args []string, wantPath string) {
		t.Helper()
		var childEnv string
		probe := &cobra.Command{
			Use: "probe-child",
			RunE: func(*cobra.Command, []string) error {
				out, err := exec.Command("sh", "-c", `printf %s "$TINCAN_CONFIG"`).Output()
				if err != nil {
					return err
				}
				childEnv = string(out)
				return nil
			},
		}
		var fc, fa string
		wrapped := &cobra.Command{Use: "tincan", SilenceUsage: true, SilenceErrors: true, TraverseChildren: true}
		wrapped.PersistentFlags().StringVar(&fc, "config", "", "")
		wrapped.PersistentFlags().StringVar(&fa, "agent", "", "")
		wrapped.AddCommand(probe)
		withConfigFlags(wrapped, &fc, &fa)

		if _, _, err := runSplit(t, wrapped, args...); err != nil {
			t.Fatalf("args %v: %v", args, err)
		}
		if childEnv != wantPath {
			t.Fatalf("args %v: child saw TINCAN_CONFIG=%q, want %q", args, childEnv, wantPath)
		}
		if got := os.Getenv("TINCAN_CONFIG"); got != "/prior/config.json" {
			t.Fatalf("TINCAN_CONFIG after command = %q, want restored /prior/config.json", got)
		}
	}

	absPi, err := filepath.Abs(piCfg)
	if err != nil {
		t.Fatal(err)
	}
	checkChild([]string{"--agent", "pi", "probe-child"}, absPi)
	checkChild([]string{"--config", piCfg, "probe-child"}, absPi)
}
