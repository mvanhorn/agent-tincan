package t3bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// escalationDeniedText is the T3 Code error seen live when the bridge token's
// runtime-mode ceiling is below the target thread's mode.
const escalationDeniedText = `{"_tag":"OrchestratorMcpFailure","code":"runtime_mode_escalation_denied","message":"Thread \"thr-full\" runs in full-access/default, above this caller's approval-required/default limit. This call does not create an approval request. Have the user act directly in the target thread through an authorized client."}`

func TestClassifyDeliveryError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want deliveryErrClass
		code string
	}{
		{"escalation denied", fmt.Errorf("T3 tool t3_thread_send failed: %s", escalationDeniedText), deliveryPermanent, "runtime_mode_escalation_denied"},
		{"permission denied", errors.New(`T3 tool t3_thread_send failed: {"_tag":"OrchestratorMcpFailure","code":"permission_denied","message":"no"}`), deliveryPermanent, "permission_denied"},
		{"unknown code is transient", errors.New(`T3 tool t3_thread_send failed: {"_tag":"OrchestratorMcpFailure","code":"thread_busy","message":"try later"}`), deliveryTransient, "thread_busy"},
		{"network error", errors.New(`T3 MCP tools/call: dial tcp 127.0.0.1:3773: connect: connection refused`), deliveryTransient, ""},
		{"thread gone", errors.New("T3 tool t3_thread_send failed: thread not found"), deliveryThreadGone, ""},
		{"code without failure tag", errors.New(`{"code":"runtime_mode_escalation_denied"}`), deliveryTransient, ""},
		{"nil", nil, deliveryTransient, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyDeliveryError(tc.err); got != tc.want {
				t.Fatalf("classifyDeliveryError = %v, want %v", got, tc.want)
			}
			if got := t3FailureCode(tc.err); got != tc.code {
				t.Fatalf("t3FailureCode = %q, want %q", got, tc.code)
			}
		})
	}
}

func TestDeliveryBackoffDelayDoublesAndCaps(t *testing.T) {
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 320 * time.Second, 10 * time.Minute, 10 * time.Minute}
	for i, w := range want {
		if got := deliveryBackoffDelay(i + 1); got != w {
			t.Fatalf("deliveryBackoffDelay(%d) = %s, want %s", i+1, got, w)
		}
	}
	if got := deliveryBackoffDelay(1000); got != deliveryBackoffMax {
		t.Fatalf("deliveryBackoffDelay(1000) = %s, want cap", got)
	}
}

func TestDeliveryRetryReadyAndLogRateLimit(t *testing.T) {
	d := newDeliveryRetry()
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if !d.ready("r1", t0) {
		t.Fatal("fresh key must be ready")
	}
	n, delay, logIt := d.failure("r1", t0)
	if n != 1 || delay != 5*time.Second || !logIt {
		t.Fatalf("first failure = %d %s %v", n, delay, logIt)
	}
	if d.ready("r1", t0.Add(4*time.Second)) {
		t.Fatal("ready before backoff elapsed")
	}
	if !d.ready("r1", t0.Add(5*time.Second)) {
		t.Fatal("not ready after backoff elapsed")
	}
	_, _, logIt = d.failure("r1", t0.Add(5*time.Second))
	if logIt {
		t.Fatal("second failure inside the log window must not log")
	}
	_, _, logIt = d.failure("r1", t0.Add(deliveryLogEvery+time.Second))
	if !logIt {
		t.Fatal("failure after the log window must log again")
	}
	if !d.ready("r2", t0) {
		t.Fatal("other keys are independent")
	}
	d.clear("r1")
	if !d.ready("r1", t0) {
		t.Fatal("clear must reset the key")
	}
}

func TestDeliveryRetryConcurrentUse(t *testing.T) {
	d := newDeliveryRetry()
	now := time.Now()
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("r%d", i%4)
			for range 100 {
				d.ready(key, now)
				d.failure(key, now)
				if i%3 == 0 {
					d.clear(key)
				}
			}
		}(i)
	}
	wg.Wait()
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (f *fakeT3Server) setSendErr(threadID, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendErrText == nil {
		f.sendErrText = map[string]string{}
	}
	if text == "" {
		delete(f.sendErrText, threadID)
		return
	}
	f.sendErrText[threadID] = text
}

func (f *fakeT3Server) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sendCalls)
}

type externalRouteFixture struct {
	br     *Bridge
	fake   *fakeT3Server
	routes *RouteStore
	spy    *spyExternalRelay
	clock  *manualClock
	logs   *syncBuffer
	reqID  string
	asker  *client.Relay
}

// newExternalRouteFixture records an outbound ask from codex (running inside
// T3 thread threadID) to grokbot, and has grokbot answer it.
func newExternalRouteFixture(t *testing.T, threadID string) *externalRouteFixture {
	t.Helper()
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	codexRelay := mesh.JoinOnMachineOf(t, "muse", "codex")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.35.1")
	dir := t.TempDir()
	codexCfgPath := filepath.Join(dir, "codex.json")
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	clock := &manualClock{now: time.Now()}
	logs := &syncBuffer{}
	spy := &spyExternalRelay{inner: codexRelay}
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         routes,
		OwnAgent:       "t3",
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
		Logger:         log.New(logs, "", 0),
		Now:            clock.Now,
		ExternalRelayFactory: func(string) (ExternalReplyClient, error) {
			return spy, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sent, err := codexRelay.Send(ctx, "grokbot", "check production metrics", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.RecordOutbound(OutboundRoute{
		RequestID:     sent.ID,
		ThreadID:      threadID,
		ToAgent:       "grokbot",
		FromAgent:     "codex",
		FromConfig:    codexCfgPath,
		PromptSnippet: "check production metrics",
	}); err != nil {
		t.Fatal(err)
	}
	if in, err := grok.Poll(ctx, 50*time.Millisecond); err != nil || len(in.Requests) != 1 {
		t.Fatalf("grok poll: %+v, %v", in, err)
	}
	if _, err := grok.Claim(ctx, sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Reply(ctx, sent.ID, "All metrics green.", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	return &externalRouteFixture{br: br, fake: fake, routes: routes, spy: spy, clock: clock, logs: logs, reqID: sent.ID, asker: codexRelay}
}

func TestExternalLateReplyPermanentFailureGivesUpAndFallsBackToInbox(t *testing.T) {
	fx := newExternalRouteFixture(t, "thr-full")
	fx.fake.setSendErr("thr-full", escalationDeniedText)
	ctx := context.Background()

	for range 5 {
		fx.br.pollExternalRouteReplies(ctx)
		fx.clock.Advance(time.Hour)
	}
	if n := fx.fake.sendCount(); n != 1 {
		t.Fatalf("t3_thread_send called %d times, want exactly 1 before giving up", n)
	}
	rt, ok, err := fx.routes.Lookup(fx.reqID)
	if err != nil || !ok || !rt.Undeliverable || rt.UndeliverableReason != "runtime_mode_escalation_denied" {
		t.Fatalf("route = %+v ok=%v err=%v, want undeliverable with reason", rt, ok, err)
	}
	if pending, err := fx.routes.PendingExternalRoutes("t3"); err != nil || len(pending) != 0 {
		t.Fatalf("pending external routes = %+v (err %v), want none", pending, err)
	}
	logs := fx.logs.String()
	if c := strings.Count(logs, "giving up on external late reply"); c != 1 {
		t.Fatalf("give-up logged %d times, want 1:\n%s", c, logs)
	}
	if !strings.Contains(logs, "tincan t3 auth") || !strings.Contains(logs, "forwarded it to codex's Tincan inbox") {
		t.Fatalf("give-up log lacks the re-auth hint or fallback inbox:\n%s", logs)
	}
	// Fallback: the reply lands in codex's own inbox as a notify from t3.
	in, err := fx.asker.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var fwd []envelope.Request
	for _, r := range in.Requests {
		if r.From == "t3" && strings.Contains(r.Body, "All metrics green.") {
			fwd = append(fwd, r)
		}
	}
	if len(fwd) != 1 || fwd[0].Kind != envelope.KindNotify || !strings.Contains(fwd[0].Body, "runtime_mode_escalation_denied") {
		t.Fatalf("forwarded notify in codex's inbox = %+v, want exactly one", in.Requests)
	}
	if nrt, ok, _ := fx.routes.Lookup(fwd[0].ID); !ok || !nrt.Notice {
		t.Fatalf("forward %s not recorded as a notice route: %+v", fwd[0].ID, nrt)
	}
}

func TestExternalLateReplyTransientFailureBacksOffThenDelivers(t *testing.T) {
	fx := newExternalRouteFixture(t, "thr-flaky")
	fx.fake.setSendErr("thr-flaky", `{"_tag":"OrchestratorMcpFailure","code":"thread_busy","message":"try later"}`)
	ctx := context.Background()

	// A tight loop at the same instant attempts once.
	for range 10 {
		fx.br.pollExternalRouteReplies(ctx)
	}
	if n := fx.fake.sendCount(); n != 1 {
		t.Fatalf("send attempts inside first backoff window = %d, want 1", n)
	}
	if fx.spy.getCalls != 1 {
		t.Fatalf("relay Get calls while backing off = %d, want 1", fx.spy.getCalls)
	}
	fx.clock.Advance(deliveryBackoffBase)
	fx.br.pollExternalRouteReplies(ctx)
	fx.br.pollExternalRouteReplies(ctx)
	if n := fx.fake.sendCount(); n != 2 {
		t.Fatalf("send attempts after first backoff = %d, want 2", n)
	}
	// Second delay is doubled: half of it is not enough.
	fx.clock.Advance(deliveryBackoffBase)
	fx.br.pollExternalRouteReplies(ctx)
	if n := fx.fake.sendCount(); n != 2 {
		t.Fatalf("retried before doubled backoff elapsed: %d sends", n)
	}
	logs := fx.logs.String()
	if c := strings.Count(logs, "deliver external late reply"); c != 1 {
		t.Fatalf("failure line logged %d times, want 1 (rate-limited):\n%s", c, logs)
	}

	fx.fake.setSendErr("thr-flaky", "")
	fx.clock.Advance(deliveryBackoffBase)
	fx.br.pollExternalRouteReplies(ctx)
	if n := fx.fake.sendCount(); n != 3 {
		t.Fatalf("send attempts after recovery = %d, want 3", n)
	}
	if fx.spy.ackCalls != 1 {
		t.Fatalf("ack calls after delivery = %d, want 1", fx.spy.ackCalls)
	}
	rt, _, _ := fx.routes.Lookup(fx.reqID)
	if rt.Undeliverable || !rt.InlineDone || rt.DeliveredGen != 1 {
		t.Fatalf("route after delivery = %+v", rt)
	}
}

func TestOwnLateReplyPermanentFailureGivesUpOnce(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")
	fake := newFakeT3Server(t)
	fake.setSendErr("thr-full", escalationDeniedText)
	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.35.1")
	dir := t.TempDir()
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	logs := &syncBuffer{}
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         routes,
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
		Logger:         log.New(logs, "", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sent, err := t3Relay.Send(ctx, "grokbot", "check deploy", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.Record(sent.ID, "thr-full", "grokbot"); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Poll(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Claim(ctx, sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Reply(ctx, sent.ID, "Deploy is green.", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}

	in, err := t3Relay.Poll(ctx, 50*time.Millisecond)
	if err != nil || len(in.Replies) != 1 {
		t.Fatalf("t3 poll: %+v %v", in, err)
	}
	if deferred := br.handleUnseenReplies(ctx, in.Replies); deferred != 0 {
		t.Fatalf("deferred = %d after a permanent failure, want 0", deferred)
	}
	if n := fake.sendCount(); n != 1 {
		t.Fatalf("send attempts = %d, want 1", n)
	}
	rt, _, _ := routes.Lookup(sent.ID)
	if !rt.Undeliverable {
		t.Fatalf("route not marked undeliverable: %+v", rt)
	}
	// Acked, so the next poll does not hand it back and spin the loop.
	in2, err := t3Relay.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range in2.Replies {
		if r.Request.ID == sent.ID {
			t.Fatalf("reply %s returned again after give-up", sent.ID)
		}
	}
	if c := strings.Count(logs.String(), "giving up on late reply"); c != 1 {
		t.Fatalf("give-up logged %d times:\n%s", c, logs.String())
	}
}

func TestExternalForwardResumesAfterInterruptedGiveUp(t *testing.T) {
	// Simulates a bridge that saved the give-up and then stopped (crash or
	// failed save) before forwarding: the route stays pending and the next
	// poll forwards once without another T3 send.
	fx := newExternalRouteFixture(t, "thr-full")
	if err := fx.routes.MarkUndeliverable(fx.reqID, "runtime_mode_escalation_denied", true); err != nil {
		t.Fatal(err)
	}
	if pending, _ := fx.routes.PendingExternalRoutes("t3"); len(pending) != 1 {
		t.Fatalf("forward-pending route not pending: %+v", pending)
	}
	ctx := context.Background()
	fx.br.pollExternalRouteReplies(ctx)
	fx.br.pollExternalRouteReplies(ctx)
	if n := fx.fake.sendCount(); n != 0 {
		t.Fatalf("T3 send attempted %d times for an undeliverable route", n)
	}
	rt, _, _ := fx.routes.Lookup(fx.reqID)
	if !rt.Undeliverable || rt.ForwardPending {
		t.Fatalf("route after resumed forward = %+v", rt)
	}
	in, err := fx.asker.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if n := countForwards(in.Requests, "All metrics green."); n != 1 {
		t.Fatalf("forwards in codex's inbox = %d, want 1", n)
	}
}

func TestExternalForwardNotResentWhenOnlySaveIsLeft(t *testing.T) {
	// The notify went out but clearing ForwardPending failed: later polls
	// only retry the save.
	fx := newExternalRouteFixture(t, "thr-full")
	if err := fx.routes.MarkUndeliverable(fx.reqID, "runtime_mode_escalation_denied", true); err != nil {
		t.Fatal(err)
	}
	fx.br.delivery.markForwarded(fx.reqID, 1)
	ctx := context.Background()
	fx.br.pollExternalRouteReplies(ctx)
	in, err := fx.asker.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if n := countForwards(in.Requests, "All metrics green."); n != 0 {
		t.Fatalf("notify re-sent %d times after it was already forwarded", n)
	}
	if rt, _, _ := fx.routes.Lookup(fx.reqID); rt.ForwardPending {
		t.Fatalf("ForwardPending not cleared: %+v", rt)
	}
	if fx.br.delivery.wasForwarded(fx.reqID, 1) {
		t.Fatal("forwarded marker kept after the save succeeded")
	}
}

func countForwards(reqs []envelope.Request, body string) int {
	n := 0
	for _, r := range reqs {
		if r.From == "t3" && r.Kind == envelope.KindNotify && strings.Contains(r.Body, body) {
			n++
		}
	}
	return n
}

func TestDeliveryRetryForwardedTracksGeneration(t *testing.T) {
	d := newDeliveryRetry()
	d.markForwarded("r1", 1)
	if !d.wasForwarded("r1", 1) {
		t.Fatal("generation 1 should count as forwarded")
	}
	if d.wasForwarded("r1", 2) {
		t.Fatal("a newer generation must not count as forwarded")
	}
	d.markForwarded("r1", 2)
	if !d.wasForwarded("r1", 1) || !d.wasForwarded("r1", 2) {
		t.Fatal("generation 2 forward covers 1 and 2")
	}
}

func TestExternalForwardSendsNewerGenerationWhenOnlySaveWasLeft(t *testing.T) {
	// Generation 1 was forwarded but the save failed; a newer reply arrived
	// before the retry. It must be forwarded too, not swallowed.
	fx := newExternalRouteFixture(t, "thr-full")
	if err := fx.routes.MarkUndeliverable(fx.reqID, "runtime_mode_escalation_denied", true); err != nil {
		t.Fatal(err)
	}
	fx.br.delivery.markForwarded(fx.reqID, 0) // an older generation than the stored reply
	ctx := context.Background()
	fx.br.pollExternalRouteReplies(ctx)
	in, err := fx.asker.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if n := countForwards(in.Requests, "All metrics green."); n != 1 {
		t.Fatalf("newer generation forwards = %d, want 1", n)
	}
}

func TestGiveUpExternalReplySkipsCrossRelayForward(t *testing.T) {
	bridgeMesh := testrelay.New(t, relay.Config{})
	t3Relay := bridgeMesh.JoinOnMachineOf(t, "muse", "t3")
	wrongCodex := bridgeMesh.JoinOnMachineOf(t, "muse", "codex")

	otherMesh := testrelay.New(t, relay.Config{})
	otherCodex := otherMesh.JoinOnMachineOf(t, "muse", "codex")
	otherGrok := otherMesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	fake.setSendErr("thr-full", escalationDeniedText)
	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.35.2")

	dir := t.TempDir()
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	otherCfgPath := filepath.Join(dir, "codex-other.json")
	if err := client.SaveConfigTo(otherCfgPath, client.Config{Agent: "codex", Relay: otherCodex.Base()}); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         routes,
		OwnAgent:       "t3",
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
		Logger:         log.New(logs, "", 0),
		ExternalRelayFactory: func(string) (ExternalReplyClient, error) {
			return otherCodex, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	sent, err := otherCodex.Send(ctx, "grokbot", "check other relay", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.RecordOutbound(OutboundRoute{
		RequestID:     sent.ID,
		ThreadID:      "thr-full",
		ToAgent:       "grokbot",
		FromAgent:     "codex",
		FromConfig:    otherCfgPath,
		PromptSnippet: "check other relay",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := otherGrok.Poll(ctx, 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, err := otherGrok.Claim(ctx, sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := otherGrok.Reply(ctx, sent.ID, "Secret on other relay.", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}

	br.pollExternalRouteReplies(ctx)

	// Route is marked undeliverable (stopped) with no cross-relay forward to wrongCodex.
	rt, _, _ := routes.Lookup(sent.ID)
	if !rt.Undeliverable || rt.ForwardPending {
		t.Fatalf("expected undeliverable without forward_pending, got %+v", rt)
	}
	wrongIn, err := wrongCodex.Poll(ctx, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if n := countForwards(wrongIn.Requests, "Secret on other relay."); n != 0 {
		t.Fatalf("cross-relay forward leaked to wrong relay's codex (%d notifies)", n)
	}
	if !strings.Contains(logs.String(), "uses a different relay") {
		t.Fatalf("expected cross-relay skip log, got:\n%s", logs.String())
	}
}
