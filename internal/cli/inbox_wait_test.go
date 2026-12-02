package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// inbox --json includes any held claims as structured JSON fields instead of
// printing FormatHeld prose to stderr.
func TestInboxJSONIncludesHeldWithoutStderrProse(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	first, err := grok.Send(ctx, "muse", "first ask", envelope.KindAsk, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := muse.Claim(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	second, err := grok.Send(ctx, "muse", "second ask", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}

	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	stdout, stderr, err := runSplit(t, inboxCmd(), "--json")
	if err != nil {
		t.Fatalf("inbox --json: %v (stderr: %q)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("inbox --json wrote to stderr: %q", stderr)
	}
	var doc inboxJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal stdout: %v\n%s", err, stdout)
	}
	if len(doc.Requests) != 1 || doc.Requests[0].ID != second.ID || !doc.Requests[0].Claimed {
		t.Fatalf("requests = %+v, want claimed %s", doc.Requests, second.ID)
	}
	if len(doc.Held) != 2 {
		t.Fatalf("held = %+v, want 2 held claims", doc.Held)
	}
}

// wait --json outputs pure JSON with claimed requests and held claims, with no
// FormatHeld prose on stderr.
func TestWaitJSONIncludesHeldWithoutStderrProse(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	existing, err := grok.Send(ctx, "muse", "already held", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := muse.Claim(ctx, existing.ID); err != nil {
		t.Fatal(err)
	}
	incoming, err := grok.Send(ctx, "muse", "new wake task", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}

	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	stdout, stderr, err := runSplit(t, waitCmd(), "--json", "--timeout", "5s")
	if err != nil {
		t.Fatalf("wait --json: %v (stderr: %q)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("wait --json wrote to stderr: %q", stderr)
	}
	var doc waitJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal stdout: %v\n%s", err, stdout)
	}
	if len(doc.Requests) != 1 || doc.Requests[0].ID != incoming.ID || doc.Requests[0].Body != "new wake task" || !doc.Requests[0].Claimed {
		t.Fatalf("requests = %+v", doc.Requests)
	}
	if len(doc.Held) != 2 {
		t.Fatalf("held = %+v, want 2 held claims", doc.Held)
	}
}

// wait --json woken by an unread reply reports replies_waiting and leaves the
// reply unread for inbox.
func TestWaitJSONWokenByReplyLeavesReplyUnread(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	req := answered(t, m, "check status", "all green")

	useConfig(t, client.Config{Relay: m.URL("grokbot"), Agent: "grokbot"})
	stdout, stderr, err := runSplit(t, waitCmd(), "--json", "--timeout", "5s")
	if err != nil {
		t.Fatalf("wait --json: %v (stderr: %q)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q", stderr)
	}
	var doc waitJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if doc.RepliesWaiting != 1 || len(doc.Requests) != 0 {
		t.Fatalf("wait doc = %+v", doc)
	}
	// The reply is still unread for inbox.
	inOut, _, err := runSplit(t, inboxCmd(), "--json")
	if err != nil {
		t.Fatal(err)
	}
	var inDoc inboxJSON
	if err := json.Unmarshal([]byte(inOut), &inDoc); err != nil {
		t.Fatal(err)
	}
	if len(inDoc.Replies) != 1 || inDoc.Replies[0].Request.ID != req.ID {
		t.Fatalf("inbox replies = %+v, want %s", inDoc.Replies, req.ID)
	}
}

// inbox --held lets an agent re-read requests it currently holds without
// waiting for the claim lease to lapse, without claiming queued work.
func TestInboxHeldRereadsClaimedRequests(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	// Empty held list first.
	stdout, stderr, err := runSplit(t, inboxCmd(), "--held")
	if err != nil || !strings.Contains(stdout, "No claimed requests held.") || stderr != "" {
		t.Fatalf("empty --held: stdout=%q stderr=%q err=%v", stdout, stderr, err)
	}

	claimedReq, err := grok.Send(ctx, "muse", "secret build instructions", envelope.KindAsk, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := muse.Claim(ctx, claimedReq.ID); err != nil {
		t.Fatal(err)
	}
	if err := muse.Progress(ctx, claimedReq.ID, "working on step 1"); err != nil {
		t.Fatal(err)
	}
	// Leave a second request queued; --held must not claim it.
	queuedReq, err := grok.Send(ctx, "muse", "stay queued", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err = runSplit(t, inboxCmd(), "--held")
	if err != nil {
		t.Fatalf("inbox --held: %v", err)
	}
	if stderr != "" {
		t.Fatalf("inbox --held stderr = %q, want empty", stderr)
	}
	for _, want := range []string{"Status: claimed", "working on step 1", claimedReq.ID, "secret build instructions"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("inbox --held missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "stay queued") {
		t.Fatalf("inbox --held showed queued request:\n%s", stdout)
	}

	stdout, stderr, err = runSplit(t, inboxCmd(), "--held", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("inbox --held --json: err=%v stderr=%q", err, stderr)
	}
	var doc inboxJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if len(doc.Requests) != 1 || doc.Requests[0].ID != claimedReq.ID || doc.Requests[0].Body != "secret build instructions" || !doc.Requests[0].Claimed || doc.Requests[0].Progress == nil {
		t.Fatalf("held JSON requests = %+v", doc.Requests)
	}
	if len(doc.Held) != 1 || doc.Held[0].ID != claimedReq.ID {
		t.Fatalf("held JSON held = %+v", doc.Held)
	}

	// Verify queuedReq is still queued (unclaimed).
	res, err := grok.Get(ctx, queuedReq.ID, 0)
	if err != nil || res.Status != envelope.StatusQueued {
		t.Fatalf("queuedReq status = %s, err=%v; want queued", res.Status, err)
	}
}

// get <id> lets the claimed assignee re-read their own held request body in
// both plain text and JSON.
func TestGetRereadsClaimedRequestAsRecipient(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	req, err := grok.Send(ctx, "muse", "please inspect the diff", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := muse.Claim(ctx, req.ID); err != nil {
		t.Fatal(err)
	}

	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	stdout, _, err := runSplit(t, getCmd(), req.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, want := range []string{"Status: claimed", req.ID, "from grokbot", "please inspect the diff"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("recipient get missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, "No reply yet") {
		t.Errorf("recipient get printed sender-only text:\n%s", stdout)
	}

	stdout, stderr, err := runSplit(t, getCmd(), req.ID, "--json")
	wantExit(t, err, 2)
	if stderr != "" {
		t.Fatalf("get --json stderr = %q", stderr)
	}
	got := decodeOutcome(t, stdout)
	if got.Result.Request.Body != "please inspect the diff" || got.Result.Status != envelope.StatusClaimed {
		t.Fatalf("get --json = %+v", got)
	}
}

// inbox --peek reads queued requests and unread replies without claiming or
// acknowledging anything (both plain text and JSON).
func TestInboxPeekNonClaiming(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	// Create an unread reply for grokbot and a queued ask for grokbot.
	repReq := answered(t, m, "ask muse", "muse answered")
	queuedAsk, err := muse.Send(ctx, "grokbot", "please check logs", envelope.KindAsk, "", true)
	if err != nil {
		t.Fatal(err)
	}
	// Also hold one claimed request on grokbot so --peek --json includes held.
	heldAsk, err := muse.Send(ctx, "grokbot", "already claimed", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Claim(ctx, heldAsk.ID); err != nil {
		t.Fatal(err)
	}

	useConfig(t, client.Config{Relay: m.URL("grokbot"), Agent: "grokbot"})
	stdout, stderr, err := runSplit(t, inboxCmd(), "--peek", "--json")
	if err != nil {
		t.Fatalf("inbox --peek --json: %v (stderr: %q)", err, stderr)
	}
	if stderr != "" {
		t.Fatalf("inbox --peek --json wrote to stderr: %q", stderr)
	}
	var doc peekInboxJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal peek JSON: %v\n%s", err, stdout)
	}
	if doc.Queued != 1 || doc.Urgent != 1 || doc.Waiting != 2 {
		t.Fatalf("peek counts = %+v", doc)
	}
	if len(doc.Pending) != 1 || doc.Pending[0].ID != queuedAsk.ID {
		t.Fatalf("peek pending = %+v, want %s", doc.Pending, queuedAsk.ID)
	}
	if len(doc.Replies) != 1 || doc.Replies[0].Request.ID != repReq.ID {
		t.Fatalf("peek replies = %+v, want %s", doc.Replies, repReq.ID)
	}
	if len(doc.Held) != 1 || doc.Held[0].ID != heldAsk.ID {
		t.Fatalf("peek held = %+v, want %s", doc.Held, heldAsk.ID)
	}

	// Plain-text peek also leaves everything queued and unread.
	stdout, _, err = runSplit(t, inboxCmd(), "--peek", "--wait", "1s")
	if err != nil {
		t.Fatalf("inbox --peek text: %v", err)
	}
	for _, want := range []string{"Queued requests: 1 (1 urgent).", queuedAsk.ID, "Unread replies: 1.", repReq.ID} {
		if !strings.Contains(stdout, want) {
			t.Errorf("peek text missing %q:\n%s", want, stdout)
		}
	}

	// Verify queuedAsk is still queued (unclaimed) and repReq is still unread.
	res, err := muse.Get(ctx, queuedAsk.ID, 0)
	if err != nil || res.Status != envelope.StatusQueued {
		t.Fatalf("after peek, queuedAsk status = %s, err=%v; want queued", res.Status, err)
	}
	in, err := grok.Poll(ctx, 0)
	if err != nil || len(in.Requests) != 1 || in.Requests[0].ID != queuedAsk.ID || len(in.Replies) != 1 || in.Replies[0].Request.ID != repReq.ID {
		t.Fatalf("after peek, poll = %+v, err=%v", in, err)
	}
	_ = time.Now()
}

func TestInboxMutuallyExclusiveFlags(t *testing.T) {
	if _, _, err := runSplit(t, inboxCmd(), "--peek", "--held"); err == nil {
		t.Fatal("expected error for --peek --held")
	}
	if _, _, err := runSplit(t, inboxCmd(), "--held", "--wait", "1s"); err == nil {
		t.Fatal("expected error for --held --wait")
	}
}

// inbox --held recovers more than 10 claimed requests (past the 10-item
// X-Tincan-Held header cap) via GET /v1/whoami?claims=1.
func TestInboxHeldRecoversMoreThanTenClaims(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	ctx := context.Background()
	grok, muse := m.Client(t, "grokbot"), m.Client(t, "muse")

	const total = 12
	for i := range total {
		req, err := grok.Send(ctx, "muse", fmt.Sprintf("task %d", i), envelope.KindAsk, "", false)
		if err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		if _, err := muse.Claim(ctx, req.ID); err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
	}

	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	stdout, stderr, err := runSplit(t, inboxCmd(), "--held", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("inbox --held --json: err=%v stderr=%q", err, stderr)
	}
	var doc inboxJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if len(doc.Requests) != total || len(doc.Held) != total {
		t.Fatalf("got %d requests / %d held, want %d", len(doc.Requests), len(doc.Held), total)
	}
	if doc.HeldTruncated {
		t.Fatalf("expected held_truncated=false for %d claims", total)
	}
}

// Against an older relay that omits the "claims" field on /v1/whoami and caps
// X-Tincan-Held at 10 items, inbox --held surfaces held_truncated cleanly.
func TestInboxHeldOlderRelaySignalsTruncation(t *testing.T) {
	now := time.Now().UTC()
	headerItems := make([]envelope.Held, 10)
	for i := range headerItems {
		headerItems[i] = envelope.Held{ID: fmt.Sprintf("r%02d", i), From: "grokbot", ClaimedAt: now}
	}
	headerJSON, err := json.Marshal(headerItems)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(client.HeldHeader, string(headerJSON))
		switch {
		case r.URL.Path == "/v1/whoami":
			// Simulate an older relay that ignores ?claims=1 and omits "claims".
			_, _ = w.Write([]byte(`{"name":"muse","kind":"generic"}`))
		case strings.HasPrefix(r.URL.Path, "/v1/requests/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/requests/")
			_ = json.NewEncoder(w).Encode(client.Result{
				Request: envelope.Request{ID: id, From: "grokbot", To: "muse", Kind: envelope.KindAsk, Body: "body " + id},
				Status:  envelope.StatusClaimed,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	useConfig(t, client.Config{Relay: srv.URL, Agent: "muse"})
	stdout, stderr, err := runSplit(t, inboxCmd(), "--held", "--json")
	if err != nil || stderr != "" {
		t.Fatalf("older relay --held --json: err=%v stderr=%q", err, stderr)
	}
	var doc inboxJSON
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if len(doc.Requests) != 10 || !doc.HeldTruncated {
		t.Fatalf("expected 10 requests with held_truncated=true, got %d truncated=%v", len(doc.Requests), doc.HeldTruncated)
	}

	textOut, _, err := runSplit(t, inboxCmd(), "--held")
	if err != nil {
		t.Fatalf("older relay --held text: %v", err)
	}
	if !strings.Contains(textOut, "showing first 10 claimed requests") {
		t.Fatalf("plain-text --held missing truncation note:\n%s", textOut)
	}
}
