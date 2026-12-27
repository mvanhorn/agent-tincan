package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/history"
)

// historyEnv points the history command at copies of the history fixtures
// and pins "now" to the fixtures' today.
func historyEnv(t *testing.T) (codexHome, claudeDir string) {
	t.Helper()
	base := t.TempDir()
	codexHome = filepath.Join(base, "codex")
	claudeDir = filepath.Join(base, "claude")
	if err := os.CopyFS(codexHome, os.DirFS("../history/testdata/codex")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(claudeDir, os.DirFS("../history/testdata/claudecode")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("TINCAN_HISTORY_SCRATCH", "/Users/matt/.config/tincan/history-scratch")
	// Keep every source off the machine's real history: the web sources
	// (chatgpt, gemini, ...) reach live Chrome through the native host's
	// socket, and the other CLI sources fall back to dirs under HOME.
	isolated := filepath.Join(base, "home")
	t.Setenv("TINCAN_HISTORY_NATIVE_DIR", filepath.Join(base, "native"))
	setHome(t, isolated)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(isolated, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(isolated, ".local", "share"))
	for _, env := range []string{"GEMINI_CLI_HOME", "GROK_HOME", "COPILOT_HOME", "CURSOR_CONFIG_DIR", "OPENCODE_DB", "TINCAN_CONFIG"} {
		t.Setenv(env, "")
	}
	old := historyNow
	historyNow = func() time.Time { return time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { historyNow = old })
	return codexHome, claudeDir
}

func TestHistoryCodexLatestText(t *testing.T) {
	historyEnv(t)
	out, err := run(t, Root(), "history", "codex")
	if err != nil {
		t.Fatalf("history codex: %v\n%s", err, out)
	}
	for _, want := range []string{"make the ears bigger like this sketch", "/Users/matt/Documents/Codex/fox-logo", "Fox logo for landing page", "Ears enlarged."} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "tincan wake") || strings.Contains(out, "extract a query") {
		t.Fatalf("exec or scratch thread leaked into latest:\n%s", out)
	}
}

func TestHistoryCodexListAllJSON(t *testing.T) {
	historyEnv(t)
	out, err := run(t, Root(), "history", "codex", "--list", "3", "--all", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	var convs []history.Conversation
	if err := json.Unmarshal([]byte(out), &convs); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if len(convs) != 3 {
		t.Fatalf("got %d, want 3", len(convs))
	}
	var cwds []string
	for _, c := range convs {
		cwds = append(cwds, c.Cwd)
	}
	if !strings.Contains(strings.Join(cwds, ","), "/Users/matt/tincan-codex") {
		t.Fatalf("--all list should include the exec wake's cwd: %v", cwds)
	}
}

func TestHistoryListText(t *testing.T) {
	historyEnv(t)
	out, err := run(t, Root(), "history", "codex", "--list", "2")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "01a0c000-0000-7000-8000-00000000000a") || !strings.Contains(out, "/Users/matt/Documents/Codex/fox-logo") {
		t.Fatalf("list output:\n%s", out)
	}
}

func TestHistorySearchWritesImages(t *testing.T) {
	historyEnv(t)
	dir := filepath.Join(t.TempDir(), "imgs")
	out, stderr, err := runSplit(t, Root(), "history", "codex", "--search", "fox logo", "--images-dir", dir, "--json")
	if err != nil {
		t.Fatalf("%v\n%s%s", err, out, stderr)
	}
	var convs []history.Conversation
	if err := json.Unmarshal([]byte(out), &convs); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	var paths []string
	for _, c := range convs {
		for _, m := range c.Messages {
			for _, im := range m.Images {
				paths = append(paths, im.Path)
			}
		}
	}
	if len(paths) < 2 {
		t.Fatalf("want the attached and generated images, got %v", paths)
	}
	for _, p := range paths {
		if filepath.Dir(p) != dir {
			t.Fatalf("image %s not in %s", p, dir)
		}
		st, err := os.Stat(p)
		if err != nil || !hasMode(st, 0o600) {
			t.Fatalf("image %s: %v %v", p, st, err)
		}
	}
	if strings.Contains(out, `"data"`) || strings.Contains(out, "base64") {
		t.Fatal("image bytes leaked into JSON output")
	}
}

func TestHistoryClaudeCodeSearchAndID(t *testing.T) {
	historyEnv(t)
	out, err := run(t, Root(), "history", "claude-code", "--search", "pelicans")
	if err != nil || !strings.Contains(out, "plain string prompt about pelicans") {
		t.Fatalf("search: %v\n%s", err, out)
	}
	out, err = run(t, Root(), "history", "claude-code", "--id", "11111111-1111-4111-8111-111111111111")
	if err != nil || !strings.Contains(out, "now write tests for the relay") || !strings.Contains(out, "summarize the relay design") {
		t.Fatalf("id: %v\n%s", err, out)
	}
}

// tincan history grok-cli reads the owner's $GROK_HOME and leaves out the
// runs a grok-cli wake recorded beside its tincan config, unless --all.
func TestHistoryGrokCLI(t *testing.T) {
	skipOnWindows(t, skipPOSIXPaths)
	historyEnv(t)
	base := t.TempDir()
	grokHome := filepath.Join(base, "grok")
	if err := os.CopyFS(grokHome, os.DirFS("../history/testdata/grok-cli")); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	if err := os.CopyFS(filepath.Join(home, ".config", "tincan"), os.DirFS("../history/testdata/grok-cli/tincan")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GROK_HOME", grokHome)
	setHome(t, home)
	out, err := run(t, Root(), "history", "grok-cli")
	if err != nil || !strings.Contains(out, "does this diagram match") || !strings.Contains(out, "Parser refactor plan") {
		t.Fatalf("latest: %v\n%s", err, out)
	}
	out, err = run(t, Root(), "history", "grok-cli", "--list", "10")
	if err != nil || strings.Contains(out, "01a0f000-0000-7000-8000-000000000003") || strings.Contains(out, "01a0f000-0000-7000-8000-000000000005") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	out, err = run(t, Root(), "history", "grok-cli", "--list", "10", "--all")
	if err != nil || !strings.Contains(out, "01a0f000-0000-7000-8000-000000000003") || !strings.Contains(out, "01a0f000-0000-7000-8000-000000000004") {
		t.Fatalf("list --all: %v\n%s", err, out)
	}
}

func TestHistoryBadArgs(t *testing.T) {
	historyEnv(t)
	cases := [][]string{
		{"history", "gemini"},
		{"history"},
		{"history", "codex", "--latest", "--search", "fox"},
		{"history", "codex", "--id", "../../etc"},
		{"history", "codex", "--list", "0"},
		{"history", "codex", "--max", "0"},
		{"history", "codex", "--max", "201"},
		{"history", "codex", "--days", "0"},
		{"history", "codex", "--days", "3651"},
		{"history", "codex", "--list", "5", "--offset", "5"},
		{"history", "claude-ai", "--list", "5", "--archived"},
	}
	for _, args := range cases {
		if out, err := run(t, Root(), args...); err == nil {
			t.Errorf("%v: want error, got output:\n%s", args, out)
		}
	}
}

// Perplexity fronts a web agent only: it is not a history source.
func TestHistoryPerplexityIsUnknownSource(t *testing.T) {
	historyEnv(t)
	_, err := run(t, Root(), "history", "perplexity")
	if err == nil || !strings.Contains(err.Error(), `unknown history source "perplexity"`) || strings.Contains(err.Error(), "perplexity or") {
		t.Fatalf("err = %v", err)
	}
}

// The new local CLI sources are history sources: cursor-ide is accepted
// (with no Cursor install it says so, rather than "unknown source"), and
// an unknown source lists every valid name.
func TestHistoryAcceptsNewCLISources(t *testing.T) {
	historyEnv(t)
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	_, err := run(t, Root(), "history", "cursor-ide")
	if err == nil || !strings.Contains(err.Error(), "no Cursor IDE history found in") || strings.Contains(err.Error(), "unknown history source") {
		t.Fatalf("cursor-ide: err = %v", err)
	}
	for _, src := range []string{"cursor-cli", "copilot-cli", "gemini-cli", "opencode"} {
		if _, err := historyReader(src); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
	_, err = run(t, Root(), "history", "cursor")
	if err == nil || !strings.Contains(err.Error(), `unknown history source "cursor"`) || !strings.Contains(err.Error(), "cursor-cli, cursor-ide, copilot-cli, gemini-cli or opencode") {
		t.Fatalf("unknown source: err = %v", err)
	}
}

// ageMascot makes the fixture's "Old mascot" Codex thread 60 days old.
func ageMascot(t *testing.T, codexHome string) {
	t.Helper()
	p := filepath.Join(codexHome, "session_index.jsonl")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b = bytes.ReplaceAll(b, []byte("2026-08-20T09:00:05"), []byte("2026-07-24T09:00:05"))
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryDaysWidensTheWindowAndLimitsAreNoted(t *testing.T) {
	codexHome, _ := historyEnv(t)
	ageMascot(t, codexHome)
	out, err := run(t, Root(), "history", "codex", "--search", "mascot")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if strings.Contains(out, "Old mascot") || !strings.Contains(out, "Nothing found.") {
		t.Fatalf("the default 30 days found a 60 day old thread:\n%s", out)
	}
	if !strings.Contains(out, "only conversations from the last 30 days were read") || !strings.Contains(out, "--days") {
		t.Fatalf("no limit note for an age-limited search:\n%s", out)
	}
	out, err = run(t, Root(), "history", "codex", "--search", "mascot", "--days", "90")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "Old mascot") {
		t.Fatalf("--days 90 missed the 60 day old thread:\n%s", out)
	}
	if strings.Contains(out, "were read") {
		t.Fatalf("a complete answer carries a limit note:\n%s", out)
	}
	// A search cut short by --max names that limit.
	out, err = run(t, Root(), "history", "codex", "--search", "mascot", "--days", "90", "--max", "1")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "only the last 1 conversations were read") || !strings.Contains(out, "--max") {
		t.Fatalf("no count note:\n%s", out)
	}
	// --days reaches --list too.
	out, err = run(t, Root(), "history", "codex", "--list", "20", "--days", "90")
	if err != nil || !strings.Contains(out, "Old mascot") {
		t.Fatalf("--list with --days 90: %v\n%s", err, out)
	}
}

// limitNote suggests --max only when a larger --max could read more, and
// phrases a listing and a one day window on their own terms.
func TestLimitNote(t *testing.T) {
	const prefix = "tincan history: results may be incomplete: "
	day := 24 * time.Hour
	count := func(maxConvs int) history.Page {
		return history.Page{Limited: history.LimitCount, Window: history.Window{Max: maxConvs, MaxAge: 30 * day}}
	}
	for _, tc := range []struct {
		name    string
		page    history.Page
		source  history.Source
		listing bool
		want    string
	}{
		{"complete", history.Page{Window: history.Window{Max: 50, MaxAge: 30 * day}}, history.SourceCodex, false, ""},
		{"local count can widen", count(50), history.SourceCodex, false,
			prefix + "only the last 50 conversations were read (use --max to widen it)."},
		{"local count at the max", count(history.MaxWindowMax), history.SourceClaudeCode, false,
			prefix + "only the last 200 conversations were read (200 is the most --max allows)."},
		{"live count can widen", count(50), history.SourceChatGPT, false,
			prefix + "only the last 50 conversations were read (use --max to widen it)."},
		{"chatgpt at the list cap", count(history.MaxListCount), history.SourceChatGPT, false,
			prefix + "only the last 100 conversations were read (ChatGPT, claude.ai, Grok, Gemini and Copilot read at most 100)."},
		{"claude.ai at the list cap", count(history.MaxListCount), history.SourceClaudeAI, false,
			prefix + "only the last 100 conversations were read (ChatGPT, claude.ai, Grok, Gemini and Copilot read at most 100)."},
		{"local source past the list cap", count(history.MaxListCount), history.SourceCodex, false,
			prefix + "only the last 100 conversations were read (use --max to widen it)."},
		{"listing", count(history.MaxListCount), history.SourceClaudeAI, true,
			prefix + "only the newest 100 conversations could be listed."},
		{"chatgpt listing", count(history.MaxListCount), history.SourceChatGPT, true,
			prefix + "at most 100 conversations are listed at a time (use --offset for older ones)."},
		{"age", history.Page{Limited: history.LimitAge, Window: history.Window{Max: 50, MaxAge: 30 * day}}, history.SourceCodex, false,
			prefix + "only conversations from the last 30 days were read (use --days to widen it)."},
		{"one day", history.Page{Limited: history.LimitAge, Window: history.Window{Max: 50, MaxAge: day}}, history.SourceChatGPT, true,
			prefix + "only conversations from the last 1 day were read (use --days to widen it)."},
	} {
		if got := limitNote(tc.page, tc.source, tc.listing); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

func TestHistoryJSONStaysABareArrayWithTheNoteOnStderr(t *testing.T) {
	historyEnv(t)
	stdout, stderr, err := runSplit(t, Root(), "history", "codex", "--search", "mascot", "--json")
	if err != nil {
		t.Fatalf("%v\n%s%s", err, stdout, stderr)
	}
	var convs []history.Conversation
	if err := json.Unmarshal([]byte(stdout), &convs); err != nil || len(convs) != 0 {
		t.Fatalf("stdout is not an empty JSON array: %v\n%s", err, stdout)
	}
	if strings.Contains(stdout, "were read") {
		t.Fatalf("limit note on stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "only conversations from the last 30 days were read") {
		t.Fatalf("stderr missing the limit note: %q", stderr)
	}
	// A complete answer prints no note.
	stdout, stderr, err = runSplit(t, Root(), "history", "codex", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("latest: %v, stderr %q\n%s", err, stderr, stdout)
	}
}

func TestHistoryInstallWritesManifest(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("TINCAN_HISTORY_NATIVE_DIR", filepath.Join(home, "native"))
	out, err := run(t, Root(), "history", "install", "--binary", "/opt/tincan/tincan")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	dir, err := history.NativeManifestDir(runtime.GOOS, home)
	if err != nil {
		t.Skip(err)
	}
	path := filepath.Join(dir, history.NativeHostName+".json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("manifest not written: %v\n%s", err, out)
	}
	if !strings.Contains(string(b), "chrome-extension://"+history.DefaultExtensionID+"/") || !strings.Contains(out, path) {
		t.Fatalf("manifest:\n%s\noutput:\n%s", b, out)
	}
	out, err = run(t, Root(), "history", "install", "--binary", "/opt/tincan/tincan", "--extension-id", "abcdefghijklmnopabcdefghijklmnop")
	if err != nil {
		t.Fatalf("install with id: %v\n%s", err, out)
	}
	b, _ = os.ReadFile(path)
	if !strings.Contains(string(b), "chrome-extension://abcdefghijklmnopabcdefghijklmnop/") {
		t.Fatalf("custom id not used:\n%s", b)
	}
	if _, err := run(t, Root(), "history", "install", "--extension-id", "NOT-AN-ID"); err == nil {
		t.Fatal("bad extension id accepted")
	}
}

func TestHistoryChatGPTListPage(t *testing.T) {
	historyEnv(t)
	t.Setenv("TINCAN_HISTORY_NATIVE_DIR", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--list", "100", "--offset", "100", "--archived"}, "source unavailable: chatgpt: "},
		{[]string{"--offset", "100"}, "work only with chatgpt --list"},
		{[]string{"--archived"}, "work only with chatgpt --list"},
		{[]string{"--list", "100", "--offset", "-1"}, "--offset must be between"},
		{[]string{"--list", "101", "--offset", "101"}, "--list must be between 1 and 100"},
		{[]string{"--list", "101", "--archived"}, "--list must be between 1 and 100"},
	} {
		out, err := run(t, Root(), append([]string{"history", "chatgpt"}, tc.args...)...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: want %q, got %v\n%s", tc.args, tc.want, err, out)
		}
	}
}

func TestHistoryLiveSourceUnavailable(t *testing.T) {
	historyEnv(t)
	t.Setenv("TINCAN_HISTORY_NATIVE_DIR", t.TempDir())
	for _, src := range []string{"chatgpt", "claude-ai"} {
		out, err := run(t, Root(), "history", src)
		if err == nil || !strings.Contains(err.Error(), "source unavailable: "+src+": ") {
			t.Fatalf("%s: want source unavailable, got %v\n%s", src, err, out)
		}
	}
}

func TestHistoryInstallWritesServiceDefinitionWithoutLoading(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no service definition on " + runtime.GOOS)
	}
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("TINCAN_HISTORY_NATIVE_DIR", filepath.Join(home, "native"))
	// A PATH with no launchctl or systemctl proves install never runs them.
	t.Setenv("PATH", t.TempDir())
	out, err := run(t, Root(), "history", "install", "--binary", "/opt/tincan/tincan")
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	var def, next string
	if runtime.GOOS == "darwin" {
		def = filepath.Join(home, "Library", "LaunchAgents", history.ServiceLabel+".plist")
		next = "launchctl bootstrap gui/"
	} else {
		def = filepath.Join(home, ".config", "systemd", "user", "tincan-history.service")
		next = "systemctl --user enable --now tincan-history.service"
	}
	b, err := os.ReadFile(def)
	if err != nil {
		t.Fatalf("service definition not written: %v\n%s", err, out)
	}
	if !strings.Contains(string(b), "/opt/tincan/tincan") || !strings.Contains(out, def) || !strings.Contains(out, next) {
		t.Fatalf("definition:\n%s\noutput:\n%s", b, out)
	}
	if _, err := run(t, Root(), "history", "install", "--binary", "/opt/tincan/tincan", "--no-service"); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryServeFlagsAndMissingConfig(t *testing.T) {
	out, err := run(t, Root(), "history", "serve", "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--config", "--allowlist", "--codex"} {
		if !strings.Contains(out, want) {
			t.Fatalf("serve help missing %s:\n%s", want, out)
		}
	}
	t.Setenv("TINCAN_RELAY", "")
	_, err = run(t, Root(), "history", "serve", "--config", filepath.Join(t.TempDir(), "history.json"))
	if err == nil || !strings.Contains(err.Error(), "no relay configured") {
		t.Fatalf("serve without a config: err = %v", err)
	}
	p := filepath.Join(t.TempDir(), "allow.txt")
	if err := os.WriteFile(p, []byte("not/a name\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(cfg, []byte(`{"relay":"http://127.0.0.1:1","agent":"history"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = run(t, Root(), "history", "serve", "--config", cfg, "--allowlist", p)
	if err == nil || !strings.Contains(err.Error(), "allowlist") {
		t.Fatalf("serve with a bad allowlist: err = %v", err)
	}
}

// serveConfig writes a history serve config for relay and agent.
func serveConfig(t *testing.T, relayURL, agent string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"relay": relayURL, "agent": agent})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// whoamiRelay answers /v1/whoami with name and fails the test on any other
// call, so a refusal is proven to happen before any poll or claim.
func whoamiRelay(t *testing.T, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/whoami" {
			_ = json.NewEncoder(w).Encode(map[string]string{"name": name})
			return
		}
		t.Errorf("history serve called %s %s before confirming its identity", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A config joined as another agent (TINCAN_CONFIG pointing at codex.json)
// must not poll and claim that agent's inbox.
func TestHistoryServeRefusesConfigForAnotherAgent(t *testing.T) {
	srv := whoamiRelay(t, "codex")
	cfg := serveConfig(t, srv.URL, "codex")
	allow := filepath.Join(t.TempDir(), "allow.txt")
	_, err := run(t, Root(), "history", "serve", "--config", cfg, "--allowlist", allow)
	if err == nil || !strings.Contains(err.Error(), `"codex"`) || !strings.Contains(err.Error(), "history.json") {
		t.Fatalf("serve with a codex config: err = %v", err)
	}
}

// With no agent in the config, the relay's answer decides: a machine the
// relay knows as codex is refused too.
func TestHistoryServeRefusesWhenRelaySaysAnotherAgent(t *testing.T) {
	srv := whoamiRelay(t, "codex")
	cfg := serveConfig(t, srv.URL, "")
	allow := filepath.Join(t.TempDir(), "allow.txt")
	_, err := run(t, Root(), "history", "serve", "--config", cfg, "--allowlist", allow)
	if err == nil || !strings.Contains(err.Error(), `"codex"`) || !strings.Contains(err.Error(), "history.json") {
		t.Fatalf("serve as codex per whoami: err = %v", err)
	}
}

// startupLine runs a serve command against a relay that confirms name and
// stops the command at its first poll, and returns what it printed.
func startupLine(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/whoami" {
			_ = json.NewEncoder(w).Encode(map[string]string{"name": name})
			return
		}
		cancel()
		http.Error(w, "stopping", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	cmd := Root()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append(args, "--config", serveConfig(t, srv.URL, name)))
	if err := cmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

// The startup line says who may use the agent: everyone by default, "*",
// or the listed names.
func TestServeStartupLineDescribesAllowlist(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.txt")
	star := filepath.Join(dir, "star.txt")
	names := filepath.Join(dir, "names.txt")
	if err := os.WriteFile(star, []byte("*\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(names, []byte("grokbot, codex\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
	}{
		{"history", []string{"history", "serve"}},
		{"chatgpt-web", []string{"web", "serve", "--site", "chatgpt"}},
		{"claude-web", []string{"web", "serve", "--site", "claude-ai"}},
	}
	for _, c := range cases {
		for allow, want := range map[string]string{
			missing: "allowlist: all joined agents (no file at " + missing + ")",
			star:    "allowlist: all joined agents (* in " + star + ")",
			names:   "allowlist " + names + ": grokbot, codex",
		} {
			out := startupLine(t, c.name, append(slices.Clone(c.args), "--allowlist", allow)...)
			if !strings.Contains(out, want) {
				t.Errorf("%s with %s: output missing %q:\n%s", c.name, filepath.Base(allow), want, out)
			}
		}
	}
}

// The history service's startup line says which window it reads with.
func TestHistoryServeStartupLineDescribesWindow(t *testing.T) {
	dir := t.TempDir()
	allow := filepath.Join(dir, "allow.txt")
	missing := filepath.Join(dir, "missing.json")
	set := filepath.Join(dir, "window.json")
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(set, []byte(`{"days": 90, "max": 150}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(`{"days": 0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		missing: "window: the last 50 conversations, up to 30 days (default, no file at " + missing + ")",
		set:     "window " + set + ": the last 150 conversations, up to 90 days (ChatGPT, claude.ai, Grok, Gemini and Copilot read at most 100)",
		bad:     "window file " + bad + " is not valid",
	} {
		out := startupLine(t, "history", "history", "serve", "--allowlist", allow, "--window-file", file)
		if !strings.Contains(out, want) {
			t.Errorf("%s: output missing %q:\n%s", filepath.Base(file), want, out)
		}
	}
}

// A service is the only thing that ever runs as its agent, so it learns the
// relay key itself, into its own --config file. The default config
// (TINCAN_CONFIG, another agent's) is never written.
func TestServeLearnsRelayKeyIntoItsOwnConfig(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"history", []string{"history", "serve"}},
		{"chatgpt-web", []string{"web", "serve", "--site", "chatgpt"}},
		{"claude-web", []string{"web", "serve", "--site", "claude-ai"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			other := filepath.Join(t.TempDir(), "client.json")
			t.Setenv("TINCAN_CONFIG", other)
			t.Setenv("TINCAN_RELAY", "")
			t.Setenv("TINCAN_PROXY", "")
			// history serve checks the native-host manifest and web serve keeps
			// its state under HOME, so neither touches the real one.
			setHome(t, t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/whoami" {
					_ = json.NewEncoder(w).Encode(map[string]any{"name": c.name, "relay_key": "k-" + c.name, "relay_urls": []string{"http://tincan-relay"}})
					return
				}
				cancel()
				http.Error(w, "stopping", http.StatusServiceUnavailable)
			}))
			t.Cleanup(srv.Close)
			own := serveConfig(t, srv.URL, c.name)
			cmd := Root()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs(append(slices.Clone(c.args), "--config", own, "--allowlist", filepath.Join(t.TempDir(), "allow.txt")))
			if err := cmd.ExecuteContext(ctx); err != nil {
				t.Fatalf("%v: %v\n%s", c.args, err, out.String())
			}
			cfg, err := client.LoadConfigFrom(own)
			if err != nil || cfg.Agent != c.name || cfg.RelayKey != "k-"+c.name || !slices.Equal(cfg.RelayURLs, []string{"http://tincan-relay"}) || cfg.RelayInfoAt.IsZero() {
				t.Fatalf("own config after serve = %+v, %v", cfg, err)
			}
			if _, err := os.Stat(other); !os.IsNotExist(err) {
				t.Fatalf("the default config was written: %v", err)
			}
		})
	}
}

// rigHistoryText puts terminal control and bidi runes into the fox logo
// conversation's title, cwd and reply, and returns the reply text as stored.
func rigHistoryText(t *testing.T, codexHome string) (title, cwd, reply string) {
	t.Helper()
	title = "Fox\x1b]0;pwned\x07 logo for landing page"
	cwd = "/Users/matt/\x1b[2Jfox\u202elogo"
	reply = "Ears\x1b[8m enlarged.\nsecond\t\u202eline\x07"
	rewrite := func(path string, pairs ...string) {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		for i := 0; i < len(pairs); i += 2 {
			old := pairs[i]
			enc, err := json.Marshal(pairs[i+1])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(s, old) {
				t.Fatalf("%s lacks %q", path, old)
			}
			s = strings.ReplaceAll(s, old, strings.Trim(string(enc), `"`))
		}
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rewrite(filepath.Join(codexHome, "session_index.jsonl"), "Fox logo for landing page", title)
	rewrite(filepath.Join(codexHome, "sessions", "2026", "09", "21", "rollout-2026-09-21T02-00-00-01a0c000-0000-7000-8000-00000000000a.jsonl"),
		"/Users/matt/Documents/Codex/fox-logo", cwd, "Ears enlarged.", reply)
	return title, cwd, reply
}

// Printed to a terminal, a conversation's title, cwd and messages are data:
// they cannot send escape sequences, and the messages keep their layout.
// Printed anywhere else they are exact, and --json is always exact.
func TestHistoryDetailIsTerminalSafeOnlyOnATerminal(t *testing.T) {
	codexHome, _ := historyEnv(t)
	title, cwd, reply := rigHistoryText(t, codexHome)

	fakeTerminal(t, everyWriterIsTerminal)
	out, err := run(t, Root(), "history", "codex")
	if err != nil {
		t.Fatalf("history codex: %v\n%s", err, out)
	}
	assertTerminalSafe(t, "history on a terminal", out)
	for _, want := range []string{"Fox ]0;pwned  logo for landing page", "cwd: /Users/matt/ [2Jfox logo\n", "Ears [8m enlarged.\nsecond\t line \n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("history on a terminal lacks %q:\n%q", want, out)
		}
	}

	var convs []history.Conversation
	jsonOut, err := run(t, Root(), "history", "codex", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(jsonOut), &convs); err != nil {
		t.Fatalf("json: %v\n%s", err, jsonOut)
	}
	if len(convs) == 0 || convs[0].Title != title || convs[0].Cwd != cwd || !slices.ContainsFunc(convs[0].Messages, func(m history.Message) bool { return m.Text == reply }) {
		t.Fatalf("--json on a terminal changed the text: %+v", convs)
	}

	fakeTerminal(t, noWriterIsTerminal)
	out, err = run(t, Root(), "history", "codex")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{title, "cwd: " + cwd + "\n", reply + "\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("history to a pipe lacks %q:\n%q", want, out)
		}
	}
}

// The listing shows every field on one line as data, terminal or not.
func TestHistoryListingIsAlwaysTerminalSafe(t *testing.T) {
	conv := history.Conversation{
		Source: history.SourceCodex, ID: "id\x1b[2J1", Title: "t\u202eitle", Cwd: "/tmp/\x1b]0;pwned\x07x",
		Originator: "codex_exec\x1b[8m", Automated: true,
	}
	for _, isTerm := range []func(io.Writer) bool{everyWriterIsTerminal, noWriterIsTerminal} {
		fakeTerminal(t, isTerm)
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		printHistory(cmd, []history.Conversation{conv}, true)
		assertTerminalSafe(t, "listing", out.String())
		if !strings.Contains(out.String(), "id [2J1  /tmp/ ]0;pwned x  t itle  [codex_exec [8m]") {
			t.Fatalf("listing = %q", out.String())
		}
	}
}
