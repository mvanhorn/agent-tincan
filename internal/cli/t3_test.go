package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/onboard"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/t3bridge"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

func TestOnboardKindT3Code(t *testing.T) {
	if !onboard.KnownKind(onboard.KindT3Code) {
		t.Fatal("KindT3Code not in KnownKind")
	}
	if onboard.RuntimeKind("t3") != onboard.KindT3Code || onboard.RuntimeKind("t3-code") != onboard.KindT3Code {
		t.Fatalf("unexpected RuntimeKind for t3: %q", onboard.RuntimeKind("t3"))
	}
	if got := onboard.StockGoodAt("t3", ""); got == "" || len(got) > 120 {
		t.Fatalf("StockGoodAt(t3) invalid (len=%d): %q", len(got), got)
	}
	kit, err := onboard.Build(onboard.Options{
		RelayURL: "http://tincan-relay",
		Owner:    "Matt",
		Roster:   []onboard.Member{{Name: "t3", Kind: onboard.KindT3Code}},
	})
	if err != nil {
		t.Fatalf("onboard.Build: %v", err)
	}
	if len(kit.Agents) != 1 || kit.Agents[0].Kind != onboard.KindT3Code || kit.Agents[0].Wake != "wait" {
		t.Fatalf("unexpected t3 agent block: %+v", kit.Agents)
	}
	for _, want := range []string{"worktree:", "switch <thread>", "fork <thread>"} {
		if !strings.Contains(kit.Agents[0].Instructions, want) {
			t.Fatalf("t3 instructions missing %q: %q", want, kit.Agents[0].Instructions)
		}
	}
}

func TestT3ServicePlistAndSystemd(t *testing.T) {
	plist := t3ServicePlist(t3ServiceOptions{
		binary:          "/Users/test/bin/tincan",
		config:          "/Users/test/.config/tincan/t3.json",
		path:            "/usr/local/bin:/usr/bin",
		home:            "/Users/test",
		t3URL:           "http://127.0.0.1:3773",
		defaultProj:     "agent-tincan & co",
		defaultProvider: "claudeAgent",
		defaultModel:    "claude-sonnet-5-5",
		runtimeMode:     "full-access",
		notifyExpiry:    "grokbot",
	})
	for _, want := range []string{
		"<string>com.agenttincan.t3</string>",
		"<string>serve</string>",
		"<string>--t3-url</string>",
		"<string>agent-tincan &amp; co</string>",
		"<string>--default-provider</string>",
		"<string>claudeAgent</string>",
		"<string>--default-model</string>",
		"<string>claude-sonnet-5-5</string>",
		"<string>--runtime-mode</string>",
		"<string>full-access</string>",
		"<string>--notify-expiry</string>",
		"<string>grokbot</string>",
		"<key>ProcessType</key>\n  <string>Interactive</string>",
		"tincan-t3.log",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}
	if strings.Contains(plist, "<string>Background</string>") {
		t.Errorf("plist should not use Background ProcessType:\n%s", plist)
	}

	unit := t3ServiceSystemd(t3ServiceOptions{
		binary: "/usr/local/bin/tincan",
		config: "/home/u/.config/tincan/t3.json",
		path:   "/usr/local/bin:/usr/bin",
	})
	if !strings.Contains(unit, "ExecStart=") || !strings.Contains(unit, "t3 serve") {
		t.Fatalf("unexpected systemd unit:\n%s", unit)
	}
}

func TestT3WatchAndUnwatchCLI(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "t3.json")

	cmd := Root()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"t3", "watch", "https://app.t3.codes/threads/env-1/thr-88", "--notify", "grokbot", "--note", "overnight", "--config", cfgPath})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("t3 watch: %v", err)
	}
	snap, err := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath)).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Watches["thr-88"]) != 1 || snap.Watches["thr-88"][0].NotifyAgent != "grokbot" {
		t.Fatalf("watch not persisted: %+v", snap.Watches)
	}

	cmd2 := Root()
	cmd2.SetOut(&out)
	cmd2.SetArgs([]string{"t3", "unwatch", "thr-88", "--config", cfgPath})
	if err := cmd2.Execute(); err != nil {
		t.Fatalf("t3 unwatch: %v", err)
	}
	snap2, err := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath)).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Watches["thr-88"]) != 0 {
		t.Fatalf("watch not removed: %+v", snap2.Watches)
	}
}

func TestT3DoctorJSONNeverLeaksToken(t *testing.T) {
	const secretTok = "super-secret-t3-token-do-not-print"
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")

	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	cfgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "t3.json")
	if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: t3Relay.Base()}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("MCP-Method") {
		case "events/stream":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\"params\":{\"cursor\":\"c1\",\"heartbeatMs\":5000}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			return
		default:
			w.Header().Set("Content-Type", "application/json")
			events := make([]map[string]any, 0, len(t3bridge.WatchedMilestoneEvents))
			for _, name := range t3bridge.WatchedMilestoneEvents {
				events = append(events, map[string]any{"name": name})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"_meta":  map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "T3 Code", "version": "0.1.13"}},
					"events": events,
				},
			})
		}
	}))
	defer srv.Close()

	if err := t3bridge.SaveAuth(t3bridge.AuthPathForConfig(cfgPath), t3bridge.AuthConfig{
		Origin:    srv.URL,
		Token:     secretTok,
		IssuedAt:  time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(10 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	setHome(t, home)
	cmd := Root()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"t3", "doctor", "--config", cfgPath, "--t3-home", t3Home, "--t3-url", srv.URL, "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("t3 doctor --json failed: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), secretTok) {
		t.Fatalf("t3 doctor leaked bearer token:\n%s", out.String())
	}
	var rep struct {
		OK     bool    `json:"ok"`
		Checks []check `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("invalid doctor JSON: %v\n%s", err, out.String())
	}
	if !rep.OK {
		t.Fatalf("expected ok=true, got %+v", rep)
	}
}

func TestRecordT3OutboundResult(t *testing.T) {
	dir := t.TempDir()
	codexCfg := filepath.Join(dir, "codex.json")
	rs := t3bridge.NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	recordT3OutboundResult(rs, "thr-9", "codex", codexCfg, client.Result{
		Request: envelope.Request{ID: "req-pending", To: "grokbot", Body: "Check deploy status\nfor staging"},
		Status:  envelope.StatusQueued,
	})
	rt, ok, err := rs.Lookup("req-pending")
	if err != nil || !ok || rt.ThreadID != "thr-9" || rt.InlineDone || rt.FromAgent != "codex" || rt.PromptSnippet != "Check deploy status for staging" {
		t.Fatalf("pending route mismatch: %+v, %v, %v", rt, ok, err)
	}

	recordT3OutboundResult(rs, "thr-9", "codex", codexCfg, client.Result{
		Request: envelope.Request{ID: "req-pending", To: "grokbot"},
		Status:  envelope.StatusAnswered,
	})
	rt, ok, err = rs.Lookup("req-pending")
	if err != nil || !ok || !rt.InlineDone {
		t.Fatalf("expected inline done marked: %+v, %v, %v", rt, ok, err)
	}
}

func TestResolveT3OriginPrefersSavedAuthOverLocal(t *testing.T) {
	t3Home := t.TempDir()
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ud, "server-runtime.json"), []byte(`{"origin":"http://127.0.0.1:3773"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Saved remote OAuth origin must beat local server-runtime.json so remote
	// tokens are never sent to a local T3 instance.
	got, err := resolveT3Origin("", t3Home, t3bridge.AuthConfig{Origin: "https://t3.example.ts.net"})
	if err != nil || got != "https://t3.example.ts.net" {
		t.Fatalf("resolveT3Origin with saved remote auth = (%q, %v), want https://t3.example.ts.net", got, err)
	}
	// Explicit --t3-url beats both.
	gotFlag, err := resolveT3Origin("https://override.example.ts.net", t3Home, t3bridge.AuthConfig{Origin: "https://t3.example.ts.net"})
	if err != nil || gotFlag != "https://override.example.ts.net" {
		t.Fatalf("resolveT3Origin with flag = (%q, %v)", gotFlag, err)
	}
	// Initial login (empty AuthConfig) falls back to local server-runtime.json.
	gotLocal, err := resolveT3Origin("", t3Home, t3bridge.AuthConfig{})
	if err != nil || gotLocal != "http://127.0.0.1:3773" {
		t.Fatalf("resolveT3Origin local fallback = (%q, %v)", gotLocal, err)
	}
}

func TestT3LateReplyRoutingDoesNotAffectNeighborConfigs(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t3Cfg := filepath.Join(dir, "t3-studio.json")
	claudeCfg := filepath.Join(dir, "claude.json")
	if err := t3bridge.SaveAuth(t3bridge.AuthPathForConfig(t3Cfg), t3bridge.AuthConfig{
		Origin:     "http://127.0.0.1:3773",
		Token:      "tok",
		Agent:      "t3-studio",
		ConfigPath: t3Cfg,
		IssuedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	if !t3LateReplyRoutingActive(t3Cfg, client.Config{Agent: "t3-studio"}) {
		t.Fatal("expected custom-named T3 bridge config to activate T3 late-reply routing")
	}
	if t3LateReplyRoutingActive(claudeCfg, client.Config{Agent: "claude"}) {
		t.Fatal("standalone claude.json sharing directory with t3-auth.json must NOT activate T3 routing")
	}
	// However, standalone claude.json inside a T3 thread SHOULD discover the shared
	// t3-routes.json path so tincan t3 serve can deliver its late replies via Get().
	routesPath, ok := t3BridgeRoutesPath(claudeCfg, client.Config{Agent: "claude"})
	if !ok || routesPath != t3bridge.RoutesPathForConfig(t3Cfg) {
		t.Fatalf("t3BridgeRoutesPath(claudeCfg) = (%q, %v), want %q", routesPath, ok, t3bridge.RoutesPathForConfig(t3Cfg))
	}
}

// realT3PairingOutput is the shape `T3 Code (Nightly) ... auth pairing create`
// printed on macOS, including the server's startup warnings.
const realT3PairingOutput = `[16:03:16.896] WARN (#28): Database migration history diverges from this build. {
  divergent: [
    '103:IssueTrackerAdditionalScopes (unknown to this build)'
  ]
}
Issued client pairing token 93b208d3-34d7-4ece-9bef-2edc8652a41b.
Token: 3DJDQ7XK
Expires at: 2026-12-03T00:06:52.051Z
`

func TestParseT3PairingCode(t *testing.T) {
	realExpiry := time.Date(2026, 12, 3, 0, 6, 52, 51e6, time.UTC).Local().Format("2006-01-02 15:04 MST")
	cases := []struct {
		in, wantCode, wantExpires string
	}{
		{realT3PairingOutput, "3DJDQ7XK", realExpiry},
		{"Created pairing code\nCode: ABCD-1234\nExpires in 10m", "ABCD-1234", ""},
		{"Pairing code: 987654\n", "987654", ""},
		{"XYZZY99\n", "XYZZY99", ""},
		{"https://app.t3.codes/pair\n", "", ""},
		{"Expires at: soon\n", "", ""},
	}
	for _, tc := range cases {
		got := parseT3PairingCode(tc.in)
		if got.Code != tc.wantCode || got.Expires != tc.wantExpires {
			t.Errorf("parseT3PairingCode(%q) = %+v, want code %q expires %q", tc.in, got, tc.wantCode, tc.wantExpires)
		}
	}
	if s := parseT3PairingCode(realT3PairingOutput).String(); s != "3DJDQ7XK (expires "+realExpiry+")" {
		t.Errorf("String() = %q", s)
	}
}

func TestT3MacAppPairingCandidates(t *testing.T) {
	apps := t.TempDir()
	mkFile := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Nightly and Beta are complete bundles; app.asar is a plain file, as in a real install.
	for _, app := range []string{"T3 Code (Nightly)", "T3 Code (Beta)"} {
		mkFile(filepath.Join(apps, app+".app", "Contents", "MacOS", app))
		mkFile(filepath.Join(apps, app+".app", "Contents", "Resources", "app.asar"))
	}
	// Stable has a binary but no app.asar, so it is skipped.
	mkFile(filepath.Join(apps, "T3 Code.app", "Contents", "MacOS", "T3 Code"))

	got := t3MacAppPairingCandidates(apps, t3MacAppNames)
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(got), got)
	}
	for i, app := range []string{"T3 Code (Nightly)", "T3 Code (Beta)"} {
		c := got[i]
		if want := filepath.Join(apps, app+".app", "Contents", "MacOS", app); c.bin != want {
			t.Errorf("candidate %d bin = %q, want %q", i, c.bin, want)
		}
		wantEntry := filepath.Join(apps, app+".app", "Contents", "Resources", "app.asar", "apps", "server", "dist", "bin.mjs")
		if len(c.args) != 4 || c.args[0] != wantEntry || strings.Join(c.args[1:], " ") != "auth pairing create" {
			t.Errorf("candidate %d args = %q", i, c.args)
		}
		if !slices.Contains(c.env, "ELECTRON_RUN_AS_NODE=1") {
			t.Errorf("candidate %d env lacks ELECTRON_RUN_AS_NODE=1", i)
		}
	}
}

func TestRunT3PairingCandidates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script")
	}
	dir := t.TempDir()
	script := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	failing := script("fail.sh", "echo 'Token: NOPE1234'\nexit 1\n")
	empty := script("empty.sh", "echo 'nothing here'\n")
	good := script("good.sh", "cat <<'OUT'\n"+realT3PairingOutput+"OUT\n")
	got := runT3PairingCandidates(context.Background(), []t3PairingCmd{
		{bin: filepath.Join(dir, "missing")},
		{bin: failing},
		{bin: empty},
		{bin: good},
	}, 5*time.Second)
	if got.Code != "3DJDQ7XK" || got.Expires == "" {
		t.Fatalf("runT3PairingCandidates = %+v, want code 3DJDQ7XK with expiry", got)
	}
	if got := runT3PairingCandidates(context.Background(), nil, time.Second); got.String() != "" {
		t.Fatalf("no candidates = %q, want empty", got.String())
	}
}

func TestT3DoctorModeCeilingCheck(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")

	for _, tc := range []struct {
		ceiling    string
		wantStatus string
	}{
		{"approval-required", "warn"},
		{"full-access", "ok"},
	} {
		home := t.TempDir()
		t3Home := filepath.Join(home, ".t3")
		cfgDir := filepath.Join(home, ".config", "tincan")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "t3.json")
		if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: t3Relay.Base()}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Header.Get("MCP-Method") {
			case "events/stream":
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\"params\":{\"cursor\":\"c1\",\"heartbeatMs\":5000}}\n\n"))
			case "tools/call":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result": map[string]any{
						"isError":           false,
						"structuredContent": map[string]any{"runtimeMode": tc.ceiling, "providers": []any{}},
					},
				})
			default:
				w.Header().Set("Content-Type", "application/json")
				events := make([]map[string]any, 0, len(t3bridge.WatchedMilestoneEvents))
				for _, name := range t3bridge.WatchedMilestoneEvents {
					events = append(events, map[string]any{"name": name})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"result": map[string]any{
						"_meta":  map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "T3 Code", "version": "0.1.13"}},
						"events": events,
					},
				})
			}
		}))
		if err := t3bridge.SaveAuth(t3bridge.AuthPathForConfig(cfgPath), t3bridge.AuthConfig{
			Origin:   srv.URL,
			Token:    "tok",
			IssuedAt: time.Now().UTC(),
		}); err != nil {
			srv.Close()
			t.Fatal(err)
		}
		setHome(t, home)
		checks, _ := runT3DoctorChecks(t.Context(), home, t3Home, cfgPath, srv.URL)
		srv.Close()
		var got check
		for _, c := range checks {
			if c.Name == "t3 mode ceiling" {
				got = c
			}
		}
		if got.Status != tc.wantStatus {
			t.Fatalf("ceiling %q: got status=%q detail=%q, want %q", tc.ceiling, got.Status, got.Detail, tc.wantStatus)
		}
	}
}

func TestT3DoctorFailsOnMissingEventsOrBrokenStream(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")

	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	cfgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "t3.json")
	if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: t3Relay.Base()}); err != nil {
		t.Fatal(err)
	}

	// Server advertises empty events list -> doctor must fail t3 events check.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"_meta":  map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "T3 Code", "version": "0.1.13"}},
				"events": []map[string]any{},
			},
		})
	}))
	defer srv.Close()

	if err := t3bridge.SaveAuth(t3bridge.AuthPathForConfig(cfgPath), t3bridge.AuthConfig{
		Origin:   srv.URL,
		Token:    "tok",
		IssuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	setHome(t, home)
	checks, _ := runT3DoctorChecks(t.Context(), home, t3Home, cfgPath, srv.URL)
	var evCheck check
	for _, c := range checks {
		if c.Name == "t3 events" {
			evCheck = c
		}
	}
	if evCheck.Status != "fail" || !strings.Contains(evCheck.Detail, "missing required MCP events") {
		t.Fatalf("expected missing events failure, got %+v", evCheck)
	}
}

func TestT3BridgeLoggerDynamicTimestamps(t *testing.T) {
	t.Setenv("JOURNAL_STREAM", "")
	t.Setenv("INVOCATION_ID", "")
	var buf bytes.Buffer
	now := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	logger := newT3BridgeLogger(&buf, func() time.Time { return now })
	logger.Printf("first line")
	now = now.Add(2 * time.Minute)
	logger.Printf("second line")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 log lines, got %d: %q", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "08:00:00") || !strings.Contains(lines[1], "08:02:00") {
		t.Fatalf("expected advancing per-line timestamps, got:\n%s\n%s", lines[0], lines[1])
	}
}

func TestT3BridgeRoutesPathFallsBackToDefaultT3DirForOSConfig(t *testing.T) {
	base := t.TempDir()
	osCfgDir := filepath.Join(base, "Library", "Application Support", "tincan")
	t3CfgDir := filepath.Join(base, ".config", "tincan")
	otherDir := filepath.Join(base, "unrelated")
	for _, d := range []string{osCfgDir, t3CfgDir, otherDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	origT3 := defaultT3ConfigDirFunc
	origOS := defaultOSConfigDirFunc
	defaultT3ConfigDirFunc = func() string { return t3CfgDir }
	defaultOSConfigDirFunc = func() string { return osCfgDir }
	t.Cleanup(func() {
		defaultT3ConfigDirFunc = origT3
		defaultOSConfigDirFunc = origOS
	})

	osCfgPath := filepath.Join(osCfgDir, "client.json")
	cfg := client.Config{Agent: "claude-code"}

	// Without t3-auth.json or t3-state.json in t3CfgDir, no routes path is returned.
	if got, ok := t3BridgeRoutesPath(osCfgPath, cfg); ok {
		t.Fatalf("expected no routes path before t3 auth exists, got %q", got)
	}

	// Once t3-auth.json exists in ~/.config/tincan, the default OS config resolves there.
	if err := os.WriteFile(filepath.Join(t3CfgDir, t3bridge.DefaultAuthFileName), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := t3BridgeRoutesPath(osCfgPath, cfg)
	want := filepath.Join(t3CfgDir, t3bridge.DefaultRoutesFileName)
	if !ok || cleanAbsPath(got) != cleanAbsPath(want) {
		t.Fatalf("t3BridgeRoutesPath(osCfgPath) = (%q, %v), want (%q, true)", got, ok, want)
	}

	// An unrelated custom config directory must NOT fall back to ~/.config/tincan.
	if gotOther, okOther := t3BridgeRoutesPath(filepath.Join(otherDir, "custom.json"), cfg); okOther {
		t.Fatalf("unrelated dir should not fall back to default t3 dir, got %q", gotOther)
	}
}

func TestResolveT3ConfigPathGuardAgainstStrayEnv(t *testing.T) {
	base := t.TempDir()
	t3Dir := filepath.Join(base, ".config", "tincan")
	if err := os.MkdirAll(t3Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t3Cfg := filepath.Join(t3Dir, "t3.json")
	codexCfg := filepath.Join(t3Dir, "codex.json")
	customT3Cfg := filepath.Join(base, "t3-work.json")
	if err := client.SaveConfigTo(t3Cfg, client.Config{Agent: "t3", Relay: "http://relay"}); err != nil {
		t.Fatal(err)
	}
	if err := client.SaveConfigTo(codexCfg, client.Config{Agent: "codex", Relay: "http://relay"}); err != nil {
		t.Fatal(err)
	}
	if err := client.SaveConfigTo(customT3Cfg, client.Config{Agent: "t3-work", Relay: "http://relay"}); err != nil {
		t.Fatal(err)
	}

	origT3 := defaultT3ConfigDirFunc
	defaultT3ConfigDirFunc = func() string { return t3Dir }
	t.Cleanup(func() { defaultT3ConfigDirFunc = origT3 })

	// TINCAN_CONFIG pointing to a standalone teammate falls back to ~/.config/tincan/t3.json.
	t.Setenv("TINCAN_CONFIG", codexCfg)
	got, note := resolveT3ConfigPathWithNote("")
	if cleanAbsPath(got) != cleanAbsPath(t3Cfg) || note == "" {
		t.Fatalf("resolveT3ConfigPathWithNote(stray codex env) = (%q, %q), want (%q, non-empty note)", got, note, t3Cfg)
	}

	// Explicit --config always wins even when pointing to a non-t3 teammate.
	gotFlag, noteFlag := resolveT3ConfigPathWithNote(codexCfg)
	if cleanAbsPath(gotFlag) != cleanAbsPath(codexCfg) || noteFlag != "" {
		t.Fatalf("resolveT3ConfigPathWithNote(explicit flag) = (%q, %q), want (%q, \"\")", gotFlag, noteFlag, codexCfg)
	}

	// Custom t3-* teammate via TINCAN_CONFIG is preserved.
	t.Setenv("TINCAN_CONFIG", customT3Cfg)
	gotCustom, noteCustom := resolveT3ConfigPathWithNote("")
	if cleanAbsPath(gotCustom) != cleanAbsPath(customT3Cfg) || noteCustom != "" {
		t.Fatalf("resolveT3ConfigPathWithNote(custom t3 env) = (%q, %q), want (%q, \"\")", gotCustom, noteCustom, customT3Cfg)
	}
}

func TestResolveT3RuntimeModeAndRequiredModeFlags(t *testing.T) {
	if got, err := resolveT3RuntimeModeFlags("yolo", false, "full-access"); err != nil || got != "full-access" {
		t.Fatalf("resolveT3RuntimeModeFlags(yolo) = (%q, %v)", got, err)
	}
	if got, err := resolveT3RuntimeModeFlags("supervised", false, "full-access"); err != nil || got != "approval-required" {
		t.Fatalf("resolveT3RuntimeModeFlags(supervised) = (%q, %v)", got, err)
	}
	if got, err := resolveT3RuntimeModeFlags("full-access", true, "full-access"); err != nil || got != "full-access" {
		t.Fatalf("resolveT3RuntimeModeFlags(full-access, yolo=true) = (%q, %v)", got, err)
	}
	if _, err := resolveT3RuntimeModeFlags("supervised", true, "full-access"); err == nil {
		t.Fatal("expected error combining --yolo with --runtime-mode supervised")
	}

	if got, err := resolveT3RequiredModeFlags("", true); err != nil || got != "full-access" {
		t.Fatalf("resolveT3RequiredModeFlags(fullAccess=true) = (%q, %v)", got, err)
	}
	if got, err := resolveT3RequiredModeFlags("yolo", false); err != nil || got != "full-access" {
		t.Fatalf("resolveT3RequiredModeFlags(yolo) = (%q, %v)", got, err)
	}
	if _, err := resolveT3RequiredModeFlags("inherit", false); err == nil {
		t.Fatal("expected error for --require-mode inherit")
	}
	if _, err := resolveT3RequiredModeFlags("supervised", true); err == nil {
		t.Fatal("expected error combining --full-access with --require-mode supervised")
	}
}

func TestT3AuthRequireFullAccessAndAutoRestart(t *testing.T) {
	var currentCeiling string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("MCP-Method") == "tools/call" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": map[string]any{
					"isError":           false,
					"structuredContent": map[string]any{"runtimeMode": currentCeiling, "providers": []any{}},
				},
			})
			return
		}
		events := make([]map[string]any, 0, len(t3bridge.WatchedMilestoneEvents))
		for _, name := range t3bridge.WatchedMilestoneEvents {
			events = append(events, map[string]any{"name": name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"_meta":  map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "T3 Code", "version": "0.1.14"}},
				"events": events,
			},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "t3.json")
	if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: "http://relay"}); err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(dir, "tok.txt")
	if err := os.WriteFile(tokFile, []byte("test-bearer-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	authPath := t3bridge.AuthPathForConfig(cfgPath)

	restartCalls := 0
	origRestarter := t3ServiceRestarter
	t3ServiceRestarter = func(_ context.Context, gotCfg string) (bool, string, error) {
		restartCalls++
		if cleanAbsPath(gotCfg) != cleanAbsPath(cfgPath) {
			t.Errorf("restarter got cfgPath=%q, want %q", gotCfg, cfgPath)
		}
		return true, "Restarted com.agenttincan.t3 so the new credentials take effect immediately.", nil
	}
	t.Cleanup(func() { t3ServiceRestarter = origRestarter })

	// 1. Clamped token with --full-access fails without writing t3-auth.json or restarting.
	currentCeiling = "approval-required"
	cmd1 := t3AuthCmd()
	var out1 bytes.Buffer
	cmd1.SetOut(&out1)
	cmd1.SetErr(&out1)
	cmd1.SetArgs([]string{"--config", cfgPath, "--t3-url", srv.URL, "--token-file", tokFile, "--full-access"})
	err := cmd1.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), `narrower than required "full-access"`) {
		t.Fatalf("expected ceiling mismatch error, got err=%v output=%q", err, out1.String())
	}
	if _, statErr := os.Stat(authPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected %s not to be written on failed --full-access check, statErr=%v", authPath, statErr)
	}
	if restartCalls != 0 {
		t.Fatalf("expected 0 restarts on failed auth, got %d", restartCalls)
	}

	// 2. Full-access token with --yolo saves credentials and restarts the service.
	currentCeiling = "full-access"
	cmd2 := t3AuthCmd()
	var out2 bytes.Buffer
	cmd2.SetOut(&out2)
	cmd2.SetErr(&out2)
	cmd2.SetArgs([]string{"--config", cfgPath, "--t3-url", srv.URL, "--token-file", tokFile, "--yolo"})
	if err := cmd2.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("expected --yolo auth to succeed: %v\n%s", err, out2.String())
	}
	saved, err := t3bridge.LoadAuth(authPath)
	if err != nil || saved.RuntimeModeCeiling != "full-access" {
		t.Fatalf("saved auth = (%+v, %v), want ceiling full-access", saved, err)
	}
	if restartCalls != 1 {
		t.Fatalf("expected 1 service restart after saving auth, got %d", restartCalls)
	}
	if !strings.Contains(out2.String(), "Restarted com.agenttincan.t3") {
		t.Fatalf("expected restart confirmation in output: %q", out2.String())
	}

	// 3. --no-restart skips restarting the service.
	cmd3 := t3AuthCmd()
	var out3 bytes.Buffer
	cmd3.SetOut(&out3)
	cmd3.SetErr(&out3)
	cmd3.SetArgs([]string{"--config", cfgPath, "--t3-url", srv.URL, "--token-file", tokFile, "--full-access", "--no-restart"})
	if err := cmd3.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("expected --no-restart auth to succeed: %v", err)
	}
	if restartCalls != 1 {
		t.Fatalf("expected --no-restart not to restart service, got %d calls", restartCalls)
	}
}

// T3 Code refuses a redirect that is neither https nor on loopback, so
// --remote-approve keeps the callback on loopback and prints how to reach it.
func TestT3AuthRemoteApproveKeepsCallbackOnLoopback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as tailscale")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tailscale"), []byte("#!/bin/sh\necho 100.64.0.7\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("T3_ACP_MCP_NODE", "/bin/echo")
	t.Setenv("T3_ACP_MCP_ENTRYPOINT", "Token: ABCD1234")

	redirects := make(chan string, 1)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp":
			_ = json.NewEncoder(w).Encode(map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint":         srv.URL + "/token",
				"registration_endpoint":  srv.URL + "/register",
			})
		case "/register":
			var body struct {
				RedirectURIs []string `json:"redirect_uris"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.RedirectURIs) != 1 {
				http.Error(w, "bad registration", http.StatusBadRequest)
				return
			}
			redirect := body.RedirectURIs[0]
			if !strings.HasPrefix(redirect, "https://") && !isLoopbackURL(redirect) {
				http.Error(w, "Redirect URIs must be https, or http on localhost, 127.0.0.1 or [::1]", http.StatusBadRequest)
				return
			}
			redirects <- redirect
			_ = json.NewEncoder(w).Encode(map[string]any{"client_id": "c"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfgPath := filepath.Join(t.TempDir(), "t3.json")
	if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: "http://relay"}); err != nil {
		t.Fatal(err)
	}
	cmd := t3AuthCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", cfgPath, "--t3-url", srv.URL, "--remote-approve", "--no-restart"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(t.Context()) }()

	var redirect string
	select {
	case redirect = <-redirects:
	case err := <-done:
		t.Fatalf("auth ended before T3 Code took the callback: %v\n%s", err, out.String())
	}
	// Deny it, which ends the command once it has printed what to do.
	resp, err := http.Get(redirect + "?error=access_denied")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("want the denial, got %v", err)
	}
	u, err := url.Parse(redirect)
	if err != nil {
		t.Fatal(err)
	}
	if want := "ssh -N -L " + u.Host + ":" + u.Host + " 100.64.0.7\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, out.String())
	}
}

func TestT3ServiceConfigPathExactMatch(t *testing.T) {
	backupCfg := "/configs/a & b/t3.json.backup"
	exactCfg := "/configs/a & b/t3.json"

	plistBackup := t3ServicePlist(t3ServiceOptions{
		binary: "/usr/local/bin/tincan",
		config: backupCfg,
		path:   "/usr/bin:/bin",
		home:   "/Users/test",
	})
	if !t3ServiceMatchesConfig(plistBackup, backupCfg, "darwin") {
		t.Fatalf("plist should match exact config %q", backupCfg)
	}
	if t3ServiceMatchesConfig(plistBackup, exactCfg, "darwin") {
		t.Fatalf("plist for %q must not match prefix path %q", backupCfg, exactCfg)
	}

	unitBackup := t3ServiceSystemd(t3ServiceOptions{
		binary: "/usr/local/bin/tincan",
		config: backupCfg,
		path:   "/usr/bin:/bin",
		home:   "/home/test",
	})
	if !t3ServiceMatchesConfig(unitBackup, backupCfg, "linux") {
		t.Fatalf("systemd unit should match exact config %q", backupCfg)
	}
	if t3ServiceMatchesConfig(unitBackup, exactCfg, "linux") {
		t.Fatalf("systemd unit for %q must not match prefix path %q", backupCfg, exactCfg)
	}
}

func TestT3ModeCeilingCheck(t *testing.T) {
	cfg := "/home/u/.config/tincan/t3.json"
	for _, tc := range []struct {
		name                    string
		saved, live, threadMode string
		liveErr                 error
		wantOK                  bool
		wantStatus              string
		wantDetail, wantFix     string
	}{
		{name: "live approval-required, nothing saved", live: "approval-required", wantOK: true, wantStatus: "warn",
			wantDetail: "approval-required (live from T3 Code; t3-auth.json records none", wantFix: "tincan t3 auth --full-access --config " + cfg + "` and choose Full access"},
		{name: "full-access covers", saved: "full-access", live: "full-access", wantOK: true, wantStatus: "ok", wantDetail: "covers full-access threads"},
		{name: "saved differs from live", saved: "full-access", live: "approval-required", wantOK: true, wantStatus: "warn", wantDetail: "t3-auth.json says full-access"},
		{name: "live unreadable falls back to saved", saved: "approval-required", liveErr: errors.New("boom"), wantOK: true, wantStatus: "warn", wantDetail: "saved in t3-auth.json"},
		{name: "approval-required threads are covered", live: "approval-required", threadMode: "approval-required", wantOK: true, wantStatus: "ok"},
		{name: "auto ceiling below full-access", live: "auto", wantOK: true, wantStatus: "warn", wantDetail: "runtime_mode_escalation_denied"},
		{name: "nothing known, no error", wantOK: false},
		{name: "nothing known, error", liveErr: errors.New("boom"), wantOK: true, wantStatus: "warn", wantDetail: "records no ceiling"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := t3ModeCeilingCheck(tc.saved, tc.live, tc.liveErr, tc.threadMode, cfg)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (%+v)", ok, tc.wantOK, c)
			}
			if !ok {
				return
			}
			if c.Status != tc.wantStatus || !strings.Contains(c.Detail, tc.wantDetail) || !strings.Contains(c.Fix, tc.wantFix) {
				t.Fatalf("check = %+v, want status %q detail ~%q fix ~%q", c, tc.wantStatus, tc.wantDetail, tc.wantFix)
			}
		})
	}
}

func TestT3ServiceRuntimeModeReadsPlist(t *testing.T) {
	home := t.TempDir()
	if got := t3ServiceRuntimeMode(home); got != "full-access" {
		t.Fatalf("no plist: got %q, want full-access", got)
	}
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	plist := t3ServicePlist(t3ServiceOptions{binary: "/usr/local/bin/tincan", config: "/c/t3.json", runtimeMode: "auto"})
	if err := os.WriteFile(filepath.Join(dir, t3ServiceLabel+".plist"), []byte(plist), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := t3ServiceRuntimeMode(home); got != "auto" {
		t.Fatalf("plist with --runtime-mode auto: got %q\n%s", got, plist)
	}
}

func TestT3ServiceRuntimeModeReadsSystemdUnit(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unit := t3ServiceSystemd(t3ServiceOptions{binary: "/usr/local/bin/tincan", config: "/c/t3.json", runtimeMode: "auto-accept-edits"})
	if err := os.WriteFile(filepath.Join(dir, "tincan-t3.service"), []byte(unit), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := t3ServiceRuntimeMode(home); got != "auto-accept-edits" {
		t.Fatalf("unit with --runtime-mode auto-accept-edits: got %q\n%s", got, unit)
	}
	// An auto ceiling under an auto unit is not a false Full access warning.
	c, ok := t3ModeCeilingCheck("", "auto", nil, "auto", "/c/t3.json")
	if !ok || c.Status != "ok" {
		t.Fatalf("auto ceiling under auto threads = %+v", c)
	}
}

func TestRecordT3RuntimeModeCeilingBackfillsAuth(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"result": map[string]any{
				"isError":           false,
				"structuredContent": map[string]any{"runtimeMode": "approval-required", "providers": []any{}},
			},
		})
	}))
	defer srv.Close()
	dir := t.TempDir()
	authPath := filepath.Join(dir, "t3-auth.json")
	auth := t3bridge.AuthConfig{Origin: srv.URL, Token: "tok", IssuedAt: time.Now().UTC()}
	if err := t3bridge.SaveAuth(authPath, auth); err != nil {
		t.Fatal(err)
	}
	mcpCli, err := t3bridge.NewMCPClient(srv.URL, "tok", "test")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	recordT3RuntimeModeCeiling(t.Context(), mcpCli, authPath, &auth, "full-access", "/c/t3.json", log.New(&logs, "", 0))
	saved, err := t3bridge.LoadAuth(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if saved.RuntimeModeCeiling != "approval-required" || saved.Token != "tok" {
		t.Fatalf("saved auth ceiling = %q (token kept %v)", saved.RuntimeModeCeiling, saved.Token == "tok")
	}
	if !strings.Contains(logs.String(), "WARNING token runtime-mode ceiling is approval-required") || !strings.Contains(logs.String(), "tincan t3 auth --full-access --config /c/t3.json") {
		t.Fatalf("missing ceiling warning:\n%s", logs.String())
	}

	// If `tincan t3 auth --no-restart` writes a newer token while Capabilities
	// is in flight, recordT3RuntimeModeCeiling must NOT overwrite the new token.
	renewed := t3bridge.AuthConfig{
		Origin:             srv.URL,
		Token:              "fresh-full-access-tok",
		RuntimeModeCeiling: "full-access",
		IssuedAt:           time.Now().UTC(),
	}
	if err := t3bridge.SaveAuth(authPath, renewed); err != nil {
		t.Fatal(err)
	}
	staleAuth := t3bridge.AuthConfig{Origin: srv.URL, Token: "tok", IssuedAt: time.Now().UTC()}
	recordT3RuntimeModeCeiling(t.Context(), mcpCli, authPath, &staleAuth, "full-access", "/c/t3.json", log.New(&logs, "", 0))
	after, err := t3bridge.LoadAuth(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Token != "fresh-full-access-tok" || after.RuntimeModeCeiling != "full-access" {
		t.Fatalf("startup ceiling probe clobbered renewed auth: got ceiling=%q tokenMatched=%v", after.RuntimeModeCeiling, after.Token == "fresh-full-access-tok")
	}
}

func TestT3DoctorWarnsOnUnlinkedCCSwapAntigravitySession(t *testing.T) {
	home := t.TempDir()
	t3Home := filepath.Join(home, ".t3")
	ud := filepath.Join(t3Home, "userdata")
	if err := os.MkdirAll(ud, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(home, ".config", "tincan")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "t3.json")
	if err := client.SaveConfigTo(cfgPath, client.Config{Agent: "t3", Relay: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}

	wrapper := filepath.Join(home, ".local", "share", "agy-auto", "agy")
	if err := os.MkdirAll(filepath.Dir(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec ccswap agy run --auto-pick -- \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	settingsRaw, _ := json.Marshal(map[string]any{
		"providerInstances": map[string]any{
			"antigravity": map[string]any{
				"driver":      "antigravity",
				"displayName": "Antigravity (auto)",
				"enabled":     true,
				"config":      map[string]any{"binaryPath": wrapper},
			},
		},
	})
	if err := os.WriteFile(filepath.Join(ud, "settings.json"), settingsRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	brokenDir := filepath.Join(home, ".claude-swap-backup", "agy", "sessions", "1-broken", "config")
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenFile := filepath.Join(brokenDir, "mcp_config.json")
	if err := os.WriteFile(brokenFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	setHome(t, home)
	checks, _ := runT3DoctorChecks(t.Context(), home, t3Home, cfgPath, "")
	var got check
	for _, c := range checks {
		if c.Name == "t3 antigravity wrapper" {
			got = c
		}
	}
	if got.Status != "warn" || !strings.Contains(got.Detail, brokenFile) {
		t.Fatalf("expected warn check naming %s, got %+v", brokenFile, got)
	}
}
