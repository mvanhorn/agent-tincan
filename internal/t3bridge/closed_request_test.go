package t3bridge

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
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
	mu      sync.Mutex
	replies int
}

func (r *replyErrRelay) Reply(ctx context.Context, id, body string, status envelope.Status) (envelope.Reply, error) {
	r.mu.Lock()
	r.replies++
	r.mu.Unlock()
	return envelope.Reply{}, r.err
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
