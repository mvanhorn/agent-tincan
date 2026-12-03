package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/history"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

func TestLaunchCheck(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	cases := []struct {
		name   string
		ls     []mcpserver.Launch
		status string
		want   string
	}{
		{"never started", nil, "warn", "not running tincan at all"},
		{"stopped on error", []mcpserver.Launch{{Started: ago(time.Minute), Client: "host 1", Ended: ago(time.Minute), Error: "not a joined agent"}}, "fail", "not a joined agent"},
		{"closed before initialize", []mcpserver.Launch{{Started: ago(time.Minute), Ended: ago(time.Minute)}}, "fail", "without ever sending initialize"},
		{"connected, no tools/list", []mcpserver.Launch{{Started: ago(time.Minute), Client: "host 1", Initialized: ago(time.Minute), Framing: "content-length"}}, "fail", "never asked for the tool list"},
		{"listed tools, then ended", []mcpserver.Launch{{Started: ago(time.Minute), Client: "host 1", Initialized: ago(time.Minute), ToolsListed: ago(time.Minute), Ended: ago(time.Second)}}, "warn", "that process ended"},
		{"started, no initialize yet", []mcpserver.Launch{{Started: ago(time.Minute), Client: "host 1", PID: 7}}, "warn", "has not sent initialize yet"},
		{"healthy", []mcpserver.Launch{{Started: ago(time.Minute), Client: "host 1", Initialized: ago(time.Minute), ToolsListed: ago(time.Minute), Version: Version}}, "ok", "listed the tools"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := launchCheck(c.ls, now)
			if got.Status != c.status || !strings.Contains(got.Detail, c.want) {
				t.Fatalf("got %s %q, want %s containing %q", got.Status, got.Detail, c.status, c.want)
			}
		})
	}
}

// The numbered repair steps are for an app that is really not running tincan.
// A process that listed its tools and exited, or a config warning with its own
// fix line, must not tell a healthy machine to remove and re-add its server.
func TestHostFixNeeded(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	listedThenEnded := []mcpserver.Launch{{Started: now.Add(-time.Minute), Initialized: now.Add(-time.Minute), ToolsListed: now.Add(-time.Minute), Ended: now.Add(-time.Second)}}
	waiting := []mcpserver.Launch{{Started: now.Add(-time.Minute), PID: 7}}
	for _, tc := range []struct {
		name     string
		checks   []check
		launches []mcpserver.Launch
		want     bool
	}{
		{"just-exited process", []check{launchCheck(listedThenEnded, now), {"mcp config", "ok", "", ""}}, listedThenEnded, false},
		{"no launch records", []check{launchCheck(nil, now), {"mcp config", "ok", "", ""}}, nil, true},
		{"not initialized yet", []check{launchCheck(waiting, now)}, waiting, false},
		{"app launches failed", []check{{"app launches", "fail", "", ""}}, waiting, true},
		{"mcp config failed", []check{{"app launches", "ok", "", ""}, {"mcp config", "fail", "", ""}}, listedThenEnded, true},
		{"mcp config warning alone", []check{{"app launches", "ok", "", ""}, {"mcp config", "warn", "", ""}}, listedThenEnded, false},
		{"another check failed", []check{{"relay", "fail", "", ""}, {"app launches", "ok", "", ""}}, listedThenEnded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostFixNeeded(tc.checks, tc.launches); got != tc.want {
				t.Fatalf("hostFixNeeded = %v, want %v", got, tc.want)
			}
		})
	}
}

// Setup docs, wake notices and permission patterns all use agent-tincan, so a
// repair must not rename the server and strand them.
func TestHostFixNamesAgentTincan(t *testing.T) {
	text := strings.Join(hostFix("/bin/tincan"), "\n")
	if !strings.Contains(text, "named agent-tincan") || !strings.Contains(text, `"agent-tincan":{`) {
		t.Fatalf("repair does not name agent-tincan:\n%s", text)
	}
	if strings.Contains(text, "named tincan") || strings.Contains(text, `"tincan":{`) {
		t.Fatalf("repair still names the server tincan:\n%s", text)
	}
}

// Doctor names every tincan mcp still running a different build than this
// binary, with the reload step for the app that runs it. Ended launches and
// dead processes do not count.
func TestBuildCheck(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	alive := func(l mcpserver.Launch) bool { return l.PID != 99 }
	cur := Version
	ls := []mcpserver.Launch{
		{Started: now, PID: 10, Client: "claude-code 2.0.1", Version: "0.1.0"},
		{Started: now, PID: 11, Client: "codex-mcp-client 0.40", Version: "0.1.0"},
		{Started: now, PID: 12, Client: "claude-code 2.0.1", Version: cur},
		{Started: now, PID: 13, Client: "cursor-vscode 1", Version: "0.1.0", Ended: now},
		{Started: now, PID: 99, Client: "cursor-vscode 1", Version: "0.1.0"},
	}
	c := buildCheck(ls, alive)
	if c.Status != "warn" {
		t.Fatalf("status %s, want warn: %+v", c.Status, c)
	}
	for _, want := range []string{"pid 10", "pid 11", "0.1.0"} {
		if !strings.Contains(c.Detail, want) {
			t.Fatalf("detail lacks %q: %s", want, c.Detail)
		}
	}
	for _, not := range []string{"pid 12", "pid 13", "pid 99"} {
		if strings.Contains(c.Detail, not) {
			t.Fatalf("detail names %s: %s", not, c.Detail)
		}
	}
	for _, want := range []string{"Claude Code", "Codex"} {
		if !strings.Contains(c.Fix, want) {
			t.Fatalf("fix lacks the %s reload step: %s", want, c.Fix)
		}
	}
	if strings.Contains(c.Fix, "Cursor") {
		t.Fatalf("fix names a host with no stale server: %s", c.Fix)
	}
	if ok := buildCheck(ls[2:], alive); ok.Status != "ok" {
		t.Fatalf("no stale servers: got %+v", ok)
	}
}

func TestTomlServers(t *testing.T) {
	es := tomlServers(`
[mcp_servers.agent-tincan]
command = "/usr/local/bin/tincan"
args = ["mcp", "--channel"]

[mcp_servers.agent-tincan.env]
TINCAN_CONFIG = "~/.config/tincan/codex.json"

[mcp_servers."other tincan"]
command = "tincan mcp"
enabled = false

[mcp_servers.github]
command = "gh"
`)
	if len(es) != 2 {
		t.Fatalf("got %d entries %+v, want 2 (the env sub-table is not a server)", len(es), es)
	}
	if es[0].Name != "agent-tincan" || es[0].Command != "/usr/local/bin/tincan" || strings.Join(es[0].Args, " ") != "mcp --channel" {
		t.Fatalf("first entry %+v", es[0])
	}
	if es[1].Name != "other tincan" || !es[1].broken {
		t.Fatalf("second entry %+v, want the quoted name and disabled", es[1])
	}
}

func TestConfigCheck(t *testing.T) {
	dir := t.TempDir()
	exe := fakeTincan(t, dir)
	cfg := filepath.Join(dir, "mcp.json")
	raw := `{"mcpServers":{"user-tincan mcp":{"command":"` + exe + ` mcp"},"github":{"command":"gh"}},
	"projects":{"/x":{"mcpServers":{"tincan":{"command":"` + exe + `","args":["mcp"]}}}}}`
	if err := os.WriteFile(cfg, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	es := findMCPConfigs([]string{cfg})
	var mine []mcpConfigEntry
	for _, e := range es {
		if e.File == cfg {
			mine = append(mine, e)
		}
	}
	if len(mine) != 2 {
		t.Fatalf("got %+v, want the two tincan entries", mine)
	}
	c := configCheck(mine, exe)
	if c.Status != "fail" {
		t.Fatalf("got %+v, want fail", c)
	}
	var bad mcpConfigEntry
	for _, e := range mine {
		if e.Name == "user-tincan mcp" {
			bad = e
		}
	}
	all := strings.Join(bad.Problems, "; ")
	for _, want := range []string{"space", "command holds arguments", `args must start with "mcp"`, "one of 2"} {
		if !strings.Contains(all, want) {
			t.Errorf("problems %q lack %q", all, want)
		}
	}

	good := []mcpConfigEntry{{File: cfg, Name: "tincan", Command: exe, Args: []string{"mcp"}}}
	if c := configCheck(good, exe); c.Status != "ok" {
		t.Fatalf("clean entry: got %+v", c)
	}
}

func TestDoctorProgressToolCount(t *testing.T) {
	skipOnWindows(t, "the fake MCP server is a shell script")
	for _, missingProgress := range []bool{false, true} {
		t.Run(fmt.Sprint(missingProgress), func(t *testing.T) {
			var tools []map[string]string
			for _, name := range mcpserver.ToolNames {
				if missingProgress && name == "progress" {
					continue
				}
				tools = append(tools, map[string]string{"name": name})
			}
			raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "result": map[string]any{"tools": tools}})
			if err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(t.TempDir(), "mcp-probe")
			script := "#!/bin/sh\nread -r a\nread -r b\nread -r c\nprintf '%s\\n' '" + string(raw) + "'\n"
			if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			got := probeCheck(t.Context(), exe, false, true)
			if missingProgress {
				if got.Status != "fail" || !strings.Contains(got.Detail, "missing progress") {
					t.Fatalf("old tools: %+v", got)
				}
			} else if got.Status != "ok" || !strings.Contains(got.Detail, fmt.Sprintf("lists all %d tools", len(mcpserver.ToolNames))) {
				t.Fatalf("tools: %+v", got)
			}
		})
	}
}

// setVersion runs the test as tincan version v.
func setVersion(t *testing.T, v string) {
	t.Helper()
	old := Version
	Version = v
	t.Cleanup(func() { Version = old })
}

// A relay started without --dist cannot say which release is current. The fix
// is for whoever runs the relay, and only that error should earn it.
func TestVersionCheckRelayWithoutDist(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	exe, _ := fakeExe(t)
	c := versionCheck(t.Context(), m.Client(t, "muse"), exe)
	if c.Status != "warn" || !strings.Contains(c.Detail, "does not say which release is current") {
		t.Fatalf("got %+v", c)
	}
	for _, w := range []string{"--self-upgrade", "--dist", "--release-url", "relay"} {
		if !strings.Contains(c.Fix, w) {
			t.Errorf("fix lacks %q: %q", w, c.Fix)
		}
	}
}

func TestDistErrorFix(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"relay says no upgrades", &client.APIError{Code: 404, Message: "this relay does not serve upgrades (start it with --dist <dir>)"}, true},
		{"bare 404 from an older relay", &client.APIError{Code: 404, Message: "404 page not found"}, false},
		{"server error", &client.APIError{Code: 500, Message: "boom"}, false},
		{"network error", errors.New("dial tcp: connection refused"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := distErrorFix(tc.err) != ""; got != tc.want {
				t.Fatalf("distErrorFix(%v) non-empty = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A binary that differs from the relay's release is only a failure when the
// relay's release is newer or the order is unknown. A newer client warns and
// tells the owner how to bring the relay up to it.
func TestVersionCheck(t *testing.T) {
	cases := []struct {
		name, client, relay, build string
		status                     string
		want, notWant              []string
	}{
		{"client newer", "0.8.0", "0.7.0", "other build", "warn",
			[]string{"0.8.0", "0.7.0", "relay-upgrade --from-github v0.8.0", "admin device"}, []string{"Run tincan upgrade"}},
		{"client newer with v prefix", "v0.8.0", "v0.7.0", "other build", "warn",
			[]string{"relay-upgrade --from-github v0.8.0"}, []string{"vv0.8.0"}},
		{"client older", "0.6.0", "0.7.0", "other build", "fail",
			[]string{"is not the relay's release 0.7.0", "Run tincan upgrade"}, []string{"relay-upgrade"}},
		{"same release", "0.7.0", "0.7.0", "old binary", "ok",
			[]string{"matches the relay's release"}, nil},
		{"development client", "0.0.1-dev", "0.7.0", "other build", "fail",
			[]string{"Run tincan upgrade"}, []string{"relay-upgrade"}},
		{"unknown relay version", "0.8.0", "", "other build", "fail",
			[]string{"Run tincan upgrade"}, []string{"relay-upgrade"}},
		{"unparsable relay version", "0.8.0", "nightly", "other build", "fail",
			[]string{"Run tincan upgrade"}, []string{"relay-upgrade"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setVersion(t, tc.client)
			files := map[string]string{platformFile: tc.build}
			if tc.relay != "" {
				files["VERSION"] = tc.relay
			}
			m := meshWithDist(t, files)
			exe, _ := fakeExe(t)
			c := versionCheck(t.Context(), m.Client(t, "muse"), exe)
			text := c.Detail + "\n" + c.Fix
			if c.Status != tc.status {
				t.Fatalf("status = %q, want %q: %s", c.Status, tc.status, text)
			}
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q in %q", w, text)
				}
			}
			for _, w := range tc.notWant {
				if strings.Contains(text, w) {
					t.Errorf("unexpected %q in %q", w, text)
				}
			}
		})
	}
}

// The unanswered-wakes check lists every unanswered agent with its last wake
// result on an admin device, says all is well when none is, and is skipped
// on a device that is not an admin.
func TestUnansweredWakeCheck(t *testing.T) {
	now := time.Now()
	roster := fmt.Sprintf(`{"agents":[
{"name":"grokbot","wake":"webhook","woken_at":%q,"wake_result":"ok","unanswered":true},
{"name":"hermes","wake":"webhook","woken_at":%q,"wake_result":"ok"},
{"name":"instinct","wake":"email","woken_at":%q,"wake_result":"api.agentmail.to returned 502 Bad Gateway","unanswered":true}]}`,
		now.Add(-12*time.Minute).Format(time.RFC3339), now.Format(time.RFC3339), now.Add(-3*time.Minute).Format(time.RFC3339))
	for _, tc := range []struct {
		name, roster string
		admin        int
		status       string
		want         []string
	}{
		{"unanswered", roster, 200, "warn", []string{
			"grokbot woken 12m ago, no check-in (webhook ok); instinct woken 3m ago, no check-in (email failed: api.agentmail.to returned 502 Bad Gateway)",
			"same webhook or email",
			"next check-in"}},
		{"none", `{"agents":[{"name":"hermes","wake":"webhook"}]}`, 200, "ok", []string{"no webhook or email agent is waiting on an unanswered wake"}},
		{"not admin", roster, 403, "ok", []string{"skipped", "admin device"}},
		{"old relay", roster, 404, "ok", []string{"skipped"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/agents":
					fmt.Fprint(w, tc.roster)
				case "/v1/admin/held":
					w.WriteHeader(tc.admin)
					if tc.admin == 200 {
						fmt.Fprint(w, `[]`)
					} else {
						fmt.Fprint(w, `{"error":"no"}`)
					}
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			r, err := client.NewRelayFor(client.Config{Relay: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			c := unansweredCheck(t.Context(), r, now)
			text := c.Detail + "\n" + c.Fix
			if c.Name != "unanswered wakes" || c.Status != tc.status {
				t.Fatalf("check = %+v", c)
			}
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q in %q", w, text)
				}
			}
			if tc.admin != 200 && strings.Contains(text, "grokbot") {
				t.Errorf("non-admin check names agents: %q", text)
			}
		})
	}
}

// setupConsoleCheck asks the console's JSON routes the way the /admin/
// page does: kinds for the invite form, peers for the Tailnet devices
// section. Non-admin devices and relays that predate the console skip it.
func TestSetupConsoleCheck(t *testing.T) {
	for _, tc := range []struct {
		name      string
		kindsCode int
		kinds     string
		peersCode int
		peers     string
		status    string
		want      []string
	}{
		{"console", 200, `{"kinds":["hermes","codex"]}`, 200, `{"peers":[{},{},{}]}`, "ok", []string{"setup console at /admin/", "2 agent kinds", "lists 3 peers"}},
		{"no peers route", 200, `{"kinds":["hermes"]}`, 404, `{"error":"no"}`, "warn", []string{"1 agent kinds", "devices section cannot load"}},
		{"empty kinds", 200, `{"kinds":[]}`, 200, `{"peers":[]}`, "warn", []string{"no agent kinds"}},
		{"not admin", 403, `{"error":"no"}`, 403, `{"error":"no"}`, "ok", []string{"skipped", "admin device"}},
		{"old relay", 404, `{"error":"no"}`, 404, `{"error":"no"}`, "ok", []string{"skipped", "predates"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/admin/kinds":
					w.WriteHeader(tc.kindsCode)
					fmt.Fprint(w, tc.kinds)
				case "/v1/admin/peers":
					w.WriteHeader(tc.peersCode)
					fmt.Fprint(w, tc.peers)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			r, err := client.NewRelayFor(client.Config{Relay: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			c := setupConsoleCheck(t.Context(), r)
			text := c.Detail + "\n" + c.Fix
			if c.Name != "setup console" || c.Status != tc.status {
				t.Fatalf("check = %+v", c)
			}
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("missing %q in %q", w, text)
				}
			}
		})
	}
}

// The setup-console check also runs for an admin device that never
// joined: the console answers the same admin routes, so a configured
// relay is enough.
func TestSetupConsoleForUnjoinedAdmin(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	useConfig(t, client.Config{Relay: m.URL("admin")})
	stubTailnet(t, tailnetSelf("1.104.4", false))
	var found *check
	for _, c := range runDoctor(t.Context(), "", nil).Checks {
		if c.Name == "setup console" {
			got := c
			found = &got
			break
		}
	}
	if found == nil || found.Status != "ok" || !strings.Contains(found.Detail, "/admin/") {
		t.Fatalf("setup console check: %+v", found)
	}
}

// An unjoined admin laptop configured solely via TINCAN_RELAY (no saved
// config file) still gets the setup console check after a "not joined"
// whoami reply.
func TestSetupConsoleForUnjoinedAdminViaEnv(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	t.Setenv("TINCAN_CONFIG", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("TINCAN_RELAY", m.URL("admin"))
	stubTailnet(t, tailnetSelf("1.104.4", false))
	var found *check
	for _, c := range runDoctor(t.Context(), "", nil).Checks {
		if c.Name == "setup console" {
			got := c
			found = &got
			break
		}
	}
	if found == nil || found.Status != "ok" || !strings.Contains(found.Detail, "/admin/") {
		t.Fatalf("setup console check via TINCAN_RELAY: %+v", found)
	}
}

// doctor lists each running native host with its profile and build, and
// warns when one waits because another host holds its socket.
func TestNativeHostsCheck(t *testing.T) {
	if c := nativeHostsCheck(nil); c.Status != "ok" || !strings.Contains(c.Detail, "no Tincan extension native host") {
		t.Fatalf("none: %+v", c)
	}
	serving := []history.NativeHostPresence{
		{PID: 11, Profile: "", Build: "store", Version: "0.8.0", Socket: "/n/host.sock", State: "serving"},
		{PID: 12, Profile: "work", Build: "store", Version: "0.8.0", Socket: "/n/host-work.sock", State: "serving"},
	}
	c := nativeHostsCheck(serving)
	if c.Status != "ok" || !strings.Contains(c.Detail, "unnamed profile (store build 0.8.0, host.sock, pid 11)") || !strings.Contains(c.Detail, "profile work (store build 0.8.0, host-work.sock, pid 12)") {
		t.Fatalf("serving: %+v", c)
	}
	waiting := append(serving, history.NativeHostPresence{PID: 13, Build: "store", Socket: "/n/host.sock", State: "waiting", Reason: "another native host serves host.sock (two Chrome profiles are unnamed: name one in the extension's options page)"})
	c = nativeHostsCheck(waiting)
	if c.Status != "warn" || !strings.Contains(c.Detail, "waiting: unnamed profile (store build, host.sock, pid 13): another native host serves host.sock") || !strings.Contains(c.Fix, "Name every profile but one") {
		t.Fatalf("waiting: %+v", c)
	}
}

// Presence files whose host is gone are dropped.
func TestReadNativeHostsDropsDeadHosts(t *testing.T) {
	dir := t.TempDir()
	write := func(pid int, state string) {
		b, _ := json.Marshal(history.NativeHostPresence{PID: pid, Build: "store", Socket: "/n/host.sock", State: state})
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(os.Getpid(), "serving")
	write(1<<22+7, "waiting") // no such process
	hosts := history.ReadNativeHosts(dir)
	if len(hosts) != 1 || hosts[0].PID != os.Getpid() {
		t.Fatalf("hosts %+v", hosts)
	}
	if c := nativeHostsCheck(hosts); c.Status != "ok" {
		t.Fatalf("dead waiting host still warned: %+v", c)
	}
}

func TestDoctorWarnsWhenTaskHostsLackFallback(t *testing.T) {
	var status atomic.Pointer[client.TaskFallbackStatus]
	status.Store(&client.TaskFallbackStatus{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/agents" {
			t.Errorf("unexpected route %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(client.Roster{TaskFallback: status.Load()})
	}))
	defer srv.Close()
	r, err := client.NewRelay(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}

	if got := taskFallbackCheck(t.Context(), r); got != nil {
		t.Fatalf("warning without any task hosts = %+v", got)
	}
	status.Store(&client.TaskFallbackStatus{Hosts: []string{"grokbot"}})
	got := taskFallbackCheck(t.Context(), r)
	if got == nil || got.Status != "warn" || !strings.Contains(got.Detail, "grokbot") ||
		!strings.Contains(got.Fix, "tincan relay notify <agent>") {
		t.Fatalf("missing destination check = %+v", got)
	}
	status.Store(&client.TaskFallbackStatus{Hosts: []string{"grokbot"}, NotifySet: true})
	if got := taskFallbackCheck(t.Context(), r); got != nil {
		t.Fatalf("warning with fallback configured = %+v", got)
	}
}
