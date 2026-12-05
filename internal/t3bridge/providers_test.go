package t3bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWireProvidersNonClobberingAndOpenCode(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	tincanCfg := filepath.Join(home, ".config", "tincan", "t3.json")

	// Set up T3 settings.json mirroring Matt's real multi-provider setup.
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	claudeGmailHome := filepath.Join(home, ".claude-gmail")
	settings := `{
  "providerInstances": {
    "claudeAgent": {"driver": "claudeAgent", "displayName": "Claude (main)", "enabled": true, "config": {}},
    "claude-gmail": {"driver": "claudeAgent", "displayName": "Claude (gmail)", "enabled": true, "config": {"homePath": "` + claudeGmailHome + `"}},
    "antigravity": {"driver": "antigravity", "displayName": "Antigravity", "enabled": true, "config": {}},
    "opencode": {"driver": "opencode", "displayName": "OpenCode", "enabled": true, "config": {}}
  }
}`
	if err := os.WriteFile(filepath.Join(ud, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}

	// Standalone ~/.claude.json already has agent-tincan for claude-code (must NOT be clobbered by default).
	standaloneClaude := `{"mcpServers":{"agent-tincan":{"command":"/usr/local/bin/tincan","args":["mcp","--channel"],"env":{}}}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(standaloneClaude), 0o600); err != nil {
		t.Fatal(err)
	}
	// ~/.claude-gmail/.claude.json only has printing-press.
	if err := os.MkdirAll(claudeGmailHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeGmailHome, ".claude.json"), []byte(`{"mcpServers":{"printing-press":{"command":"pp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// T3 isolated Antigravity profile.
	agyDir := filepath.Join(ud, "providers", "antigravity", "abc123", "config")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	agyCfg := filepath.Join(agyDir, "mcp_config.json")
	if err := os.WriteFile(agyCfg, []byte(`{"mcpServers":{"browse":{"command":"browse"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// OpenCode config.
	ocDir := filepath.Join(home, ".config", "opencode")
	if err := os.MkdirAll(ocDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ocCfg := filepath.Join(ocDir, "opencode.json")
	if err := os.WriteFile(ocCfg, []byte(`{"$schema":"https://opencode.ai/config.json","model":"deepseek"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	statuses, err := WireProviders(WireOptions{
		Home:           home,
		T3Home:         t3Home,
		TincanBinary:   "/Users/test/bin/tincan",
		TincanConfig:   tincanCfg,
		OverrideShared: false,
	})
	if err != nil {
		t.Fatalf("WireProviders: %v", err)
	}
	if len(statuses) != 4 {
		t.Fatalf("expected 4 provider statuses, got %d: %+v", len(statuses), statuses)
	}

	// Verify ~/.claude.json was left byte-identical.
	gotClaude, _ := os.ReadFile(filepath.Join(home, ".claude.json"))
	if string(gotClaude) != standaloneClaude {
		t.Fatalf("standalone ~/.claude.json was modified without --override-shared: %s", gotClaude)
	}

	// Verify claude-gmail preserved printing-press and added agent-tincan.
	var cg map[string]any
	rawCG, _ := os.ReadFile(filepath.Join(claudeGmailHome, ".claude.json"))
	if err := json.Unmarshal(rawCG, &cg); err != nil {
		t.Fatal(err)
	}
	cgServers := cg["mcpServers"].(map[string]any)
	if _, ok := cgServers["printing-press"]; !ok {
		t.Fatal("claude-gmail lost printing-press")
	}
	if _, ok := cgServers["agent-tincan"]; !ok {
		t.Fatal("claude-gmail missing agent-tincan")
	}

	// Verify T3 Antigravity profile got agent-tincan pinned to t3.json.
	var agy map[string]any
	rawAgy, _ := os.ReadFile(agyCfg)
	if err := json.Unmarshal(rawAgy, &agy); err != nil {
		t.Fatal(err)
	}
	agyAT := agy["mcpServers"].(map[string]any)["agent-tincan"].(map[string]any)
	if agyAT["env"].(map[string]any)["TINCAN_CONFIG"] != tincanCfg {
		t.Fatalf("antigravity TINCAN_CONFIG = %v, want %s", agyAT, tincanCfg)
	}

	// Verify OpenCode config preserved $schema/model and wrote OpenCode's mcp format.
	var oc map[string]any
	rawOC, _ := os.ReadFile(ocCfg)
	if err := json.Unmarshal(rawOC, &oc); err != nil {
		t.Fatal(err)
	}
	if oc["model"] != "deepseek" {
		t.Fatalf("opencode lost model: %+v", oc)
	}
	ocAT := oc["mcp"].(map[string]any)["agent-tincan"].(map[string]any)
	if ocAT["type"] != "local" || ocAT["environment"].(map[string]any)["TINCAN_CONFIG"] != tincanCfg {
		t.Fatalf("unexpected opencode mcp entry: %+v", ocAT)
	}

	// Re-running is idempotent.
	again, err := WireProviders(WireOptions{
		Home:         home,
		T3Home:       t3Home,
		TincanBinary: "/Users/test/bin/tincan",
		TincanConfig: tincanCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range again {
		if st.InstanceID == "opencode" && st.Action != "unchanged" {
			t.Fatalf("second run was not idempotent for opencode: %+v", st)
		}
	}

	// With OverrideShared=true, ~/.claude.json is also updated and backed up.
	over, err := WireProviders(WireOptions{
		Home:           home,
		T3Home:         t3Home,
		TincanBinary:   "/Users/test/bin/tincan",
		TincanConfig:   tincanCfg,
		OverrideShared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var updatedClaude bool
	for _, st := range over {
		if st.InstanceID == "claudeAgent" && st.Action == "wired" {
			updatedClaude = true
		}
	}
	if !updatedClaude {
		t.Fatalf("OverrideShared did not wire claudeAgent: %+v", over)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json.bak-tincan-t3")); err != nil {
		t.Fatalf("backup file not written: %v", err)
	}
}

func TestWireProvidersCodexTOML(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(codexDir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("model = \"o3\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tincanCfg := filepath.Join(home, ".config", "tincan", "t3.json")
	res, err := WireProviders(WireOptions{
		Home:         home,
		T3Home:       t3Home,
		TincanBinary: "/Users/test/bin/tincan",
		TincanConfig: tincanCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Action != "wired" {
		t.Fatalf("unexpected codex wire result: %+v", res)
	}
	raw, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(raw), `model = "o3"`) || !strings.Contains(string(raw), `TINCAN_CONFIG = "`+tincanCfg+`"`) {
		t.Fatalf("unexpected codex config.toml:\n%s", raw)
	}
}

func TestWireProvidersCodexQuotedKeysAndComments(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(codexDir, "config.toml")
	tincanCfg := filepath.Join(home, ".config", "tincan", "t3.json")

	// Existing commented header already wired to tincanCfg must be recognized as wired (no duplicate appended).
	initial := "model = \"o3\"\n\n[mcp_servers.agent-tincan] # existing\ncommand = \"/usr/local/bin/tincan\"\nargs = [\"mcp\"]\n\n[mcp_servers.agent-tincan.env] # env\nTINCAN_CONFIG = \"" + tincanCfg + "\" # pinned\n"
	if err := os.WriteFile(cfgPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := WireProviders(WireOptions{
		Home:         home,
		T3Home:       t3Home,
		TincanBinary: "/Users/test/bin/tincan",
		TincanConfig: tincanCfg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].State != ProviderWired || res[0].Action != "unchanged" {
		t.Fatalf("commented codex header not recognized as wired: %+v", res)
	}

	// Quoted table header pointing to another config must be stripped cleanly on OverrideShared=true,
	// while a separate server whose name happens to contain "tincan" (tincan-helper) is preserved untouched.
	quoted := "model = \"o3\"\n\n[mcp_servers.\"agent-tincan\"] # shared\ncommand = \"/usr/local/bin/tincan\"\nargs = [\"mcp\"]\n\n[mcp_servers.'agent-tincan'.env]\nTINCAN_CONFIG = \"/tmp/codex.json\"\n\n[mcp_servers.tincan-helper]\ncommand = \"/usr/local/bin/helper\"\n\n[mcp_servers.other]\ncommand = \"echo\"\n"
	if err := os.WriteFile(cfgPath, []byte(quoted), 0o600); err != nil {
		t.Fatal(err)
	}
	over, err := WireProviders(WireOptions{
		Home:           home,
		T3Home:         t3Home,
		TincanBinary:   "/Users/test/bin/tincan",
		TincanConfig:   tincanCfg,
		OverrideShared: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(over) != 1 || over[0].Action != "wired" {
		t.Fatalf("expected wired on OverrideShared, got %+v", over)
	}
	outBytes, _ := os.ReadFile(cfgPath)
	out := string(outBytes)
	if strings.Contains(out, `"agent-tincan"`) || strings.Contains(out, `'agent-tincan'`) {
		t.Fatalf("quoted agent-tincan table was not stripped:\n%s", out)
	}
	if !strings.Contains(out, "[mcp_servers.tincan-helper]") || !strings.Contains(out, `command = "/usr/local/bin/helper"`) {
		t.Fatalf("unrelated tincan-helper server was removed:\n%s", out)
	}
	if !strings.Contains(out, "[mcp_servers.other]") || strings.Count(out, "[mcp_servers.agent-tincan]") != 1 {
		t.Fatalf("unexpected overridden codex config.toml:\n%s", out)
	}
}

func TestDiscoverAntigravityIncludesProfilesWithoutMCPConfigYet(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	profA := filepath.Join(t3Home, "userdata", "providers", "antigravity", "prof-a", "config")
	profB := filepath.Join(t3Home, "userdata", "providers", "antigravity", "prof-b", "config")
	if err := os.MkdirAll(profA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(profB, 0o700); err != nil {
		t.Fatal(err)
	}
	// Profile A already has mcp_config.json; Profile B only has its config/ directory.
	if err := os.WriteFile(filepath.Join(profA, "mcp_config.json"), []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	targets, err := DiscoverProviders(home, t3Home)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 2 {
		t.Fatalf("expected both Antigravity profiles discovered, got %d: %+v", len(targets), targets)
	}
}

func TestDiscoverProvidersAlwaysFindsCodexBesideSettingsJSON(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	// settings.json only lists claudeAgent, NOT codex.
	if err := os.WriteFile(filepath.Join(ud, "settings.json"), []byte(`{"providerInstances":{"claudeAgent":{"driver":"claudeAgent","enabled":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("model = \"gpt-6.2-sol\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	targets, err := DiscoverProviders(home, t3Home)
	if err != nil {
		t.Fatal(err)
	}
	var foundCodex bool
	for _, tgt := range targets {
		if tgt.Driver == "codex" {
			foundCodex = true
		}
	}
	if !foundCodex {
		t.Fatalf("expected codex to be discovered alongside settings.json, got %+v", targets)
	}
}

func TestDiscoverAntigravityMatchesSHA256InstanceIDs(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := `{
  "providerInstances": {
    "antigravity": {"driver": "antigravity", "displayName": "Antigravity (auto)", "enabled": true},
    "antigravity-lauren": {"driver": "antigravity", "displayName": "Antigravity (Lauren)", "enabled": true}
  }
}`
	if err := os.WriteFile(filepath.Join(ud, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}

	hashOf := func(id string) string {
		s := sha256.Sum256([]byte(id))
		return hex.EncodeToString(s[:])
	}
	mainDir := filepath.Join(ud, "providers", "antigravity", hashOf("antigravity"), "config")
	laurenDir := filepath.Join(ud, "providers", "antigravity", hashOf("antigravity-lauren"), "config")
	extraDir := filepath.Join(ud, "providers", "antigravity", "legacy-extra", "config")
	for _, d := range []string{mainDir, laurenDir, extraDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainDir, "mcp_config.json"), []byte(`{"mcpServers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Simulate 0-byte mcp_config.json for antigravity-lauren.
	if err := os.WriteFile(filepath.Join(laurenDir, "mcp_config.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	targets, err := DiscoverProviders(home, t3Home)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]ProviderTarget{}
	for _, tgt := range targets {
		byPath[filepath.Clean(tgt.ConfigPath)] = tgt
	}
	gotMain, ok := byPath[filepath.Clean(filepath.Join(mainDir, "mcp_config.json"))]
	if !ok || gotMain.InstanceID != "antigravity" || gotMain.DisplayName != "Antigravity (auto)" {
		t.Fatalf("main antigravity target = %+v (ok=%v)", gotMain, ok)
	}
	gotLauren, ok := byPath[filepath.Clean(filepath.Join(laurenDir, "mcp_config.json"))]
	if !ok || gotLauren.InstanceID != "antigravity-lauren" || gotLauren.DisplayName != "Antigravity (Lauren)" {
		t.Fatalf("lauren antigravity target = %+v (ok=%v)", gotLauren, ok)
	}
	if _, ok := byPath[filepath.Clean(filepath.Join(extraDir, "mcp_config.json"))]; !ok {
		t.Fatalf("expected fallback glob to still discover extra profile dir, got %+v", targets)
	}
}

func TestCheckAntigravityWrapperSessions(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	tincanCfg := filepath.Join(home, ".config", "tincan", "t3.json")

	writeSettings := func(binaryPath string) {
		t.Helper()
		settings := map[string]any{
			"providerInstances": map[string]any{
				"antigravity": map[string]any{
					"driver":      "antigravity",
					"displayName": "Antigravity (auto)",
					"enabled":     true,
					"config":      map[string]any{"binaryPath": binaryPath},
				},
			},
		}
		raw, err := json.Marshal(settings)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ud, "settings.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. ccswap wrapper with no sessions dir yet -> 0 warnings.
	wrapperBin := filepath.Join(home, ".local", "share", "agy-auto", "agy")
	if err := os.MkdirAll(filepath.Dir(wrapperBin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapperBin, []byte("#!/bin/sh\nexec /usr/local/bin/ccswap agy run --auto-pick -- \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(wrapperBin)
	if got := CheckAntigravityWrapperSessions(home, t3Home, tincanCfg); len(got) != 0 {
		t.Fatalf("missing sessions dir should emit 0 warnings, got %+v", got)
	}

	// 2. Symlinked staged session pointing to wired T3 profile config -> 0 warnings.
	sum := sha256.Sum256([]byte("antigravity"))
	profileCfgDir := filepath.Join(ud, "providers", "antigravity", hex.EncodeToString(sum[:]), "config")
	if err := os.MkdirAll(profileCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wiredMCP := `{"mcpServers":{"agent-tincan":{"command":"/usr/local/bin/tincan","args":["mcp"],"env":{"TINCAN_CONFIG":` + jsonQuote(tincanCfg) + `}}}}`
	if err := os.WriteFile(filepath.Join(profileCfgDir, "mcp_config.json"), []byte(wiredMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	okStage := filepath.Join(home, ".claude-swap-backup", "agy", "sessions", "1-ok_example.com")
	if err := os.MkdirAll(okStage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(profileCfgDir, filepath.Join(okStage, "config")); err != nil {
		t.Fatal(err)
	}
	if got := CheckAntigravityWrapperSessions(home, t3Home, tincanCfg); len(got) != 0 {
		t.Fatalf("symlinked wired session should emit 0 warnings, got %+v", got)
	}

	// 3. Unlinked 0-byte staged mcp_config.json -> emits warning naming exact path.
	brokenCfgDir := filepath.Join(home, ".claude-swap-backup", "agy", "sessions", "2-broken_example.com", "config")
	if err := os.MkdirAll(brokenCfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenFile := filepath.Join(brokenCfgDir, "mcp_config.json")
	if err := os.WriteFile(brokenFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := CheckAntigravityWrapperSessions(home, t3Home, tincanCfg)
	if len(warnings) != 1 {
		t.Fatalf("expected 1 warning for unlinked 0-byte staged session, got %+v", warnings)
	}
	if warnings[0].InstanceID != "antigravity" || filepath.Clean(warnings[0].SessionConfigPath) != filepath.Clean(brokenFile) {
		t.Fatalf("unexpected warning: %+v", warnings[0])
	}

	// 4. Direct agy binary -> never warns even when the broken staged dir exists on disk.
	directBin := filepath.Join(home, "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(directBin), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directBin, []byte("#!/bin/sh\nexec /opt/homebrew/bin/agy \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSettings(directBin)
	if got := CheckAntigravityWrapperSessions(home, t3Home, tincanCfg); len(got) != 0 {
		t.Fatalf("direct agy binary should emit 0 warnings even with stale staged dir, got %+v", got)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
