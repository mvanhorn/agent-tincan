package t3bridge

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// replyErrRelay wraps a real relay client but fails every Reply with err.
type replyErrRelay struct {
	RelayClient
	err     error
	getErr  error
	mu      sync.Mutex
	replies int
}

func (r *replyErrRelay) Reply(ctx context.Context, id, body string, status envelope.Status) (envelope.Reply, error) {
	r.mu.Lock()
	r.replies++
	r.mu.Unlock()
	return envelope.Reply{}, r.err
}

func (r *replyErrRelay) Get(ctx context.Context, id string, wait time.Duration) (client.Result, error) {
	if r.getErr != nil {
		return client.Result{}, r.getErr
	}
	return client.Result{Status: envelope.StatusAnswered}, nil
}

func (r *replyErrRelay) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.replies
}

func newClosedRequestBridge(t *testing.T, replyErr error) (*Bridge, *replyErrRelay, *StateStore) {
	t.Helper()
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")

	fake := newFakeT3Server(t)
	fake.threads["thr-closed"] = ThreadReadResult{
		Thread: ThreadSummary{ThreadID: "thr-closed", Status: "idle"},
		Items:  []ThreadItem{{Type: "assistant_message", CreatedBy: "agent", Text: "Done."}},
	}
	mcpCli, err := NewMCPClient(fake.srv.URL, "tok", "0.36.0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	now := time.Now().UTC()
	if err := state.Update(func(d *StateData) error {
		d.Asks["req-closed"] = DispatchedAsk{RequestID: "req-closed", From: "muse", ThreadID: "thr-closed", CreatedAt: now, UpdatedAt: now}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stub := &replyErrRelay{RelayClient: t3Relay, err: replyErr}
	br, err := NewBridge(Config{
		Relay:  stub,
		T3:     mcpCli,
		State:  state,
		Routes: NewRouteStore(filepath.Join(dir, "t3-routes.json")),
	})
	if err != nil {
		t.Fatal(err)
	}
	return br, stub, state
}

func settleClosedThread(t *testing.T, br *Bridge, state *StateStore) bool {
	t.Helper()
	snap, err := state.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	m := MilestoneData{Type: "thread.run_settled", ThreadID: "thr-closed", Outcome: "completed"}
	return br.onThreadSettledLocked(context.Background(), snap, m, "evt-settle")
}

// A reply the relay refuses with 409 (the ask was already answered, expired or
// cancelled) can never succeed. The bridge must drop the ask and report the
// event handled; failing the event replays it and retries the reply forever.
func TestSettledReplyToClosedRequestIsNotRetried(t *testing.T) {
	closed := &client.APIError{Code: http.StatusConflict, Message: "request is not in a state that allows this"}
	br, stub, state := newClosedRequestBridge(t, closed)

	if !settleClosedThread(t, br, state) {
		t.Fatal("settle with a closed request reported unhandled; the event would be replayed")
	}
	if got := stub.count(); got != 1 {
		t.Fatalf("want 1 reply attempt, got %d", got)
	}
	snap, _ := state.Snapshot()
	if !snap.Asks["req-closed"].Done {
		t.Fatal("ask refused with 409 was not marked done")
	}

	// A replay of the same settle must not try the reply again.
	if !settleClosedThread(t, br, state) {
		t.Fatal("replayed settle reported unhandled")
	}
	if got := stub.count(); got != 1 {
		t.Fatalf("closed ask was retried: %d reply attempts", got)
	}
}

// Any other reply failure is still transient: keep the ask and retry.
func TestSettledReplyTransientFailureStillRetries(t *testing.T) {
	br, stub, state := newClosedRequestBridge(t, errors.New("relay unreachable"))

	if settleClosedThread(t, br, state) {
		t.Fatal("transient reply failure reported handled; it would never be retried")
	}
	snap, _ := state.Snapshot()
	if snap.Asks["req-closed"].Done {
		t.Fatal("ask marked done after a transient failure")
	}
	if settleClosedThread(t, br, state) {
		t.Fatal("second transient failure reported handled")
	}
	if got := stub.count(); got != 2 {
		t.Fatalf("want 2 reply attempts, got %d", got)
	}
}

// A request that moved to another agent is not found, and stays so.
func TestSettledReplyToMovedRequestIsNotRetried(t *testing.T) {
	gone := &client.APIError{Code: http.StatusNotFound, Message: "request not found"}
	br, stub, state := newClosedRequestBridge(t, gone)
	stub.getErr = gone
	if !settleClosedThread(t, br, state) {
		t.Fatal("a request that moved away is still retried")
	}
}

// When the relay refuses the reply but cannot say whether the ask is closed,
// keep the ask and retry.
func TestRefusedReplyWithUnknownStateRetries(t *testing.T) {
	refused := &client.APIError{Code: http.StatusConflict, Message: "request is not in a state that allows this"}
	br, stub, state := newClosedRequestBridge(t, refused)
	for _, getErr := range []error{
		errors.New("relay unreachable"),
		&client.APIError{Code: http.StatusNotFound, Message: "404 page not found"}, // a proxy, not the relay
	} {
		stub.getErr = getErr
		if settleClosedThread(t, br, state) {
			t.Fatalf("%v: reported handled without knowing the ask is closed", getErr)
		}
		if snap, _ := state.Snapshot(); snap.Asks["req-closed"].Done {
			t.Fatalf("%v: ask dropped without knowing it is closed", getErr)
		}
	}
}

// openAsk is one real ask on a real relay, claimed by a bridge whose thread
// thr-open works on it. late moves the relay's clock forward.
type openAsk struct {
	t     *testing.T
	id    string
	br    *Bridge
	t3    *fakeT3Server
	mesh  *testrelay.Mesh
	muse  *client.Relay
	relay *client.Relay
	state *StateStore
	late  atomic.Int64
}

func newOpenAsk(t *testing.T) *openAsk {
	t.Helper()
	ctx := context.Background()
	o := &openAsk{t: t, t3: newFakeT3Server(t), mesh: testrelay.New(t, relay.Config{})}
	o.mesh.Store.SetClock(func() time.Time { return time.Now().Add(time.Duration(o.late.Load())) })
	o.muse = o.mesh.Client(t, "muse")
	o.relay = o.mesh.JoinOnMachineOf(t, "muse", "t3")
	sent, err := o.muse.Send(ctx, "t3", "Summarize the repo", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	o.id = sent.ID
	if _, err := o.relay.Claim(ctx, o.id); err != nil {
		t.Fatal(err)
	}
	o.t3.threads["thr-open"] = ThreadReadResult{
		Thread: ThreadSummary{ThreadID: "thr-open", Status: "idle"},
		Items:  []ThreadItem{{Type: "assistant_message", CreatedBy: "agent", Text: "Final summary."}},
	}
	mcpCli, err := NewMCPClient(o.t3.srv.URL, "tok", "0.36.0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	o.state = NewStateStore(filepath.Join(dir, "t3-state.json"))
	now := time.Now().UTC()
	if err := o.state.Update(func(d *StateData) error {
		d.Asks[o.id] = DispatchedAsk{RequestID: o.id, From: "muse", ThreadID: "thr-open", CreatedAt: now, UpdatedAt: now}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	o.br, err = NewBridge(Config{Relay: o.relay, T3: mcpCli, State: o.state, Routes: NewRouteStore(filepath.Join(dir, "t3-routes.json"))})
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// asks and settles hand the bridge a milestone, or its replay, and check
// whether it reports it handled.
func (o *openAsk) asks(question string, handled bool) {
	o.t.Helper()
	o.t3.mu.Lock()
	o.t3.pendingIDs["thr-open"] = []string{question}
	o.t3.mu.Unlock()
	m := MilestoneData{Type: "thread.needs_input", ThreadID: "thr-open", RequestID: question}
	if got := o.br.onThreadNeedsInputLocked(context.Background(), o.snapshot(), m, "evt-"+question); got != handled {
		o.t.Fatalf("question %s: handled = %v, want %v", question, got, handled)
	}
}

func (o *openAsk) settles(handled bool) {
	o.t.Helper()
	m := MilestoneData{Type: "thread.run_settled", ThreadID: "thr-open", Outcome: "completed"}
	if got := o.br.onThreadSettledLocked(context.Background(), o.snapshot(), m, "evt-settle"); got != handled {
		o.t.Fatalf("settle: handled = %v, want %v", got, handled)
	}
}

// handedBack polls the relay and gives the bridge the ask, as runRelayLoop does.
func (o *openAsk) handedBack() {
	o.t.Helper()
	inbox, err := o.relay.Poll(context.Background(), time.Second)
	if err != nil {
		o.t.Fatal(err)
	}
	if len(inbox.Requests) != 1 {
		o.t.Fatalf("want the ask in the inbox, got %d requests", len(inbox.Requests))
	}
	o.br.handleInboundRequest(context.Background(), inbox.Requests[0])
}

func (o *openAsk) snapshot() StateData {
	o.t.Helper()
	snap, err := o.state.Snapshot()
	if err != nil {
		o.t.Fatal(err)
	}
	return snap
}

func (o *openAsk) want(status envelope.Status, body string, done bool) {
	o.t.Helper()
	res, err := o.muse.Get(context.Background(), o.id, 0)
	if err != nil {
		o.t.Fatal(err)
	}
	if res.Status != status || body != "" && (res.Reply == nil || !strings.Contains(res.Reply.Body, body)) {
		o.t.Fatalf("want %s with %q, got %s: %+v", status, body, res.Status, res.Reply)
	}
	if got := o.snapshot().Asks[o.id].Done; got != done {
		o.t.Fatalf("ask done = %v, want %v", got, done)
	}
}

// The claim ran out before the thread asked its question. The ask is still
// open: the question is retried and arrives once the relay has handed the ask
// back, and the final answer after it.
func TestQuestionAfterTheLeaseRanOutKeepsTheAsk(t *testing.T) {
	o := newOpenAsk(t)
	o.late.Store(int64(relay.DefaultClaimLease + time.Minute))
	o.asks("q-1", false)
	o.want(envelope.StatusClaimed, "", false)

	o.mesh.Server.Sweep(context.Background())
	o.handedBack()
	o.asks("q-1", true)
	o.want(envelope.StatusNeedsInput, "q-1", false)

	if _, err := o.muse.Answer(context.Background(), o.id, "yes"); err != nil {
		t.Fatal(err)
	}
	o.settles(true)
	o.want(envelope.StatusAnswered, "Final summary.", true)
}

// The thread settles while its question still waits for the asker, for example
// because the owner answered it in T3. The final reply is refused until the
// asker answers, and must not be lost.
func TestSettleWhileAQuestionWaitsKeepsTheAsk(t *testing.T) {
	o := newOpenAsk(t)
	o.asks("q-1", true)
	o.settles(false)
	o.want(envelope.StatusNeedsInput, "q-1", false)

	if _, err := o.muse.Answer(context.Background(), o.id, "yes"); err != nil {
		t.Fatal(err)
	}
	o.settles(true)
	o.want(envelope.StatusAnswered, "Final summary.", true)
}

// The relay closed the ask with an acknowledgment when its claim ran out, and
// still takes the real answer. A question it refuses then is not retried, but
// must not cost the asker that answer.
func TestQuestionAfterAHeldAckKeepsTheFinalReply(t *testing.T) {
	ctx := context.Background()
	o := newOpenAsk(t)
	if err := o.mesh.Store.HoldAck(ctx, o.id, "t3", "Working on it.", time.Minute, time.Minute); err != nil {
		t.Fatal(err)
	}
	o.late.Store(int64(2 * time.Minute))
	o.mesh.Server.Sweep(ctx)
	o.want(envelope.StatusAnswered, "Working on it.", false)

	o.asks("q-1", true)
	o.settles(true)
	o.want(envelope.StatusAnswered, "Final summary.", true)
}

// An ask that really is closed ends the retries of a question, a permission
// notice and the final reply.
func TestClosedAskIsNotRetried(t *testing.T) {
	o := newOpenAsk(t)
	if _, err := o.relay.Reply(context.Background(), o.id, "answered elsewhere", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	o.asks("q-1", true)
	permission := MilestoneData{Type: "thread.needs_input", ThreadID: "thr-open", RequestID: "perm-1"} // not a listed question
	if !o.br.onThreadNeedsInputLocked(context.Background(), o.snapshot(), permission, "evt-perm") {
		t.Fatal("permission notice for a closed ask is retried")
	}
	o.settles(true)
	o.want(envelope.StatusAnswered, "answered elsewhere", true)
}
