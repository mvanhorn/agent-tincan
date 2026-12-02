package mcpserver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

type rawStdioClient struct {
	conn mcp.Connection

	mu      sync.Mutex
	resps   map[int64]chan *jsonrpc.Response
	notifs  chan *jsonrpc.Request
	closed  chan struct{}
	nextID  int64
	readErr error
}

func startRawStdioClient(t *testing.T, tr mcp.Transport) *rawStdioClient {
	t.Helper()
	conn, err := tr.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c := &rawStdioClient{
		conn:   conn,
		resps:  map[int64]chan *jsonrpc.Response{},
		notifs: make(chan *jsonrpc.Request, 64),
		closed: make(chan struct{}),
	}
	go func() {
		defer close(c.closed)
		for {
			msg, err := conn.Read(context.Background())
			if err != nil {
				c.mu.Lock()
				c.readErr = err
				c.mu.Unlock()
				return
			}
			switch m := msg.(type) {
			case *jsonrpc.Response:
				if id, ok := m.ID.Raw().(int64); ok {
					c.mu.Lock()
					ch := c.resps[id]
					delete(c.resps, id)
					c.mu.Unlock()
					if ch != nil {
						ch <- m
					}
				}
			case *jsonrpc.Request:
				c.notifs <- m
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

func (c *rawStdioClient) call(t *testing.T, method string, params any) *jsonrpc.Response {
	t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan *jsonrpc.Response, 1)
	c.resps[id] = ch
	c.mu.Unlock()

	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	rpcID, err := jsonrpc.MakeID(float64(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.conn.Write(t.Context(), &jsonrpc.Request{
		ID:     rpcID,
		Method: method,
		Params: raw,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case resp := <-ch:
		return resp
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for response to %s", method)
		return nil
	}
}

func (c *rawStdioClient) sendStream(t *testing.T, params any) int64 {
	t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	rpcID, err := jsonrpc.MakeID(float64(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.conn.Write(t.Context(), &jsonrpc.Request{
		ID:     rpcID,
		Method: "events/stream",
		Params: b,
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func (c *rawStdioClient) notify(t *testing.T, method string, params any) {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.conn.Write(t.Context(), &jsonrpc.Request{
		Method: method,
		Params: b,
	}); err != nil {
		t.Fatal(err)
	}
}

func (c *rawStdioClient) waitNotif(t *testing.T, wantMethod string) map[string]any {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		select {
		case n := <-c.notifs:
			if n.Method != wantMethod {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal(n.Params, &m); err != nil {
				t.Fatalf("decode %s params: %v", n.Method, err)
			}
			return m
		case <-deadline:
			t.Fatalf("timed out waiting for notification %s", wantMethod)
		}
	}
}

func TestStdioEventsDiscoverListStreamPollAndConcurrentTools(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	codex := m.Client(t, "instinct")
	muse := m.Client(t, "muse")

	srvT, cliT := mcp.NewInMemoryTransports()
	evT := mcpserver.NewEventsTransport(srvT, codex, mcpserver.EventsTransportOptions{
		Version:       "0.36.0-test",
		PollHold:      150 * time.Millisecond,
		RecheckDelay:  50 * time.Millisecond,
		MinHeartbeat:  30 * time.Millisecond,
		MaxLogSize:    3,
		PingResponder: codex,
	})
	srv := mcpserver.New(codex, "0.36.0-test")
	ss, err := srv.Connect(t.Context(), evT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	cli := startRawStdioClient(t, cliT)

	// 1. server/discover (even with empty params) negotiates 2026-07-28 and advertises stream+poll.
	discResp := cli.call(t, "server/discover", map[string]any{})
	if discResp.Error != nil {
		t.Fatalf("server/discover error: %v", discResp.Error)
	}
	var disc map[string]any
	if err := json.Unmarshal(discResp.Result, &disc); err != nil {
		t.Fatal(err)
	}
	if disc["protocolVersion"] != "2026-07-28" {
		t.Fatalf("protocolVersion = %v, want 2026-07-28", disc["protocolVersion"])
	}
	caps := disc["capabilities"].(map[string]any)
	if _, ok := caps["events"]; !ok {
		t.Fatalf("missing capabilities.events: %+v", caps)
	}
	ext := caps["extensions"].(map[string]any)["io.modelcontextprotocol/events"].(map[string]any)
	modes := ext["deliveryModes"].([]any)
	if len(modes) != 2 || modes[0] != "stream" || modes[1] != "poll" {
		t.Fatalf("stdio deliveryModes = %+v, want [stream poll]", modes)
	}

	// 2. events/list returns 3 events with delivery=[push,poll] and deliveryModes=[stream,poll].
	listResp := cli.call(t, "events/list", map[string]any{})
	if listResp.Error != nil {
		t.Fatalf("events/list error: %v", listResp.Error)
	}
	var listRes map[string]any
	if err := json.Unmarshal(listResp.Result, &listRes); err != nil {
		t.Fatal(err)
	}
	evs := listRes["events"].([]any)
	if len(evs) != 3 {
		t.Fatalf("events/list len = %d, want 3", len(evs))
	}
	first := evs[0].(map[string]any)
	deliv := first["delivery"].([]any)
	if len(deliv) != 2 || deliv[0] != "push" || deliv[1] != "poll" {
		t.Fatalf("stdio delivery = %+v, want [push poll]", deliv)
	}

	// 3. Open events/stream for all events on stdio!
	subID := cli.sendStream(t, map[string]any{
		"name":        "inbox.request",
		"heartbeatMs": 40,
	})
	active := cli.waitNotif(t, "notifications/events/active")
	if active["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"] != float64(subID) {
		t.Fatalf("active subscriptionId mismatch: %+v (want %d)", active, subID)
	}

	// 4. Muse sends a secret ask to codex -> codex receives metadata-only inbox.request push!
	secretAsk := "STDIO-TOP-SECRET-ASK-BODY"
	sentReq, err := muse.Send(t.Context(), "instinct", secretAsk, envelope.KindAsk, "", true)
	if err != nil {
		t.Fatal(err)
	}
	ev := cli.waitNotif(t, "notifications/events/event")
	rawEv, _ := json.Marshal(ev)
	if strings.Contains(string(rawEv), secretAsk) {
		t.Fatalf("stdio event leaked request body: %s", rawEv)
	}
	if ev["name"] != "inbox.request" {
		t.Fatalf("event name = %v, want inbox.request", ev["name"])
	}
	data := ev["data"].(map[string]any)
	if data["request_id"] != sentReq.ID || data["from"] != "muse" || data["urgent"] != true {
		t.Fatalf("unexpected stdio event data: %+v", data)
	}

	// 5. Heartbeat arrives while stream is open.
	hb := cli.waitNotif(t, "notifications/events/heartbeat")
	if hb["cursor"] != ev["cursor"] {
		t.Fatalf("heartbeat cursor = %v, want %v", hb["cursor"], ev["cursor"])
	}

	// 6. Tools work concurrently on the SAME stdio connection while events/stream is active!
	toolResp := cli.call(t, "tools/call", map[string]any{
		"name":      "list_agents",
		"arguments": map[string]any{},
		"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		},
	})
	if toolResp.Error != nil {
		t.Fatalf("concurrent tools/call error: %v", toolResp.Error)
	}
	if !strings.Contains(string(toolResp.Result), "muse") {
		t.Fatalf("concurrent list_agents missing muse: %s", toolResp.Result)
	}

	// 7. Cancel the stream cleanly via notifications/cancelled.
	cli.notify(t, "notifications/cancelled", map[string]any{"requestId": subID})

	// 8. Verify events/poll sees reply events (metadata-only!) and truncation when ring overflows.
	askFromCodex, err := codex.Send(t.Context(), "muse", "hello muse", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := muse.Claim(t.Context(), askFromCodex.ID); err != nil {
		t.Fatal(err)
	}
	secretReply := "STDIO-TOP-SECRET-REPLY-BODY"
	if _, err := muse.Reply(t.Context(), askFromCodex.ID, secretReply, envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	pollResp := cli.call(t, "events/poll", map[string]any{
		"name": "request.replied",
	})
	if pollResp.Error != nil {
		t.Fatalf("events/poll error: %v", pollResp.Error)
	}
	if strings.Contains(string(pollResp.Result), secretReply) {
		t.Fatalf("events/poll leaked reply body: %s", pollResp.Result)
	}
	var pollRes map[string]any
	if err := json.Unmarshal(pollResp.Result, &pollRes); err != nil {
		t.Fatal(err)
	}
	polledEvs := pollRes["events"].([]any)
	if len(polledEvs) != 1 || polledEvs[0].(map[string]any)["data"].(map[string]any)["request_id"] != askFromCodex.ID {
		t.Fatalf("events/poll request.replied = %+v", pollRes)
	}

	// Overflow the ring (maxLogSize=3) with 3 more asks -> cursor c_1 becomes truncated=true!
	for range 3 {
		if _, err := muse.Send(t.Context(), "instinct", "more", envelope.KindAsk, "", false); err != nil {
			t.Fatal(err)
		}
	}
	truncResp := cli.call(t, "events/poll", map[string]any{
		"name":   "inbox.request",
		"cursor": "c_1",
	})
	var truncRes map[string]any
	if err := json.Unmarshal(truncResp.Result, &truncRes); err != nil {
		t.Fatal(err)
	}
	if truncRes["truncated"] != true {
		t.Fatalf("expected truncated=true after ring overflow, got %+v", truncRes)
	}
}

func TestStdioEventsLegacyInitializeDoesNotAdvertiseEvents(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	codex := m.Client(t, "instinct")

	srvT, cliT := mcp.NewInMemoryTransports()
	evT := mcpserver.NewEventsTransport(srvT, codex, mcpserver.EventsTransportOptions{
		Version: "0.36.0-test",
	})
	srv := mcpserver.New(codex, "0.36.0-test")
	ss, err := srv.Connect(t.Context(), evT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	cli := startRawStdioClient(t, cliT)
	initResp := cli.call(t, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "legacy-client", "version": "1.0"},
	})
	if initResp.Error != nil {
		t.Fatalf("legacy initialize error: %v", initResp.Error)
	}
	var res map[string]any
	if err := json.Unmarshal(initResp.Result, &res); err != nil {
		t.Fatal(err)
	}
	if res["protocolVersion"] == "2026-07-28" {
		t.Fatalf("legacy initialize unexpectedly negotiated 2026-07-28: %+v", res)
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["events"]; ok {
		t.Fatalf("legacy initialize advertised capabilities.events: %+v", caps)
	}
	if exts, _ := caps["extensions"].(map[string]any); exts != nil {
		if _, ok := exts["io.modelcontextprotocol/events"]; ok {
			t.Fatalf("legacy initialize advertised SEP-3415 extension: %+v", caps)
		}
	}
}

type immediatePeeker struct {
	mu      sync.Mutex
	waiting client.Waiting
	onPeek  func(w client.Waiting)
}

func (p *immediatePeeker) Peek(ctx context.Context, _ time.Duration) (client.Waiting, error) {
	p.mu.Lock()
	w := p.waiting
	fn := p.onPeek
	p.mu.Unlock()
	if fn != nil {
		fn(w)
	}
	if w.Total == 0 {
		select {
		case <-ctx.Done():
			return client.Waiting{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return w, nil
}

func (p *immediatePeeker) set(w client.Waiting, onPeek func(client.Waiting)) {
	p.mu.Lock()
	p.waiting = w
	p.onPeek = onPeek
	p.mu.Unlock()
}

func TestStdioEventsStreamDeliversPreExistingWaitingWork(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	codex := m.Client(t, "instinct")

	// Run multiple iterations with a zero-delay peeker to catch any startup race
	// between stream registration, startPolling(), and runStream().
	for iter := range 15 {
		peeker := &immediatePeeker{
			waiting: client.Waiting{
				Total:  1,
				Queued: 1,
				Pending: []envelope.Pending{{
					ID:     fmt.Sprintf("req_pre_%d", iter),
					From:   "muse",
					Kind:   envelope.KindAsk,
					Urgent: true,
					Rev:    1,
				}},
			},
		}
		srvT, cliT := mcp.NewInMemoryTransports()
		evT := mcpserver.NewEventsTransport(srvT, peeker, mcpserver.EventsTransportOptions{
			Version:      "0.36.0-test",
			PollHold:     50 * time.Millisecond,
			RecheckDelay: 50 * time.Millisecond,
			MinHeartbeat: 5 * time.Second,
		})
		srv := mcpserver.New(codex, "0.36.0-test")
		ss, err := srv.Connect(t.Context(), evT, nil)
		if err != nil {
			t.Fatal(err)
		}
		cli := startRawStdioClient(t, cliT)
		cli.sendStream(t, map[string]any{
			"name":        "inbox.request",
			"heartbeatMs": 5000,
		})
		active := cli.waitNotif(t, "notifications/events/active")
		if active["cursor"] != "c_0" {
			ss.Close()
			t.Fatalf("iter %d: active cursor = %v, want c_0 (first peek raced ahead of startHead)", iter, active["cursor"])
		}
		ev := cli.waitNotif(t, "notifications/events/event")
		if gotID := ev["data"].(map[string]any)["request_id"]; gotID != fmt.Sprintf("req_pre_%d", iter) {
			ss.Close()
			t.Fatalf("iter %d: got request_id %v, want req_pre_%d", iter, gotID, iter)
		}
		ss.Close()
	}
}

type blockingWriteTransport struct {
	mcp.Transport
	blockOnMethod string
	blockedCh     chan struct{}
	releaseCh     chan struct{}
	blockOnce     sync.Once
}

func (b *blockingWriteTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := b.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &blockingWriteConn{Connection: c, parent: b}, nil
}

type blockingWriteConn struct {
	mcp.Connection
	parent *blockingWriteTransport
}

func (c *blockingWriteConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == c.parent.blockOnMethod {
		c.parent.blockOnce.Do(func() {
			close(c.parent.blockedCh)
			<-c.parent.releaseCh
		})
	}
	return c.Connection.Write(ctx, msg)
}

func TestStdioEventsStreamOverflowTerminatesOnTruncation(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	codex := m.Client(t, "instinct")

	peeker := &immediatePeeker{
		waiting: client.Waiting{
			Total:  1,
			Queued: 1,
			Pending: []envelope.Pending{{
				ID:   "req_1",
				From: "muse",
				Kind: envelope.KindAsk,
				Rev:  1,
			}},
		},
	}

	srvT, cliT := mcp.NewInMemoryTransports()
	blocker := &blockingWriteTransport{
		Transport:     srvT,
		blockOnMethod: "notifications/events/event",
		blockedCh:     make(chan struct{}),
		releaseCh:     make(chan struct{}),
	}
	evT := mcpserver.NewEventsTransport(blocker, peeker, mcpserver.EventsTransportOptions{
		Version:          "0.36.0-test",
		PollHold:         20 * time.Millisecond,
		RecheckDelay:     10 * time.Millisecond,
		MinHeartbeat:     5 * time.Second,
		MaxLogSize:       3,
		StreamBufferSize: 2,
	})
	srv := mcpserver.New(codex, "0.36.0-test")
	ss, err := srv.Connect(t.Context(), evT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()

	cli := startRawStdioClient(t, cliT)
	cli.sendStream(t, map[string]any{
		"name":        "inbox.request",
		"heartbeatMs": 5000,
	})
	cli.waitNotif(t, "notifications/events/active")

	// Wait until the first event write is blocked inside runStream.
	select {
	case <-blocker.blockedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first event write to block")
	}

	// Publish 6 more items (req_2..req_7) in one peek snapshot: fills stream.ch
	// (size 2), sets dropped, and evicts req_1..req_4 from the 3-entry ring.
	items := make([]envelope.Pending, 0, 7)
	for i := 1; i <= 7; i++ {
		items = append(items, envelope.Pending{
			ID:   fmt.Sprintf("req_%d", i),
			From: "muse",
			Kind: envelope.KindAsk,
			Rev:  1,
		})
	}
	// The 2nd Peek call observing the 7-item snapshot guarantees the 1st call's
	// c.ring.ingest(w) has already completed (and evicted req_1..req_4).
	ingested := make(chan struct{})
	var seenBurst int
	var burstMu sync.Mutex
	peeker.set(client.Waiting{Total: len(items), Queued: len(items), Pending: items}, func(w client.Waiting) {
		if len(w.Pending) == 7 {
			burstMu.Lock()
			seenBurst++
			if seenBurst == 2 {
				close(ingested)
			}
			burstMu.Unlock()
		}
	})

	select {
	case <-ingested:
	case <-time.After(2 * time.Second):
		close(blocker.releaseCh)
		t.Fatal("timed out waiting for peeker to ingest burst")
	}
	close(blocker.releaseCh)

	// Consume req_1, then verify the stream terminates with cursor_truncated
	// rather than silently advancing past lost events.
	ev1 := cli.waitNotif(t, "notifications/events/event")
	if ev1["data"].(map[string]any)["request_id"] != "req_1" {
		t.Fatalf("first event = %+v, want req_1", ev1)
	}
	term := cli.waitNotif(t, "notifications/events/terminated")
	if term["reason"] != "cursor_truncated" {
		t.Fatalf("terminated reason = %v, want cursor_truncated", term["reason"])
	}
	errData := term["error"].(map[string]any)["data"].(map[string]any)
	if errData["truncated"] != true || errData["cursor"] != "c_1" {
		t.Fatalf("terminated error data = %+v, want truncated=true cursor=c_1", errData)
	}
}
