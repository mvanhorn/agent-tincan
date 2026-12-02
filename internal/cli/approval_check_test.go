package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

func TestApprovalCheckOffline(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "current.json")
	candidate := filepath.Join(dir, "candidate.json")

	if err := os.WriteFile(current, []byte(`{
		"gate": {
			"muse": {"from": ["grokbot"]},
			"council": {"from": []}
		},
		"notify": "grokbot",
		"hold_ttl": "2h"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte(`{
		"gate": {
			"muse": {"from": "*"},
			"instinct": {"from": []}
		},
		"notify": "instinct",
		"hold_ttl": "30m"
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--current", current, "--offline")
	if err != nil {
		t.Fatalf("approval check offline: %v", err)
	}
	wantMode := "mode 0644"
	if runtime.GOOS == "windows" {
		wantMode = "mode 0666"
	}
	for _, want := range []string{
		"valid",
		"offline",
		"hold_ttl: 2h0m0s -> 30m0s",
		"notify:   grokbot -> instinct",
		wantMode,
		"chmod 600",
		"council:",
		"restores its default kind hold",
		"instinct:",
		"loses room and task-host eligibility",
		`hold no asks (from: [])`,
		"muse:",
		`hold all asks (from: "*")`,
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("offline output missing %q:\n%s", want, stdout)
		}
	}

	// Invalid candidate fails with an error.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"gate":{"muse":{"from":"*","unless":["a"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runSplit(t, approvalGroupCmd(), "check", bad, "--offline"); err == nil {
		t.Fatal("expected invalid candidate to fail")
	}
}

func TestApprovalCheckOnlineWithRosterRoomsAndTaskHost(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	admin := m.Client(t, "admin")

	// Add council, dot-web, duet-web, and pass agents on the live relay.
	addAgent := func(name, kind string) {
		t.Helper()
		m.AddMachine(t, name, identity.Node{ID: "n-" + name, Name: name})
		code, err := admin.InviteKind(ctx, name, kind)
		if err != nil {
			t.Fatalf("invite %s: %v", name, err)
		}
		if _, err := m.Client(t, name).Join(ctx, code); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}
	addAgent("council-a", "council")
	addAgent("dot-a", "dot-web")
	addAgent("duet-a", "duet-web")
	addAgent("pass-a", "pass")
	if ok, err := m.Store.SetAgentKind(ctx, "muse", "codex"); !ok || err != nil {
		t.Fatalf("set muse kind: %v %v", ok, err)
	}
	if err := admin.Raw(ctx, "PUT", "/v1/agents/muse/task-host", map[string]bool{"task_host": true}, nil); err != nil {
		t.Fatalf("set task host: %v", err)
	}
	if _, err := client.CreateRoom(ctx, admin, "launch"); err != nil {
		t.Fatalf("create room: %v", err)
	}
	if _, err := client.AddRoomMember(ctx, admin, "launch", "muse"); err != nil {
		t.Fatalf("add room member: %v", err)
	}

	dir := t.TempDir()
	current := filepath.Join(dir, "current.json")
	candidate := filepath.Join(dir, "candidate.json")
	if err := os.WriteFile(current, []byte(`{
		"gate": {
			"duet-a": {"from": []},
			"pass-a": {"from": ["grokbot"]}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte(`{
		"gate": {
			"muse": {"from": []},
			"council-a": {"from": []},
			"dot-a": {"from": ["typo-sender"]},
			"instinct": {"unless": ["typo-exempt"]},
			"typo-target": {"from": "*"}
		},
		"notify": "typo-notify"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--current", current, "--relay", m.URL("admin"))
	if err != nil {
		t.Fatalf("approval check online: %v", err)
	}
	for _, want := range []string{
		`notify agent "typo-notify" is not on the current roster`,
		`target "typo-target" is not on the current roster (gates nothing)`,
		`target "dot-a": "typo-sender" in from list is not on the current roster`,
		`target "instinct": "typo-exempt" in unless list is not on the current roster`,
		"muse is currently a named task host and will be suspended",
		"muse is currently in room(s) launch and will be blocked from reading or posting",
		"turns OFF default kind hold for council",
		"replaces default kind hold for dot-web",
		"restores default kind hold for duet-web",
		"restores default kind hold for pass",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("online output missing %q:\n%s", want, stdout)
		}
	}

	// Verify --json output is well-formed and matches.
	jsonOut, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--current", current, "--relay", m.URL("admin"), "--json")
	if err != nil {
		t.Fatalf("approval check --json: %v", err)
	}
	var rep approvalCheckReport
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("unmarshal json: %v\n%s", err, jsonOut)
	}
	if !rep.Valid || !rep.RosterChecked || !rep.RoomsChecked {
		t.Fatalf("report flags = %+v", rep)
	}
	if len(rep.Warnings) < 6 {
		t.Fatalf("expected >= 6 warnings, got %+v", rep.Warnings)
	}

	// Strictly read-only: muse is still a task host and still in room launch.
	ro, err := admin.Roster(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range ro.Agents {
		if a.Name == "muse" && !a.TaskHost {
			t.Fatal("approval check mutated muse task_host")
		}
	}
	rms, err := client.Rooms(ctx, admin, true)
	if err != nil || len(rms) != 1 || len(rms[0].Members) != 1 || rms[0].Members[0] != "muse" {
		t.Fatalf("approval check mutated rooms: %+v %v", rms, err)
	}
}

// A remote --relay check without --current must NOT silently diff against a
// local approval.json in this machine's default relay state dir.
func TestApprovalCheckRemoteRelayDoesNotReadLocalStateDir(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))

	// Plant a decoy approval.json in the local machine's default state dir.
	localState := defaultStateDir()
	if err := os.MkdirAll(localState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localState, "approval.json"), []byte(`{
		"gate": {"local-decoy-target": {"from": "*"}},
		"notify": "local-decoy-notify",
		"hold_ttl": "9h"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	candidate := filepath.Join(t.TempDir(), "candidate.json")
	if err := os.WriteFile(candidate, []byte(`{"gate":{"muse":{"from":["grokbot"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--relay", m.URL("admin"))
	if err != nil {
		t.Fatalf("approval check --relay: %v", err)
	}
	if strings.Contains(stdout, "local-decoy-target") || strings.Contains(stdout, "local-decoy-notify") || strings.Contains(stdout, "9h") {
		t.Fatalf("remote --relay check read local state dir approval.json:\n%s", stdout)
	}
	if !strings.Contains(stdout, "pass --current <file>") {
		t.Fatalf("remote --relay check without --current should advise --current:\n%s", stdout)
	}

	jsonOut, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--relay", m.URL("admin"), "--json")
	if err != nil {
		t.Fatalf("approval check --relay --json: %v", err)
	}
	var rep approvalCheckReport
	if err := json.Unmarshal([]byte(jsonOut), &rep); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, jsonOut)
	}
	if rep.CurrentKnown || rep.CurrentPath != "" {
		t.Fatalf("expected CurrentKnown=false and empty CurrentPath, got %+v", rep)
	}
	if len(rep.Targets) != 1 || rep.Targets[0].Name != "muse" {
		t.Fatalf("expected only candidate target muse, got %+v", rep.Targets)
	}
}

// Room eligibility and task-host eligibility follow different relay rules:
// phone and web chat agents can join rooms (so gating removes/restores room
// eligibility) while already being ineligible for task hosting by kind.
func TestApprovalCheckSeparatesRoomAndTaskHostEligibility(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	admin := m.Client(t, "admin")

	addAgent := func(name, kind string) {
		t.Helper()
		m.AddMachine(t, name, identity.Node{ID: "n-" + name, Name: name})
		code, err := admin.InviteKind(ctx, name, kind)
		if err != nil {
			t.Fatalf("invite %s: %v", name, err)
		}
		if _, err := m.Client(t, name).Join(ctx, code); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
	}
	addAgent("my-phone", "phone")
	addAgent("web-chat", "chatgpt-web")
	addAgent("web-chat-ungate", "claude-web")

	dir := t.TempDir()
	current := filepath.Join(dir, "current.json")
	candidate := filepath.Join(dir, "candidate.json")
	if err := os.WriteFile(current, []byte(`{
		"gate": {
			"web-chat-ungate": {"from": ["grokbot"]}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte(`{
		"gate": {
			"my-phone": {"from": []},
			"web-chat": {"from": ["grokbot"]}
		}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, _, err := runSplit(t, approvalGroupCmd(), "check", candidate, "--current", current, "--relay", m.URL("admin"))
	if err != nil {
		t.Fatalf("approval check: %v", err)
	}
	for _, want := range []string{
		"my-phone (phone):",
		"loses room eligibility",
		"already ineligible for task hosting (a phone agent asks and takes no requests)",
		"web-chat (chatgpt-web):",
		"already ineligible for task hosting (a chatgpt-web agent is driven through a web chat page and has no task tools)",
		"web-chat-ungate (claude-web):",
		"regains room eligibility (still ineligible for task hosting: a claude-web agent is driven through a web chat page and has no task tools)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("eligibility output missing %q:\n%s", want, stdout)
		}
	}
}
