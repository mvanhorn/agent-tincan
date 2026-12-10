package cli

import (
	"fmt"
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

func TestOrcaBridgeRoutesRealRelayRequests(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a POSIX executable")
	}
	mesh := testrelay.New(t, relay.Config{})
	now := time.Now()
	mesh.Store.SetClock(func() time.Time { return now })
	ctx := t.Context()
	sender, bot := mesh.Client(t, "muse"), mesh.Client(t, "grokbot")
	side, home := orcaChatA, orcaChatB
	dir := t.TempDir()
	bin := filepath.Join(dir, "orca-cli")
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
	writeChats(fmt.Sprintf(`{"id":%q,"self":true},{"id":%q,"home":true}`, side, home))
	bridge := orcaBridge{bot: home, relay: bot, host: orcaCLI{bin, home}, state: orcaState(dir), links: []string{side}, log: t.Logf}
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
	bot.SetProject("orca." + side)
	if _, err := bot.Claim(ctx, ask.Request.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.Reply(ctx, ask.Request.ID, "fixture text answered", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	if got, err := sender.Get(ctx, ask.Request.ID, 0); err != nil || got.Status != envelope.StatusAnswered {
		t.Fatalf("ask settlement = %+v, %v", got, err)
	}
	bot.SetProject("")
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
