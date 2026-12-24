package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

const (
	orcaChatA = "11111111-1111-4111-8111-111111111111"
	orcaChatB = "22222222-2222-4222-8222-222222222222"
)

func newOrcaBridgeFixture(t *testing.T, mesh *testrelay.Mesh, home string) (orcaBridge, func(string)) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX executable")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "orca-cli")
	config := filepath.Join(dir, "grokbot.json")
	if err := client.SaveConfigTo(config, client.Config{Relay: mesh.URL("grokbot"), Agent: "grokbot"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TINCAN_CONFIG", config)
	t.Setenv("ORCA_TEST_DIR", dir)
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
set -eu
case "$1:$2" in
  bot:chats) cat "$ORCA_TEST_DIR/chats.json" ;;
  agent:send)
    printf '%s %s\n' "$3" "$4" >> "$ORCA_TEST_DIR/sends"
    printf '{"ok":true,"result":{"status":"accepted","receipt":{"orcaSessionId":"%s","requestId":"33333333-3333-4333-8333-333333333333"}}}\n' "${3#orca_session_id:}"
    ;;
  *) exit 2 ;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	writeChats := func(rows string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "chats.json"), []byte(`{"ok":true,"result":{"chats":[`+rows+`]}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	state := config + ".orca-" + home
	if err := os.Mkdir(state, 0700); err != nil {
		t.Fatal(err)
	}
	bridge := orcaBridge{bot: home, relay: mesh.Client(t, "grokbot"), host: orcaCLI{bin, home}, state: orcaState(state), log: t.Logf}
	return bridge, writeChats
}

func TestOrcaBridgeRoutesRealRelayRequests(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	now := time.Now()
	mesh.Store.SetClock(func() time.Time { return now })
	ctx := t.Context()
	sender := mesh.Client(t, "muse")
	side, home := orcaChatA, orcaChatB
	bridge, writeChats := newOrcaBridgeFixture(t, mesh, home)
	bot := bridge.relay
	bridge.links = []string{side}
	bin := bridge.host.binary
	dir := filepath.Dir(bin)
	writeChats(fmt.Sprintf(`{"id":%q,"self":true},{"id":%q,"home":true}`, side, home))
	if got, err := bridge.host.caller(ctx); got != side || err != nil {
		t.Fatalf("caller = %q, %v", got, err)
	}
	tick := func() {
		t.Helper()
		if err := bridge.tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkSends := func(targets ...string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, "sends"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(got)), "\n")
		if len(lines) != len(targets) {
			t.Fatalf("wanted %d wakes, got %s", len(targets), got)
		}
		for i, target := range targets {
			if !strings.HasPrefix(lines[i], orcaSessionPrefix+target+" ") || strings.Contains(lines[i], "fixture text") {
				t.Fatalf("bad wake: %s", lines[i])
			}
		}
	}
	for range relay.MaxPeekPending + 1 {
		if _, err := mesh.Store.Enqueue(ctx, envelope.Request{
			From: "muse", To: "grokbot", Kind: envelope.KindAsk, Project: "orca." + home, Body: "fixture text stale target",
		}, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	ask, err := sender.Ask(client.WithProject(ctx, "orca."+side), "grokbot", "fixture text", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	tick()
	tick()
	checkSends(side)
	if names, err := mesh.Store.OpenAskNames(ctx, "grokbot"); err != nil || len(names) != 0 {
		t.Fatalf("routing inspection exposed unopened asks to policy: %v, %v", names, err)
	}
	claim := func() error {
		cmd := orcaCmd()
		cmd.SetArgs([]string{"claim", ask.Request.ID, "--bot", home, "--orca-bin", bin})
		return cmd.ExecuteContext(ctx)
	}
	writeChats(fmt.Sprintf(`{"id":%q},{"id":%q,"home":true,"self":true}`, side, home))
	if err := claim(); err == nil || !strings.Contains(err.Error(), "not addressed to this Orca chat") {
		t.Fatalf("sibling claim: %v", err)
	}
	if names, err := mesh.Store.OpenAskNames(ctx, "grokbot"); err != nil || len(names) != 0 {
		t.Fatalf("sibling claim changed policy exposure: %v, %v", names, err)
	}
	writeChats(fmt.Sprintf(`{"id":%q,"self":true},{"id":%q,"home":true}`, side, home))
	if _, err := mesh.Store.Claim(ctx, ask.Request.ID, "grokbot", time.Second); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if _, err := mesh.Store.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	tick()
	tick()
	checkSends(side, side)
	if err := claim(); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.Reply(ctx, ask.Request.ID, "fixture text answered", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	if got, err := sender.Get(ctx, ask.Request.ID, 0); err != nil || got.Status != envelope.StatusAnswered {
		t.Fatalf("ask settlement = %+v, %v", got, err)
	}
	for range 51 {
		req, err := mesh.Store.Enqueue(ctx, envelope.Request{
			From: "grokbot", To: "muse", Kind: envelope.KindAsk, Body: "fixture text unrelated reply",
		}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mesh.Store.Reply(ctx, req.ID, "muse", envelope.Reply{Status: envelope.StatusAnswered, Body: "fixture text unrelated answer"}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)

	out, err := bot.Ask(ctx, "muse", "fixture text outbound", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := bridge.state.record("origin:"+out.Request.ID, side+":0"); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Claim(ctx, out.Request.ID); err != nil {
		t.Fatal(err)
	}
	reply, err := sender.Reply(ctx, out.Request.ID, "fixture text delayed reply", envelope.StatusAnswered)
	if err != nil {
		t.Fatal(err)
	}
	if err := bridge.state.record("origin:"+out.Request.ID, fmt.Sprintf("%s:%d", side, reply.Generation)); err != nil {
		t.Fatal(err)
	}
	tick() // a captured peek of an inline reply is ignored
	checkSends(side, side)
	if err := bridge.state.record("origin:"+out.Request.ID, side+":-1"); err != nil {
		t.Fatal(err)
	}
	writeChats(fmt.Sprintf(`{"id":%q,"closed":true},{"id":%q,"home":true}`, side, home))
	tick()
	checkSends(side, side) // no sibling fallback while the origin is closed
	writeChats(fmt.Sprintf(`{"id":%q},{"id":%q,"home":true}`, side, home))
	tick()
	tick()
	checkSends(side, side, side)
	if n, err := mesh.Store.CountUnseenReplies(ctx, "grokbot"); err != nil || n != 52 {
		t.Fatalf("peeking changed unseen replies: count %d, error %v", n, err)
	}
	if got, err := bot.Get(ctx, out.Request.ID, 0); err != nil || got.Reply == nil || got.Reply.Body != "fixture text delayed reply" {
		t.Fatalf("late reply was not retrievable: %+v, %v", got, err)
	}

	writeChats(fmt.Sprintf(`{"id":%q,"home":true},{"id":%q,"home":true,"closed":true}`, side, home))
	if _, err := sender.Ask(ctx, "grokbot", "fixture text after replacing Home Chat", "", 0, false); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Ask(client.WithProject(ctx, "orca."+home), "grokbot", "fixture text stale target", "", 0, false); err != nil {
		t.Fatal(err)
	}
	tick()
	checkSends(side, side, side, side)
	if _, err := bridge.host.caller(ctx); err == nil {
		t.Fatal("a shell without a self row must not acquire an origin")
	}
}

func TestOrcaClaimRendersAndAcknowledgesTaskNotices(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	ctx := t.Context()
	bridge, writeChats := newOrcaBridgeFixture(t, mesh, orcaChatA)
	writeChats(fmt.Sprintf(`{"id":%q,"home":true,"self":true}`, orcaChatA))
	admin := mesh.Client(t, "admin")
	if err := admin.SetKind(ctx, "grokbot", "orca"); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.SetTaskHost(ctx, "grokbot", true); err != nil {
		t.Fatal(err)
	}
	const title = "Check fixture booking"
	task, err := client.AddTask(ctx, mesh.Client(t, "instinct"), false, client.TaskAdd{Title: title, Assignee: "muse"})
	if err != nil {
		t.Fatal(err)
	}
	worker := mesh.Client(t, "muse")
	if _, err := worker.Claim(ctx, task.Task.CurrentRequest); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Reply(ctx, task.Task.CurrentRequest, "fixture result detail", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	if queued, err := client.TaskBriefingNow(ctx, admin); err != nil || !queued {
		t.Fatalf("briefing queued = %v, %v", queued, err)
	}
	if err := bridge.tick(ctx); err != nil {
		t.Fatal(err)
	}
	wakes, err := os.ReadFile(filepath.Join(filepath.Dir(bridge.host.binary), "sends"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wakes, []byte(title)) || bytes.Contains(wakes, []byte("reply on that same ID")) {
		t.Fatalf("task notice wake should only direct the chat to its claim: %s", wakes)
	}
	pending, err := bridge.relay.Peek(ctx, 0)
	if err != nil || len(pending.Pending) != 2 {
		t.Fatalf("expected a notice and a briefing: %+v, %v", pending.Pending, err)
	}
	want := map[string]string{
		"Relay task notice":   fmt.Sprintf("Task #%d %s: muse sent a result.", task.Task.ID, title),
		"Relay task briefing": "Morning briefing.",
	}
	for _, req := range pending.Pending {
		if !bytes.Contains(wakes, []byte("tincan orca claim "+req.ID)) {
			t.Fatalf("no Orca wake for %s", req.ID)
		}
		var output bytes.Buffer
		claim := orcaCmd()
		claim.SetOut(&output)
		claim.SetArgs([]string{"claim", req.ID, "--bot", bridge.bot, "--orca-bin", bridge.host.binary})
		if err := claim.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
		heading, _, _ := strings.Cut(output.String(), " "+req.ID)
		message, ok := want[heading]
		if !ok {
			t.Fatalf("unexpected claimed notice: %s", &output)
		}
		delete(want, heading)
		for _, text := range []string{"owner_message (notice request ID " + req.ID + "): " + message, title, "tincan tasks told <notice request IDs>"} {
			if !strings.Contains(output.String(), text) {
				t.Errorf("%s missing %q: %s", heading, text, &output)
			}
		}
		_, ownerLine, _ := strings.Cut(output.String(), "owner_message (notice request ID ")
		noticeID, _, _ := strings.Cut(ownerLine, "):")
		if noticeID != req.ID {
			t.Fatalf("owner message did not provide the claimed notice ID: %s", &output)
		}
		told := tasksCmd()
		told.SetArgs([]string{"told", noticeID})
		if err := told.ExecuteContext(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOrcaRoutingLookupPreservesReadAndAuthorization(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	ctx := t.Context()
	sender, target := mesh.Client(t, "muse"), mesh.Client(t, "grokbot")
	project := "orca." + orcaChatA
	ask, err := sender.Ask(client.WithProject(ctx, project), "grokbot", "private fixture text", "", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := target.Raw(ctx, http.MethodGet, "/v1/requests/"+ask.Request.ID+"/routing", nil, &fields); err != nil {
		t.Fatal(err)
	}
	if len(fields) != 4 || fields["project"] != project || fields["status"] != "queued" || fields["kind"] != "ask" || fields["round"] != float64(0) {
		t.Fatalf("unexpected routing metadata: %v", fields)
	}
	if _, err := sender.RequestRouting(ctx, ask.Request.ID); !client.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("non-target routing lookup: %v, want 404", err)
	}
	held, err := mesh.Store.Enqueue(ctx, envelope.Request{
		From: "muse", To: "grokbot", Kind: envelope.KindAsk, Status: envelope.StatusHeld, Project: project, Body: "held fixture text",
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.RequestRouting(ctx, held.ID); !client.IsStatus(err, http.StatusNotFound) {
		t.Fatalf("held routing lookup: %v, want 404", err)
	}
	if names, err := mesh.Store.OpenAskNames(ctx, "grokbot"); err != nil || len(names) != 0 {
		t.Fatalf("metadata changed open asks: %v, %v", names, err)
	}
	if result, err := target.Get(ctx, ask.Request.ID, 0); err != nil || result.Request.Body != "private fixture text" {
		t.Fatalf("ordinary get: %+v, %v", result, err)
	}
	if names, err := mesh.Store.OpenAskNames(ctx, "grokbot"); err != nil || len(names) != 1 || names[0] != "muse" {
		t.Fatalf("ordinary get no longer opens the ask: %v, %v", names, err)
	}
}
