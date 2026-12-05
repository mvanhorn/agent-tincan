package t3bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ProviderState describes the Agent Tincan MCP wiring status of one T3 provider config.
type ProviderState string

const (
	ProviderWired       ProviderState = "wired"
	ProviderSharedOther ProviderState = "shared_other"
	ProviderMissing     ProviderState = "missing"
	ProviderError       ProviderState = "error"
)

// ProviderTarget represents one MCP config file used by a T3 Code provider instance.
type ProviderTarget struct {
	InstanceID  string `json:"instance_id"`
	Driver      string `json:"driver"`
	DisplayName string `json:"display_name,omitempty"`
	ConfigPath  string `json:"config_path"`
	Format      string `json:"format"` // "mcpServers", "opencode", "codex"
}

// ProviderStatus is the inspection/wiring outcome for one ProviderTarget.
type ProviderStatus struct {
	ProviderTarget
	State          ProviderState `json:"state"`
	ExistingConfig string        `json:"existing_config,omitempty"`
	Action         string        `json:"action,omitempty"`
	Detail         string        `json:"detail,omitempty"`
}

// ProviderWarning reports a non-fatal runtime shadowing hazard for a T3 provider
// (for example, a wrapper binary whose staged session directory shadows mcp_config.json).
type ProviderWarning struct {
	InstanceID        string `json:"instance_id"`
	BinaryPath        string `json:"binary_path"`
	SessionConfigPath string `json:"session_config_path"`
	Detail            string `json:"detail"`
}

// WireOptions configures WireProviders.
type WireOptions struct {
	Home           string
	T3Home         string
	TincanBinary   string
	TincanConfig   string
	OverrideShared bool
}

type t3SettingsFile struct {
	ProviderInstances map[string]struct {
		Driver      string `json:"driver"`
		DisplayName string `json:"displayName"`
		Enabled     *bool  `json:"enabled"`
		Config      struct {
			HomePath   string `json:"homePath"`
			BinaryPath string `json:"binaryPath"`
		} `json:"config"`
	} `json:"providerInstances"`
}

// DiscoverProviders inspects ~/.t3/userdata/settings.json and T3's isolated
// provider directories to locate every MCP config file T3 Code loads.
func DiscoverProviders(home, t3Home string) ([]ProviderTarget, error) {
	if t3Home == "" {
		t3Home = DefaultT3Home(home)
	}
	var targets []ProviderTarget
	seenPaths := map[string]bool{}
	add := func(t ProviderTarget) {
		clean := filepath.Clean(t.ConfigPath)
		if seenPaths[clean] {
			return
		}
		seenPaths[clean] = true
		t.ConfigPath = clean
		targets = append(targets, t)
	}

	type unmatchedAgy struct {
		id          string
		driver      string
		displayName string
	}
	var unmatchedAgyInstances []unmatchedAgy

	settingsPath := filepath.Join(t3Home, "userdata", "settings.json")
	if raw, err := os.ReadFile(settingsPath); err == nil {
		var sf t3SettingsFile
		if err := json.Unmarshal(raw, &sf); err != nil {
			return nil, fmt.Errorf("parse T3 settings %s: %w", settingsPath, err)
		}
		ids := make([]string, 0, len(sf.ProviderInstances))
		for id := range sf.ProviderInstances {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			inst := sf.ProviderInstances[id]
			if inst.Enabled != nil && !*inst.Enabled {
				continue
			}
			drv := strings.ToLower(strings.TrimSpace(inst.Driver))
			switch drv {
			case "claudeagent", "claude":
				base := home
				if hp := strings.TrimSpace(inst.Config.HomePath); hp != "" {
					base = expandHomeDir(hp, home)
				}
				add(ProviderTarget{
					InstanceID:  id,
					Driver:      inst.Driver,
					DisplayName: inst.DisplayName,
					ConfigPath:  filepath.Join(base, ".claude.json"),
					Format:      "mcpServers",
				})
			case "opencode":
				add(ProviderTarget{
					InstanceID:  id,
					Driver:      inst.Driver,
					DisplayName: inst.DisplayName,
					ConfigPath:  filepath.Join(home, ".config", "opencode", "opencode.json"),
					Format:      "opencode",
				})
			case "codex":
				codexHome := filepath.Join(home, ".codex")
				if hp := strings.TrimSpace(inst.Config.HomePath); hp != "" {
					codexHome = expandHomeDir(hp, home)
				}
				add(ProviderTarget{
					InstanceID:  id,
					Driver:      inst.Driver,
					DisplayName: inst.DisplayName,
					ConfigPath:  filepath.Join(codexHome, "config.toml"),
					Format:      "codex",
				})
			case "antigravity":
				// T3 Code hashes each Antigravity providerInstanceId with SHA-256
				// to form its isolated profile directory. Match the exact profile
				// first so multiple instances (e.g. antigravity and antigravity-lauren)
				// keep distinct labels.
				if p, ok := antigravityProfileMCPConfig(t3Home, id); ok {
					add(ProviderTarget{
						InstanceID:  id,
						Driver:      inst.Driver,
						DisplayName: inst.DisplayName,
						ConfigPath:  p,
						Format:      "mcpServers",
					})
				} else {
					unmatchedAgyInstances = append(unmatchedAgyInstances, unmatchedAgy{
						id:          id,
						driver:      inst.Driver,
						displayName: inst.DisplayName,
					})
				}
			}
		}
	}

	// Always include any remaining T3-isolated Antigravity profiles (for example
	// legacy/custom profile hashes or installs without settings.json).
	fallbackAgyID, fallbackAgyDriver, fallbackAgyName := "antigravity", "antigravity", "Antigravity (T3)"
	if len(unmatchedAgyInstances) == 1 {
		fallbackAgyID = unmatchedAgyInstances[0].id
		fallbackAgyDriver = unmatchedAgyInstances[0].driver
		fallbackAgyName = unmatchedAgyInstances[0].displayName
	}
	for _, p := range discoverAntigravityMCPConfigs(t3Home) {
		add(ProviderTarget{
			InstanceID:  fallbackAgyID,
			Driver:      fallbackAgyDriver,
			DisplayName: fallbackAgyName,
			ConfigPath:  p,
			Format:      "mcpServers",
		})
	}

	// Always include default Claude/OpenCode/Codex config files that exist on
	// disk even when settings.json omits them (e.g. default codex instance),
	// deduplicated by add().
	for _, cand := range []ProviderTarget{
		{InstanceID: "claudeAgent", Driver: "claudeAgent", ConfigPath: filepath.Join(home, ".claude.json"), Format: "mcpServers"},
		{InstanceID: "opencode", Driver: "opencode", ConfigPath: filepath.Join(home, ".config", "opencode", "opencode.json"), Format: "opencode"},
		{InstanceID: "codex", Driver: "codex", ConfigPath: filepath.Join(home, ".codex", "config.toml"), Format: "codex"},
	} {
		if _, err := os.Stat(cand.ConfigPath); err == nil {
			add(cand)
		}
	}

	return targets, nil
}

func antigravityProfileMCPConfig(t3Home, instanceID string) (string, bool) {
	id := strings.TrimSpace(instanceID)
	if id == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(id))
	cfgDir := filepath.Join(t3Home, "userdata", "providers", "antigravity", hex.EncodeToString(sum[:]), "config")
	cfgFile := filepath.Join(cfgDir, "mcp_config.json")
	if _, err := os.Stat(cfgFile); err == nil {
		return cfgFile, true
	}
	if st, err := os.Stat(cfgDir); err == nil && st.IsDir() {
		return cfgFile, true
	}
	return "", false
}

func discoverAntigravityMCPConfigs(t3Home string) []string {
	seen := map[string]struct{}{}
	add := func(p string) {
		p = filepath.Clean(p)
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
		}
	}
	pattern := filepath.Join(t3Home, "userdata", "providers", "antigravity", "*", "config", "mcp_config.json")
	if matches, err := filepath.Glob(pattern); err == nil {
		for _, m := range matches {
			add(m)
		}
	}
	// Always include profile config/ directories even when mcp_config.json has not been created yet.
	if dirs, err := filepath.Glob(filepath.Join(t3Home, "userdata", "providers", "antigravity", "*", "config")); err == nil {
		for _, d := range dirs {
			if st, err := os.Stat(d); err == nil && st.IsDir() {
				add(filepath.Join(d, "mcp_config.json"))
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

// InspectProviders returns the current Agent Tincan MCP wiring status of each discovered T3 provider.
func InspectProviders(home, t3Home, tincanConfig string) ([]ProviderStatus, error) {
	targets, err := DiscoverProviders(home, t3Home)
	if err != nil {
		return nil, err
	}
	wantCfg := cleanAbs(tincanConfig)
	out := make([]ProviderStatus, 0, len(targets))
	for _, tgt := range targets {
		out = append(out, inspectOneProvider(tgt, wantCfg))
	}
	return out, nil
}

// CheckAntigravityWrapperSessions inspects enabled Antigravity T3 providers
// configured with a ccswap `agy run` wrapper binary and warns when any staged
// session config under ~/.claude-swap-backup/agy/sessions/*/config/mcp_config.json
// shadows the T3 profile without an agent-tincan entry. Read-only.
func CheckAntigravityWrapperSessions(home, t3Home, tincanConfig string) []ProviderWarning {
	if t3Home == "" {
		t3Home = DefaultT3Home(home)
	}
	raw, err := os.ReadFile(filepath.Join(t3Home, "userdata", "settings.json"))
	if err != nil {
		return nil
	}
	var sf t3SettingsFile
	if err := json.Unmarshal(raw, &sf); err != nil {
		return nil
	}
	ids := make([]string, 0, len(sf.ProviderInstances))
	for id := range sf.ProviderInstances {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	var wrapperID, wrapperBin string
	for _, id := range ids {
		inst := sf.ProviderInstances[id]
		if inst.Enabled != nil && !*inst.Enabled {
			continue
		}
		if strings.ToLower(strings.TrimSpace(inst.Driver)) != "antigravity" {
			continue
		}
		bp := strings.TrimSpace(inst.Config.BinaryPath)
		if bp == "" {
			continue
		}
		if isCCSwapAgyWrapper(bp, home) {
			wrapperID = id
			wrapperBin = bp
			break
		}
	}
	if wrapperID == "" {
		return nil
	}

	cfgDirs, err := filepath.Glob(filepath.Join(home, ".claude-swap-backup", "agy", "sessions", "*", "config"))
	if err != nil || len(cfgDirs) == 0 {
		return nil
	}
	slices.Sort(cfgDirs)

	wantCfg := cleanAbs(tincanConfig)
	var warnings []ProviderWarning
	for _, cfgDir := range cfgDirs {
		stDir, err := os.Stat(cfgDir)
		if err != nil || !stDir.IsDir() {
			continue
		}
		cfgFile := filepath.Clean(filepath.Join(cfgDir, "mcp_config.json"))
		st := inspectOneProvider(ProviderTarget{
			InstanceID: wrapperID,
			Driver:     "antigravity",
			ConfigPath: cfgFile,
			Format:     "mcpServers",
		}, wantCfg)
		if st.State == ProviderMissing || st.State == ProviderError {
			detail := "staged ccswap Antigravity session shadows T3 mcp_config.json without agent-tincan"
			if st.Detail != "" {
				detail += " (" + st.Detail + ")"
			}
			warnings = append(warnings, ProviderWarning{
				InstanceID:        wrapperID,
				BinaryPath:        wrapperBin,
				SessionConfigPath: cfgFile,
				Detail:            detail,
			})
		}
	}
	return warnings
}

func isCCSwapAgyWrapper(binaryPath, home string) bool {
	resolved := expandHomeDir(binaryPath, home)
	base := strings.ToLower(filepath.Base(resolved))
	if strings.Contains(base, "agy-auto") {
		return true
	}
	f, err := os.Open(resolved)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	buf, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return false
	}
	text := strings.ToLower(string(buf))
	return strings.Contains(text, "ccswap") && (strings.Contains(text, "agy run") || strings.Contains(text, "agy-auto"))
}

// WireProviders adds agent-tincan (pinned to opts.TincanConfig) to each T3
// provider config that does not already point to another standalone teammate.
func WireProviders(opts WireOptions) ([]ProviderStatus, error) {
	if strings.TrimSpace(opts.TincanBinary) == "" {
		return nil, errors.New("WireProviders requires TincanBinary")
	}
	if strings.TrimSpace(opts.TincanConfig) == "" {
		return nil, errors.New("WireProviders requires TincanConfig")
	}
	targets, err := DiscoverProviders(opts.Home, opts.T3Home)
	if err != nil {
		return nil, err
	}
	wantCfg := cleanAbs(opts.TincanConfig)
	results := make([]ProviderStatus, 0, len(targets))
	for _, tgt := range targets {
		st := inspectOneProvider(tgt, wantCfg)
		switch st.State {
		case ProviderError:
			st.Action = "error"
			results = append(results, st)
			continue
		case ProviderWired:
			st.Action = "unchanged"
			results = append(results, st)
			continue
		case ProviderSharedOther:
			if !opts.OverrideShared {
				st.Action = "skipped"
				st.Detail = fmt.Sprintf("kept existing agent-tincan (%s); pass --override-shared to switch to %s", nonEmpty(st.ExistingConfig, "default config"), wantCfg)
				results = append(results, st)
				continue
			}
		}
		if err := writeProviderConfig(tgt, opts.TincanBinary, wantCfg); err != nil {
			st.State = ProviderError
			st.Action = "error"
			st.Detail = err.Error()
		} else {
			st.State = ProviderWired
			st.Action = "wired"
			st.ExistingConfig = wantCfg
			st.Detail = "added agent-tincan pinned to " + wantCfg
		}
		results = append(results, st)
	}
	return results, nil
}

func inspectOneProvider(tgt ProviderTarget, wantCfg string) ProviderStatus {
	st := ProviderStatus{ProviderTarget: tgt}
	raw, err := os.ReadFile(tgt.ConfigPath)
	if errors.Is(err, fs.ErrNotExist) {
		st.State = ProviderMissing
		st.Detail = "config file does not exist yet"
		return st
	}
	if err != nil {
		st.State = ProviderError
		st.Detail = err.Error()
		return st
	}
	switch tgt.Format {
	case "mcpServers":
		return inspectJSONMap(st, raw, "mcpServers", "env", wantCfg)
	case "opencode":
		return inspectJSONMap(st, raw, "mcp", "environment", wantCfg)
	case "codex":
		return inspectCodexTOML(st, string(raw), wantCfg)
	default:
		st.State = ProviderError
		st.Detail = "unsupported provider format " + tgt.Format
		return st
	}
}

func inspectJSONMap(st ProviderStatus, raw []byte, topKey, envKey, wantCfg string) ProviderStatus {
	if len(strings.TrimSpace(string(raw))) == 0 {
		st.State = ProviderMissing
		return st
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		st.State = ProviderError
		st.Detail = fmt.Sprintf("invalid JSON in %s: %v", st.ConfigPath, err)
		return st
	}
	servers, _ := doc[topKey].(map[string]any)
	if len(servers) == 0 {
		st.State = ProviderMissing
		return st
	}
	for name, v := range servers {
		m, ok := v.(map[string]any)
		if !ok || !entryIsTincan(name, m) {
			continue
		}
		envMap, _ := m[envKey].(map[string]any)
		cfgStr, _ := envMap["TINCAN_CONFIG"].(string)
		st.ExistingConfig = cfgStr
		if cfgStr != "" && cleanAbs(cfgStr) == wantCfg {
			st.State = ProviderWired
		} else {
			st.State = ProviderSharedOther
		}
		return st
	}
	st.State = ProviderMissing
	return st
}

func inspectCodexTOML(st ProviderStatus, raw, wantCfg string) ProviderStatus {
	lines := strings.Split(raw, "\n")
	inTincan := false
	found := false
	existingCfg := ""
	for _, line := range lines {
		if segs, isHdr := parseTOMLTableHeader(line); isHdr {
			if isCodexTincanSection(segs) {
				inTincan = true
				found = true
			} else {
				inTincan = false
			}
			continue
		}
		if inTincan {
			if k, rhs, ok := strings.Cut(stripTOMLComment(line), "="); ok && strings.TrimSpace(k) == "TINCAN_CONFIG" {
				existingCfg = unquoteTOMLValue(rhs)
			}
		}
	}
	if !found {
		st.State = ProviderMissing
		return st
	}
	st.ExistingConfig = existingCfg
	if existingCfg != "" && cleanAbs(existingCfg) == wantCfg {
		st.State = ProviderWired
	} else {
		st.State = ProviderSharedOther
	}
	return st
}

func writeProviderConfig(tgt ProviderTarget, binary, tincanCfg string) error {
	mode := os.FileMode(0o600)
	if fi, err := os.Stat(tgt.ConfigPath); err == nil {
		mode = fi.Mode().Perm()
		if raw, err := os.ReadFile(tgt.ConfigPath); err == nil {
			_ = os.WriteFile(tgt.ConfigPath+".bak-tincan-t3", raw, mode)
		}
	}
	switch tgt.Format {
	case "mcpServers":
		return writeJSONProvider(tgt.ConfigPath, mode, "mcpServers", map[string]any{
			"command": binary,
			"args":    []string{"mcp"},
			"env": map[string]string{
				"TINCAN_CONFIG": tincanCfg,
			},
		})
	case "opencode":
		return writeJSONProvider(tgt.ConfigPath, mode, "mcp", map[string]any{
			"type":    "local",
			"command": []string{binary, "mcp"},
			"environment": map[string]string{
				"TINCAN_CONFIG": tincanCfg,
			},
			"enabled": true,
		})
	case "codex":
		return writeCodexProvider(tgt.ConfigPath, mode, binary, tincanCfg)
	default:
		return fmt.Errorf("unsupported provider format %s", tgt.Format)
	}
}

func writeJSONProvider(path string, mode os.FileMode, topKey string, entry map[string]any) error {
	doc := map[string]any{}
	if raw, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	servers, _ := doc[topKey].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["agent-tincan"] = entry
	doc[topKey] = servers

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return writeFileAtomicWithMode(path, out, mode)
}

func writeCodexProvider(path string, mode os.FileMode, binary, tincanCfg string) error {
	var raw string
	if b, err := os.ReadFile(path); err == nil {
		raw = string(b)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Strip only the exact agent-tincan table and its child tables (preserving
	// any other MCP servers, including ones whose names also contain "tincan").
	lines := strings.Split(raw, "\n")
	var kept []string
	skip := false
	for _, line := range lines {
		if segs, isHdr := parseTOMLTableHeader(line); isHdr {
			skip = isCodexAgentTincanSection(segs)
		}
		if !skip {
			kept = append(kept, line)
		}
	}
	base := strings.TrimRight(strings.Join(kept, "\n"), "\n")
	block := fmt.Sprintf("\n\n[mcp_servers.agent-tincan]\ncommand = %q\nargs = [\"mcp\"]\n\n[mcp_servers.agent-tincan.env]\nTINCAN_CONFIG = %q\n", binary, tincanCfg)
	var final string
	if base == "" {
		final = strings.TrimLeft(block, "\n")
	} else {
		final = base + block
	}
	return writeFileAtomicWithMode(path, []byte(final), mode)
}

func isCodexAgentTincanSection(segs []string) bool {
	return len(segs) >= 2 && segs[0] == "mcp_servers" && segs[1] == "agent-tincan"
}

func isCodexTincanSection(segs []string) bool {
	return len(segs) >= 2 && segs[0] == "mcp_servers" && strings.Contains(strings.ToLower(segs[1]), "tincan")
}

// parseTOMLTableHeader parses a TOML table header line such as
// `[mcp_servers."agent-tincan".env] # comment` into unquoted key segments.
// Array-of-tables headers (`[[...]]`) return (nil, true) so callers terminate
// any preceding table section cleanly.
func parseTOMLTableHeader(line string) ([]string, bool) {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "[") {
		return nil, false
	}
	if strings.HasPrefix(t, "[[") {
		return nil, true
	}
	var inQuote byte
	escaped := false
	closeIdx := -1
	for i := 1; i < len(t); i++ {
		ch := t[i]
		if inQuote != 0 {
			if inQuote == '"' && escaped {
				escaped = false
				continue
			}
			if inQuote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == ']' {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return nil, false
	}
	tail := strings.TrimSpace(t[closeIdx+1:])
	if tail != "" && !strings.HasPrefix(tail, "#") {
		return nil, false
	}
	inner := t[1:closeIdx]
	var segs []string
	var cur strings.Builder
	inQuote = 0
	escaped = false
	flush := func() {
		s := unquoteTOMLValue(cur.String())
		if s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		if inQuote != 0 {
			cur.WriteByte(ch)
			if inQuote == '"' && escaped {
				escaped = false
				continue
			}
			if inQuote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == '.' {
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return segs, true
}

func stripTOMLComment(line string) string {
	var inQuote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inQuote != 0 {
			if inQuote == '"' && escaped {
				escaped = false
				continue
			}
			if inQuote == '"' && ch == '\\' {
				escaped = true
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == '#' {
			return line[:i]
		}
	}
	return line
}

func unquoteTOMLValue(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var u string
		if err := json.Unmarshal([]byte(s), &u); err == nil {
			return u
		}
		return s[1 : len(s)-1]
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return s[1 : len(s)-1]
	}
	return s
}

func writeFileAtomicWithMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tincan-t3-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func entryIsTincan(name string, m map[string]any) bool {
	if strings.Contains(strings.ToLower(name), "tincan") {
		return true
	}
	switch cmd := m["command"].(type) {
	case string:
		return filepath.Base(cmd) == "tincan"
	case []any:
		if len(cmd) > 0 {
			if s, ok := cmd[0].(string); ok && filepath.Base(s) == "tincan" {
				return true
			}
		}
	}
	return false
}

func expandHomeDir(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func cleanAbs(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}
