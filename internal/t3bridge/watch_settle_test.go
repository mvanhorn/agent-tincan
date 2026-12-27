package t3bridge

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

type watchSettleFixture struct {
	t     *testing.T
	ctx   context.Context
	mesh  *testrelay.Mesh
	t3    *client.Relay
	grok  *client.Relay
	fake  *fakeT3Server
	state *StateStore
	br    *Bridge
}

func newWatchSettleFixture(t *testing.T) *watchSettleFixture {
	t.Helper()
	mesh := testrelay.New(t, relay.Config{})
	f := &watchSettleFixture{
		t:    t,
		ctx:  context.Background(),
		mesh: mesh,
		t3:   mesh.JoinOnMachineOf(t, "muse", "t3"),
		grok: mesh.Client(t, "grokbot"),
		fake: newFakeT3Server(t),
	}
	mcpCli, _ := NewMCPClient(f.fake.srv.URL, "tok", "0.36.0")
	dir := t.TempDir()
	f.state = NewStateStore(filepath.Join(dir, "t3-state.json"))
	br, err := NewBridge(Config{
		Relay:    f.t3,
		T3:       mcpCli,
		State:    f.state,
		Routes:   NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		PollHold: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.br = br
	return f
}

// setThread replaces the fake thread. activeRun is the running run ("" when idle).
func (f *watchSettleFixture) setThread(status, activeRun, latestRun string, texts ...string) {
	var items []ThreadItem
	for _, tx := range texts {
		items = append(items, ThreadItem{Type: "assistant_message", Text: tx})
	}
	f.fake.mu.Lock()
	f.fake.threads["thr-live"] = ThreadReadResult{
		Thread: ThreadSummary{ThreadID: "thr-live", Title: "Live thread", Link: "https://app.t3.codes/threads/e/thr-live",
			Status: status, ActiveRunID: activeRun, LatestRunID: latestRun},
		Items: items,
	}
	f.fake.mu.Unlock()
}

// watch sends "watch thr-live" from grokbot and runs the bridge's real watch directive.
func (f *watchSettleFixture) watch() envelope.Request {
	f.t.Helper()
	req, err := f.grok.Send(f.ctx, "t3", "watch thr-live", envelope.KindAsk, "", false)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.t3.Claim(f.ctx, req.ID); err != nil {
		f.t.Fatal(err)
	}
	f.br.handleWatchDirective(f.ctx, req, Directive{Kind: DirectiveWatch, ThreadID: "thr-live"})
	return req
}

func settledEvent(id, runID string) EventOccurrence {
	data := map[string]any{"type": "thread.run_settled", "threadId": "thr-live", "outcome": "completed"}
	if runID != "" {
		data["runId"] = runID
	}
	raw, _ := json.Marshal(data)
	return EventOccurrence{EventID: id, Cursor: "c-" + id, Data: raw}
}

func (f *watchSettleFixture) watchCount() int {
	snap, err := f.state.Snapshot()
	if err != nil {
		f.t.Fatal(err)
	}
	return len(snap.Watches["thr-live"])
}

// grokReplies returns replies grokbot has not seen yet and acks them, so a later
// call only shows replies that arrived since.
func (f *watchSettleFixture) grokReplies() []client.Result {
	in, err := f.grok.Poll(f.ctx, 30*time.Millisecond)
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, r := range in.Replies {
		ids = append(ids, r.Request.ID)
	}
	if len(ids) > 0 {
		if err := f.grok.AckReplies(f.ctx, ids); err != nil {
			f.t.Fatal(err)
		}
	}
	return in.Replies
}

// Real ordering seen on a live bridge: run 15 settles while a persistent watch's notice keeps
// failing, so its run_settled event sits in the retry queue. Run 16 starts, a teammate watches
// the thread, and the next retry of run 15's event lands while run 16 is running.
func TestBridgeDelayedOlderSettleDoesNotConsumeOneShotWatch(t *testing.T) {
	f := newWatchSettleFixture(t)
	f.setThread("completed", "", "run-15", "Run 15 final answer.")
	if err := f.state.Update(func(d *StateData) error {
		d.Watches["thr-live"] = []ThreadWatch{{ID: "persist", ThreadID: "thr-live", NotifyAgent: "lateagent",
			Events: []string{"thread.run_settled"}, CreatedAt: time.Now().UTC()}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ev15 := settledEvent("ev-run-15", "run-15")
	if f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", ev15) {
		t.Fatal("setup: run 15 settle should stay pending while the persistent notice cannot be sent")
	}
	f.br.enqueuePendingEvent("thread.run_settled", ev15)

	f.setThread("running", "run-16", "run-16", "Run 15 final answer.", "Interim: starting run 16.")
	req := f.watch()
	if f.watchCount() != 2 {
		t.Fatalf("watch directive should save a one-shot watch while run 16 runs, got %d watches", f.watchCount())
	}

	late := f.mesh.JoinOnMachineOf(t, "muse", "lateagent") // the persistent notice can now be delivered
	f.br.flushPendingEvents(f.ctx)                         // retry of run 15's event lands during run 16

	if got := f.grokReplies(); len(got) != 0 {
		t.Fatalf("delayed run 15 settle answered the run 16 watch: %q", got[0].Reply.Body)
	}
	if f.watchCount() != 2 {
		t.Fatalf("one-shot watch was consumed by an older run's settle, %d watches left", f.watchCount())
	}
	if f.br.hasPendingFor("thread.run_settled") {
		t.Fatal("older settle should be handled, not retried forever")
	}
	if in, err := late.Poll(f.ctx, 30*time.Millisecond); err != nil || len(in.Requests) != 1 {
		t.Fatalf("persistent watch should still get run 15's notice once, got %+v, %v", in.Requests, err)
	}

	f.setThread("completed", "", "run-16", "Run 15 final answer.", "Interim: starting run 16.", "Run 16 final answer.")
	if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-run-16", "run-16")) {
		t.Fatal("run 16 settle should be handled")
	}
	got := f.grokReplies()
	if len(got) != 1 || got[0].Reply.RequestID != req.ID || !strings.Contains(got[0].Reply.Body, "Run 16 final answer.") ||
		got[0].Reply.Status != envelope.StatusAnswered {
		t.Fatalf("want one answered reply with run 16's final text, got %+v", got)
	}
	if f.watchCount() != 1 {
		t.Fatalf("one-shot watch should be consumed by run 16's settle, %d watches left", f.watchCount())
	}
	// Replays of either event never answer twice.
	for _, ev := range []EventOccurrence{settledEvent("ev-run-16", "run-16"), settledEvent("ev-run-15b", "run-15")} {
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", ev) {
			t.Fatal("replayed settle should be handled")
		}
	}
	if got := f.grokReplies(); len(got) != 0 {
		t.Fatalf("watch answered twice: %+v", got)
	}
}

func TestBridgeOneShotWatchSettleRunChecks(t *testing.T) {
	t.Run("missing run id while running is retried, not consumed", func(t *testing.T) {
		f := newWatchSettleFixture(t)
		f.setThread("running", "run-16", "run-16", "Interim text.")
		f.watch()
		ev := settledEvent("ev-noid", "")
		if f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", ev) {
			t.Fatal("settle without a run id during a running run must stay pending")
		}
		if got := f.grokReplies(); len(got) != 0 || f.watchCount() != 1 {
			t.Fatalf("watch consumed by an unidentified settle: replies=%+v watches=%d", got, f.watchCount())
		}
		f.br.enqueuePendingEvent("thread.run_settled", ev)
		f.setThread("completed", "", "run-16", "Interim text.", "Final text.")
		f.br.flushPendingEvents(f.ctx)
		if got := f.grokReplies(); len(got) != 1 || !strings.Contains(got[0].Reply.Body, "Final text.") {
			t.Fatalf("want one reply with the final text after the run ends, got %+v", got)
		}
	})
	t.Run("settle for the active run while T3 still reports it running is retried", func(t *testing.T) {
		f := newWatchSettleFixture(t)
		f.setThread("running", "run-16", "run-16", "Interim text.")
		f.watch()
		if f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-lag", "run-16")) {
			t.Fatal("settle for a run T3 still reports active must stay pending")
		}
		if got := f.grokReplies(); len(got) != 0 || f.watchCount() != 1 {
			t.Fatalf("watch consumed while the run was still active: replies=%+v watches=%d", got, f.watchCount())
		}
		f.setThread("completed", "", "run-16", "Interim text.", "Final text.")
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-lag", "run-16")) {
			t.Fatal("retry after the run ended should be handled")
		}
		if got := f.grokReplies(); len(got) != 1 || !strings.Contains(got[0].Reply.Body, "Final text.") {
			t.Fatalf("want one reply with the final text, got %+v", got)
		}
	})
	t.Run("automatic continuation: earlier run's settle waits for the newer run", func(t *testing.T) {
		f := newWatchSettleFixture(t)
		f.setThread("running", "run-16", "run-16", "Interim text.")
		f.watch()
		f.setThread("running", "run-17", "run-17", "Run 16 answer.", "Continuation interim.")
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-16", "run-16")) {
			t.Fatal("an earlier run's settle should be handled")
		}
		if got := f.grokReplies(); len(got) != 0 || f.watchCount() != 1 {
			t.Fatalf("watch consumed by an earlier run while run 17 runs: replies=%+v watches=%d", got, f.watchCount())
		}
		f.setThread("completed", "", "run-17", "Run 16 answer.", "Continuation interim.", "Run 17 final.")
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-17", "run-17")) {
			t.Fatal("run 17 settle should be handled")
		}
		if got := f.grokReplies(); len(got) != 1 || !strings.Contains(got[0].Reply.Body, "Run 17 final.") {
			t.Fatalf("want one reply with run 17's final text, got %+v", got)
		}
	})
	t.Run("one-shot notify watch is not fired by an older settle", func(t *testing.T) {
		f := newWatchSettleFixture(t)
		late := f.mesh.JoinOnMachineOf(t, "muse", "onceagent")
		f.setThread("running", "run-16", "run-16", "Interim text.")
		if err := f.state.Update(func(d *StateData) error {
			d.Watches["thr-live"] = []ThreadWatch{{ID: "once", ThreadID: "thr-live", NotifyAgent: "onceagent", OneShot: true,
				Events: []string{"thread.run_settled"}, CreatedAt: time.Now().UTC()}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-15", "run-15")) {
			t.Fatal("an older settle should be handled")
		}
		if in, err := late.Poll(f.ctx, 30*time.Millisecond); err != nil || len(in.Requests) != 0 || f.watchCount() != 1 {
			t.Fatalf("--once watch fired by an older settle: requests=%d watches=%d err=%v", len(in.Requests), f.watchCount(), err)
		}
		f.setThread("completed", "", "run-16", "Interim text.", "Final text.")
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-16", "run-16")) {
			t.Fatal("run 16 settle should be handled")
		}
		if in, err := late.Poll(f.ctx, 30*time.Millisecond); err != nil || len(in.Requests) != 1 ||
			!strings.Contains(in.Requests[0].Body, "Final text.") || f.watchCount() != 0 {
			t.Fatalf("want one notice with the final text, got requests=%+v watches=%d err=%v", in.Requests, f.watchCount(), err)
		}
	})
	t.Run("idle thread: settle without run ids still fires (unchanged)", func(t *testing.T) {
		f := newWatchSettleFixture(t)
		f.setThread("running", "", "", "Interim text.")
		f.watch()
		f.setThread("completed", "", "", "Done.")
		if !f.br.handleMilestoneEvent(f.ctx, "thread.run_settled", settledEvent("ev-idle", "")) {
			t.Fatal("settle on an idle thread should be handled")
		}
		if got := f.grokReplies(); len(got) != 1 || !strings.Contains(got[0].Reply.Body, "Done.") {
			t.Fatalf("want one reply, got %+v", got)
		}
	})
}
