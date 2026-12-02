package client_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/client"
)

func TestConfigOverridePrecedence(t *testing.T) {
	t.Setenv("TINCAN_CONFIG", "/env/agent.json")
	if got := client.ConfigPath(); got != "/env/agent.json" {
		t.Fatalf("ConfigPath = %q, want /env/agent.json", got)
	}
	restore := client.SetConfigOverride("/flag/agent.json")
	if got := client.ConfigPath(); got != "/flag/agent.json" {
		restore()
		t.Fatalf("ConfigPath with override = %q, want /flag/agent.json", got)
	}
	restore()
	if got := client.ConfigPath(); got != "/env/agent.json" {
		t.Fatalf("ConfigPath after restore = %q, want /env/agent.json", got)
	}
}

func TestDiscoverAndResolveAgentConfigs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv("TINCAN_CONFIG", "")
	t.Setenv("TINCAN_RELAY", "http://env-relay") // must not make unrelated JSON files look joined

	xdgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(xdgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(xdgDir, "pi.json"), `{"relay":"http://tincan-relay","agent":"pi"}`)
	write(filepath.Join(xdgDir, "codex-main.json"), `{"relay":"http://tincan-relay","agent":"codex-main"}`)
	// Non-agent files must be ignored.
	write(filepath.Join(xdgDir, "t3-auth.json"), `{"token":"secret"}`)
	write(filepath.Join(xdgDir, "history-window.json"), `{"days":7}`)
	write(filepath.Join(xdgDir, "broken.json"), `{not-json`)
	// Default client.json is excluded from discovery.
	write(client.DefaultConfigPath(), `{"relay":"http://tincan-relay","agent":"default"}`)

	found := client.DiscoverAgentConfigs()
	if len(found) != 2 {
		t.Fatalf("DiscoverAgentConfigs = %+v, want 2", found)
	}
	if found[0].Agent != "codex-main" || found[1].Agent != "pi" {
		t.Fatalf("found agents = %+v", found)
	}

	gotPi, err := client.ResolveAgentConfig("pi")
	if err != nil || !strings.HasSuffix(gotPi, filepath.Join(".config", "tincan", "pi.json")) {
		t.Fatalf("ResolveAgentConfig(pi) = %q, %v", gotPi, err)
	}

	for _, bad := range []string{"", ".", "..", "../secret", "a/b", `a\b`} {
		if _, err := client.ResolveAgentConfig(bad); err == nil {
			t.Errorf("ResolveAgentConfig(%q) succeeded, want error", bad)
		}
	}
}
