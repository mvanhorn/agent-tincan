package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/gateway"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/t3bridge"
	"github.com/mvanhorn/agent-tincan/internal/wake"
)

func setupWithEventsOpts(t *testing.T, opts gateway.EventHubOptions) (*env, *gateway.EventHub) {
	t.Helper()
	e := setupWith(t, relay.Config{MaxWait: 3 * time.Second})
	opts.QueuedCount = e.m.Server.QueuedCount
	if opts.PollInterval == 0 {
		opts.PollInterval = 20 * time.Millisecond
	}
	hub, err := gateway.NewEventHub(e.m.Store.DB(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hub.Stop)
	e.g.SetEvents(hub)
	e.conn.Events = hub
	e.m.Server.SetConnector(e.conn)
	e.m.Server.SetEvents(relay.MultiEvents{hub})
	return e, hub
}

type sseNotification struct {
	Method string         `json:"method"`
	Params map[string]any `json:"params"`
}

func openSSEStream(t *testing.T, ctx context.Context, url, tok string, rpcID any, params map[string]any) (*http.Response, <-chan sseNotification) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      rpcID,
		"method":  "events/stream",
		"params":  params,
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	if name, _ := params["name"].(string); name != "" {
		req.Header.Set("MCP-Name", name)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body.Close()
		t.Fatalf("events/stream returned HTTP %d (%s)", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	ch := make(chan sseNotification, 32)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		var lines []string
		flush := func() {
			if len(lines) == 0 {
				return
			}
			raw := strings.Join(lines, "\n")
			lines = lines[:0]
			var n sseNotification
			if json.Unmarshal([]byte(raw), &n) == nil && n.Method != "" {
				ch <- n
			}
		}
		for sc.Scan() {
			line := strings.TrimSuffix(sc.Text(), "\r")
			if line == "" {
				flush()
				continue
			}
			if after, ok := strings.CutPrefix(line, "data:"); ok {
				lines = append(lines, strings.TrimSpace(after))
			}
		}
		flush()
	}()
	return resp, ch
}

func waitSSE(t *testing.T, ch <-chan sseNotification, wantMethod string) sseNotification {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case n, ok := <-ch:
			if !ok {
				t.Fatalf("SSE stream closed while waiting for %s", wantMethod)
			}
			if n.Method == wantMethod {
				return n
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE notification %s", wantMethod)
		}
	}
}

func TestServerDiscoverAndCatalogDeliveryModes(t *testing.T) {
	e, _ := setupWithEventsOpts(t, gateway.EventHubOptions{})
	code, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	resp, raw := postMCP(t, e.gw.URL+"/mcp", tok, map[string]string{
		"MCP-Protocol-Version": "2026-07-28",
	}, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "server/discover",
		"params": map[string]any{
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("server/discover status %d: %s", resp.StatusCode, raw)
	}
	msg := decodeMCPResponse(t, resp, raw)
	res, _ := msg["result"].(map[string]any)
	if res["protocolVersion"] != "2026-07-28" {
		t.Fatalf("protocolVersion = %v, want 2026-07-28", res["protocolVersion"])
	}
	if res["resultType"] != "complete" {
		t.Fatalf("resultType = %v, want complete", res["resultType"])
	}
	versions, _ := res["supportedVersions"].([]any)
	if len(versions) == 0 || versions[0] != "2026-07-28" {
		t.Fatalf("supportedVersions = %+v, want 2026-07-28 first", versions)
	}
	meta, _ := res["_meta"].(map[string]any)
	if si, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any); si == nil || si["name"] != "agent-tincan" {
		t.Fatalf("missing _meta serverInfo: %+v", meta)
	}
	caps, _ := res["capabilities"].(map[string]any)
	if _, ok := caps["events"]; !ok {
		t.Fatalf("missing capabilities.events: %+v", caps)
	}
	exts, _ := caps["extensions"].(map[string]any)
	ext, _ := exts["io.modelcontextprotocol/events"].(map[string]any)
	modes, _ := ext["deliveryModes"].([]any)
	if len(modes) != 3 || modes[0] != "webhook" || modes[1] != "stream" || modes[2] != "poll" {
		t.Fatalf("deliveryModes = %+v, want [webhook stream poll]", modes)
	}

	// Verify events/list advertises both SEP-3415 `delivery` and `deliveryModes`.
	resp, raw = postMCP(t, e.gw.URL+"/mcp", tok, map[string]string{
		"MCP-Protocol-Version": "2026-07-28",
	}, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "events/list",
	})
	msg = decodeMCPResponse(t, resp, raw)
	eventsList := msg["result"].(map[string]any)["events"].([]any)
	if len(eventsList) != 3 {
		t.Fatalf("events/list len = %d, want 3", len(eventsList))
	}
	first := eventsList[0].(map[string]any)
	delivery := first["delivery"].([]any)
	if len(delivery) != 3 || delivery[0] != "push" || delivery[1] != "poll" || delivery[2] != "webhook" {
		t.Fatalf("delivery = %+v, want [push poll webhook]", delivery)
	}
	dm := first["deliveryModes"].([]any)
	if len(dm) != 3 || dm[0] != "webhook" || dm[1] != "stream" || dm[2] != "poll" {
		t.Fatalf("deliveryModes = %+v, want [webhook stream poll]", dm)
	}
}

func TestEventsPollPaginationFiltersTruncationIsolationAndMetadataOnly(t *testing.T) {
	e, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MaxEventLogPerAgent: 3,
	})
	codeA, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tokA, _ := e.login(t, codeA)

	codeB, _, err := e.conn.Connect(t.Context(), "opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	tokB, _ := e.login(t, codeB)

	// Send 2 requests to codex (one normal, one urgent) and 1 to opencode, plus a held request to codex.
	secretBody := "TOP-SECRET-ASK-BODY-NEVER-LEAK"
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_1", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: secretBody, Urgent: false, CreatedAt: time.Now(),
	})
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_2", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: secretBody, Urgent: true, CreatedAt: time.Now(),
	})
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_held", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: "HELD-SECRET", Status: envelope.StatusHeld, CreatedAt: time.Now(),
	})
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_other", From: "muse", To: "opencode", Kind: envelope.KindAsk, Body: "OTHER-AGENT-SECRET", CreatedAt: time.Now(),
	})

	// Poll page 1 (maxEvents=1) for codex: sees req_1 only, hasMore=true.
	resp, raw := postMCP(t, e.gw.URL+"/mcp", tokA, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "events/poll",
		"params": map[string]any{"name": "inbox.request", "maxEvents": 1},
	})
	if strings.Contains(string(raw), secretBody) || strings.Contains(string(raw), "HELD-SECRET") || strings.Contains(string(raw), "req_held") || strings.Contains(string(raw), "req_other") {
		t.Fatalf("events/poll leaked body, held request, or other agent event:\n%s", raw)
	}
	msg := decodeMCPResponse(t, resp, raw)
	res := msg["result"].(map[string]any)
	evs := res["events"].([]any)
	if len(evs) != 1 || res["hasMore"] != true || res["truncated"] != false {
		t.Fatalf("page 1 = %+v", res)
	}
	if res["nextCursor"] != res["cursor"] || res["nextCursor"] != "c_1" {
		t.Fatalf("page 1 cursors = cursor:%v nextCursor:%v, want c_1", res["cursor"], res["nextCursor"])
	}
	if int(res["nextPollMs"].(float64)) <= 0 {
		t.Fatalf("nextPollMs missing: %+v", res)
	}

	// Poll page 2 using cursor c_1 with urgent_only=true: sees req_2.
	resp, raw = postMCP(t, e.gw.URL+"/mcp", tokA, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "events/poll",
		"params": map[string]any{
			"name":      "inbox.request",
			"cursor":    res["nextCursor"],
			"arguments": map[string]any{"urgent_only": true},
		},
	})
	msg = decodeMCPResponse(t, resp, raw)
	res = msg["result"].(map[string]any)
	evs = res["events"].([]any)
	if len(evs) != 1 || evs[0].(map[string]any)["data"].(map[string]any)["request_id"] != "req_2" {
		t.Fatalf("page 2 = %+v", res)
	}
	if res["hasMore"] != false || res["nextCursor"] != "c_2" {
		t.Fatalf("page 2 tail = %+v", res)
	}

	// Cross-agent isolation: opencode only sees req_other at its own c_1.
	respB, rawB := postMCP(t, e.gw.URL+"/mcp", tokB, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "events/poll",
		"params": map[string]any{"name": "inbox.request"},
	})
	msgB := decodeMCPResponse(t, respB, rawB)
	resB := msgB["result"].(map[string]any)
	evsB := resB["events"].([]any)
	if len(evsB) != 1 || evsB[0].(map[string]any)["data"].(map[string]any)["request_id"] != "req_other" || resB["nextCursor"] != "c_1" {
		t.Fatalf("opencode poll = %+v", resB)
	}

	// Overflow codex's bounded log (max=3): push 3 more events -> seq 3, 4, 5 (seq 1, 2 evicted).
	for _, id := range []string{"req_3", "req_4", "req_5"} {
		hub.Queued(t.Context(), envelope.Request{
			ID: id, From: "muse", To: "codex", Kind: envelope.KindAsk, Body: "b", CreatedAt: time.Now(),
		})
	}
	// Cursor c_1 aged out (< evicted_seq=2) -> truncated=true!
	resp, raw = postMCP(t, e.gw.URL+"/mcp", tokA, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "events/poll",
		"params": map[string]any{"name": "inbox.request", "cursor": "c_1"},
	})
	res = decodeMCPResponse(t, resp, raw)["result"].(map[string]any)
	if res["truncated"] != true {
		t.Fatalf("expected truncated=true for aged-out cursor c_1: %+v", res)
	}
	if len(res["events"].([]any)) != 3 || res["nextCursor"] != "c_5" {
		t.Fatalf("truncated replay = %+v", res)
	}

	// Boundary check: cursor c_2 equals evicted_seq=2 (saw event 2, next is 3 which is retained) -> truncated=false!
	resp, raw = postMCP(t, e.gw.URL+"/mcp", tokA, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "events/poll",
		"params": map[string]any{"name": "inbox.request", "cursor": "c_2"},
	})
	res = decodeMCPResponse(t, resp, raw)["result"].(map[string]any)
	if res["truncated"] != false {
		t.Fatalf("expected truncated=false at exact evicted boundary c_2: %+v", res)
	}
}

func TestEventsStreamLivePushHeartbeatReplayWakeAndRevocation(t *testing.T) {
	e, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MinHeartbeat: 30 * time.Millisecond,
	})
	waker := wake.New(wake.Config{"codex": {Method: wake.None}}, e.m.Store, wake.Options{})
	t.Cleanup(waker.Stop)
	e.m.Server.SetWakeNamer(relay.WithMCPEventsWake(waker, hub.HasActiveSubscription))

	codeA, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tokA, _ := e.login(t, codeA)

	codeB, _, err := e.conn.Connect(t.Context(), "opencode", false)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = e.login(t, codeB)

	muse := e.m.Client(t, "muse")
	if hub.HasActiveSubscription("codex") {
		t.Fatal("HasActiveSubscription should be false before opening stream")
	}

	// Open live SSE stream for codex.
	streamCtx, cancelStream := context.WithCancel(t.Context())
	resp, ch := openSSEStream(t, streamCtx, e.gw.URL+"/mcp", tokA, 42, map[string]any{
		"name":        "inbox.request",
		"heartbeatMs": 40,
	})
	active := waitSSE(t, ch, "notifications/events/active")
	meta, _ := active.Params["_meta"].(map[string]any)
	if meta["io.modelcontextprotocol/subscriptionId"] != float64(42) {
		t.Fatalf("subscriptionId meta = %+v, want 42", meta)
	}
	if active.Params["truncated"] != false || active.Params["cursor"] != "c_0" {
		t.Fatalf("active params = %+v", active.Params)
	}

	// While stream is open, HasActiveSubscription is true and list_agents reports wake=mcp-events!
	if !hub.HasActiveSubscription("codex") {
		t.Fatal("HasActiveSubscription should be true while events/stream is open")
	}
	agents, err := muse.Agents(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	foundWake := ""
	for _, a := range agents {
		if a.Name == "codex" {
			foundWake = a.Wake
		}
	}
	if foundWake != gateway.WakeMethodMCPEvents {
		t.Fatalf("codex wake in roster = %q, want %q", foundWake, gateway.WakeMethodMCPEvents)
	}

	// Real-time push when muse sends an ask to codex (and ignore opencode's ask!).
	secretBody := "LIVE-SSE-SECRET-BODY"
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_other", From: "muse", To: "opencode", Kind: envelope.KindAsk, Body: "OTHER-SECRET", CreatedAt: time.Now(),
	})
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_live_1", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: secretBody, Urgent: true, CreatedAt: time.Now(),
	})

	ev := waitSSE(t, ch, "notifications/events/event")
	rawEv, _ := json.Marshal(ev)
	if strings.Contains(string(rawEv), secretBody) || strings.Contains(string(rawEv), "req_other") {
		t.Fatalf("SSE event leaked secret or other agent event: %s", rawEv)
	}
	if ev.Params["name"] != "inbox.request" || ev.Params["cursor"] != "c_1" {
		t.Fatalf("unexpected live event: %+v", ev.Params)
	}
	data := ev.Params["data"].(map[string]any)
	if data["request_id"] != "req_live_1" || data["from"] != "muse" || data["urgent"] != true {
		t.Fatalf("unexpected event data: %+v", data)
	}

	// Verify heartbeat arrives with latest cursor c_1.
	hb := waitSSE(t, ch, "notifications/events/heartbeat")
	if hb.Params["cursor"] != "c_1" {
		t.Fatalf("heartbeat cursor = %v, want c_1", hb.Params["cursor"])
	}

	// Disconnect stream and verify HasActiveSubscription returns to false.
	cancelStream()
	resp.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for hub.HasActiveSubscription("codex") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.HasActiveSubscription("codex") {
		t.Fatal("HasActiveSubscription stayed true after stream disconnect")
	}

	// Queue a missed event while disconnected, then reconnect with cursor c_1 to verify replay.
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_missed_2", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: "MISSED-SECRET", CreatedAt: time.Now(),
	})
	streamCtx2, cancelStream2 := context.WithCancel(t.Context())
	defer cancelStream2()
	resp2, ch2 := openSSEStream(t, streamCtx2, e.gw.URL+"/mcp", tokA, "sub-reconnect", map[string]any{
		"name":        "inbox.request",
		"cursor":      "c_1",
		"heartbeatMs": 5000,
	})
	defer resp2.Body.Close()
	active2 := waitSSE(t, ch2, "notifications/events/active")
	if active2.Params["truncated"] != false {
		t.Fatalf("reconnect active truncated = %v, want false", active2.Params["truncated"])
	}
	replayed := waitSSE(t, ch2, "notifications/events/event")
	if replayed.Params["data"].(map[string]any)["request_id"] != "req_missed_2" || replayed.Params["cursor"] != "c_2" {
		t.Fatalf("replayed event = %+v", replayed.Params)
	}

	// Revoke agent while stream is open -> must receive notifications/events/terminated!
	if err := e.conn.Revoke(t.Context(), "codex"); err != nil {
		t.Fatal(err)
	}
	term := waitSSE(t, ch2, "notifications/events/terminated")
	if term.Params["reason"] != "agent_removed" {
		t.Fatalf("terminated reason = %v, want agent_removed", term.Params["reason"])
	}
	errObj, _ := term.Params["error"].(map[string]any)
	if errObj == nil || int(errObj["code"].(float64)) != -32001 {
		t.Fatalf("terminated error = %+v, want code -32001", errObj)
	}
}

func TestEventsStreamAndDiscoverRefuseGuests(t *testing.T) {
	e, _ := setupWithEventsOpts(t, gateway.EventHubOptions{})
	code, _, err := e.conn.ConnectGuest(t.Context(), "guest-bot", identity.GuestTerms{
		Until: time.Now().Add(time.Hour),
		Asks:  []string{"muse"},
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	for _, method := range []string{"server/discover", "events/list", "events/poll", "events/stream"} {
		resp, raw := postMCP(t, e.gw.URL+"/mcp", tok, map[string]string{
			"MCP-Protocol-Version": "2026-07-28",
		}, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  map[string]any{"name": "inbox.request"},
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("guest %s returned HTTP %d (want 403): %s", method, resp.StatusCode, raw)
		}
	}
}

type streamDeadlineRecorder struct {
	*deadlineRecorder
	flushed chan struct{}
	once    sync.Once
}

func (w *streamDeadlineRecorder) Flush() {
	w.ResponseRecorder.Flush()
	w.once.Do(func() { close(w.flushed) })
}

func TestEventsStreamClearsHTTPWriteDeadline(t *testing.T) {
	e, _ := setupWithEventsOpts(t, gateway.EventHubOptions{})
	code, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"events/stream","params":{"name":"inbox.request"}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")

	w := &streamDeadlineRecorder{
		deadlineRecorder: &deadlineRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			write:            time.Now().Add(time.Minute),
		},
		flushed: make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.g.Handler().ServeHTTP(w, req)
	}()

	select {
	case <-w.flushed:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for SSE stream flush")
	}
	cancel()
	<-done

	if !w.write.IsZero() {
		t.Fatalf("events/stream did not clear HTTP write deadline: got %v", w.write)
	}
}

func TestGatewayInteroperatesWithT3BridgeMCPClient(t *testing.T) {
	e, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MinHeartbeat: 50 * time.Millisecond,
	})
	code, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	cli, err := t3bridge.NewMCPClient(e.gw.URL, tok, "test")
	if err != nil {
		t.Fatal(err)
	}
	listed, err := cli.ListEvents(t.Context())
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(listed.Events) != 3 || listed.ServerInfo.Name != "agent-tincan" {
		t.Fatalf("ListEvents = %+v", listed)
	}
	if err := cli.ProbeEventStream(t.Context(), "inbox.request"); err != nil {
		t.Fatalf("ProbeEventStream: %v", err)
	}

	// Stream live event through t3bridge.MCPClient.StreamEvents!
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var mu sync.Mutex
	var gotEv t3bridge.EventOccurrence
	activeCh := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- cli.StreamEvents(ctx, "request.replied", "", nil, 100, t3bridge.StreamHandlers{
			OnActive: func(string, bool, int) {
				select {
				case activeCh <- struct{}{}:
				default:
				}
			},
			OnEvent: func(ev t3bridge.EventOccurrence) {
				mu.Lock()
				gotEv = ev
				mu.Unlock()
				cancel()
			},
		})
	}()
	select {
	case <-activeCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnActive")
	}
	hub.Replied(t.Context(), envelope.Request{
		ID: "req_reply_1", From: "codex", To: "muse", Kind: envelope.KindAsk, Status: envelope.StatusAnswered,
	})
	<-done
	mu.Lock()
	ev := gotEv
	mu.Unlock()
	if ev.EventID == "" || ev.Cursor == "" || !strings.Contains(string(ev.Data), "req_reply_1") {
		t.Fatalf("StreamEvents got %+v", ev)
	}

	// PollEvents via t3bridge.MCPClient also decodes cleanly.
	polled, err := cli.PollEvents(t.Context(), "request.replied", "", nil, 10)
	if err != nil {
		t.Fatalf("PollEvents: %v", err)
	}
	if len(polled.Events) != 1 || polled.Cursor == "" {
		t.Fatalf("PollEvents = %+v", polled)
	}
}

func TestEventsStreamConcurrentPublishesPreserveOrder(t *testing.T) {
	const (
		workers   = 8
		perWorker = 10
		total     = workers * perWorker
	)
	e, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MaxEventLogPerAgent: total + 16,
		StreamBufferSize:    total + 16,
		MinHeartbeat:        5 * time.Second,
	})
	code, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resp, ch := openSSEStream(t, ctx, e.gw.URL+"/mcp", tok, 101, map[string]any{
		"name":        "inbox.request",
		"heartbeatMs": 5000,
	})
	defer resp.Body.Close()
	waitSSE(t, ch, "notifications/events/active")

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := range perWorker {
				hub.Queued(t.Context(), envelope.Request{
					ID:        fmt.Sprintf("req_w%d_%d", w, i),
					From:      "muse",
					To:        "codex",
					Kind:      envelope.KindAsk,
					Body:      "concurrent",
					CreatedAt: time.Now(),
				})
			}
		})
	}
	wg.Wait()

	seenIDs := make(map[string]struct{}, total)
	for seq := 1; seq <= total; seq++ {
		ev := waitSSE(t, ch, "notifications/events/event")
		wantCursor := fmt.Sprintf("c_%d", seq)
		if ev.Params["cursor"] != wantCursor {
			t.Fatalf("event #%d cursor = %v, want %s (out-of-order or skipped wake)", seq, ev.Params["cursor"], wantCursor)
		}
		reqID, _ := ev.Params["data"].(map[string]any)["request_id"].(string)
		if _, dup := seenIDs[reqID]; dup {
			t.Fatalf("duplicate request_id %q at seq %d", reqID, seq)
		}
		seenIDs[reqID] = struct{}{}
	}
	if len(seenIDs) != total {
		t.Fatalf("received %d unique events, want %d", len(seenIDs), total)
	}
}

type blockingSSERecorder struct {
	*httptest.ResponseRecorder
	mu         sync.Mutex
	writes     int
	blockOn    int
	blockedCh  chan struct{}
	releaseCh  chan struct{}
	activeDone chan struct{}
	activeOnce sync.Once
	blockOnce  sync.Once
}

func (b *blockingSSERecorder) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.writes++
	n := b.writes
	b.mu.Unlock()

	if n == b.blockOn {
		b.blockOnce.Do(func() { close(b.blockedCh) })
		<-b.releaseCh
	}
	return b.ResponseRecorder.Write(p)
}

func (b *blockingSSERecorder) Flush() {
	b.ResponseRecorder.Flush()
	if strings.Contains(b.Body.String(), "notifications/events/active") {
		b.activeOnce.Do(func() { close(b.activeDone) })
	}
}

func TestEventsStreamSlowConsumerOverflowTerminatesOnTruncation(t *testing.T) {
	e, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MaxEventLogPerAgent: 3,
		StreamBufferSize:    2,
		MinHeartbeat:        5 * time.Second,
	})
	code, _, err := e.conn.Connect(t.Context(), "codex", false)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login(t, code)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":77,"method":"events/stream","params":{"name":"inbox.request","heartbeatMs":5000}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")

	// Write #1 is notifications/events/active; block on Write #2 (event #1)
	// while overflowing both the stream channel (size 2) and retained log (max 3).
	rec := &blockingSSERecorder{
		ResponseRecorder: httptest.NewRecorder(),
		blockOn:          2,
		blockedCh:        make(chan struct{}),
		releaseCh:        make(chan struct{}),
		activeDone:       make(chan struct{}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.g.Handler().ServeHTTP(rec, req)
	}()

	select {
	case <-rec.activeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for notifications/events/active")
	}

	// Event 1 enters Write #2 and blocks before lastSentSeq advances or finishes.
	hub.Queued(t.Context(), envelope.Request{
		ID: "req_1", From: "muse", To: "codex", Kind: envelope.KindAsk, Body: "b", CreatedAt: time.Now(),
	})
	select {
	case <-rec.blockedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow consumer write to block")
	}

	// Publish 6 more events (2..7): fills stream.ch (2,3), sets dropped on 4..7,
	// and evicts 1..4 from gw_event_log (retained: 5,6,7; evicted_seq=4).
	for i := 2; i <= 7; i++ {
		hub.Queued(t.Context(), envelope.Request{
			ID: fmt.Sprintf("req_%d", i), From: "muse", To: "codex", Kind: envelope.KindAsk, Body: "b", CreatedAt: time.Now(),
		})
	}
	close(rec.releaseCh)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for truncated stream to terminate")
	}

	// Parse emitted SSE notifications and verify stream terminated with cursor_truncated
	// without advancing past the lost gap (events 5..7 must NOT be silently emitted).
	var notifs []sseNotification
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "data:"); ok {
			var n sseNotification
			if json.Unmarshal([]byte(strings.TrimSpace(after)), &n) == nil && n.Method != "" {
				notifs = append(notifs, n)
			}
		}
	}
	var gotTerm *sseNotification
	for i := range notifs {
		n := notifs[i]
		if n.Method == "notifications/events/event" {
			reqID, _ := n.Params["data"].(map[string]any)["request_id"].(string)
			if reqID != "req_1" {
				t.Fatalf("stream emitted %s past lost gap instead of terminating: %+v", reqID, notifs)
			}
		}
		if n.Method == "notifications/events/terminated" {
			gotTerm = &notifs[i]
		}
	}
	if gotTerm == nil {
		t.Fatalf("expected notifications/events/terminated on catchup truncation, got: %+v", notifs)
	}
	if gotTerm.Params["reason"] != "cursor_truncated" {
		t.Fatalf("terminated reason = %v, want cursor_truncated", gotTerm.Params["reason"])
	}
	errData, _ := gotTerm.Params["error"].(map[string]any)["data"].(map[string]any)
	if errData["truncated"] != true || errData["cursor"] != "c_1" {
		t.Fatalf("terminated error data = %+v, want truncated=true cursor=c_1", errData)
	}

	// Reconnecting/polling from c_1 reports truncated=true so the client reconciles.
	resp, raw := postMCP(t, e.gw.URL+"/mcp", tok, map[string]string{"MCP-Protocol-Version": "2026-07-28"}, map[string]any{
		"jsonrpc": "2.0", "id": 78, "method": "events/poll",
		"params": map[string]any{"name": "inbox.request", "cursor": "c_1"},
	})
	pollRes := decodeMCPResponse(t, resp, raw)["result"].(map[string]any)
	if pollRes["truncated"] != true {
		t.Fatalf("reconnect poll from c_1 should report truncated=true: %+v", pollRes)
	}
}

func TestReadEventsSnapshotConsistencyUnderConcurrentAppends(t *testing.T) {
	_, hub := setupWithEventsOpts(t, gateway.EventHubOptions{
		MaxEventLogPerAgent: 8,
	})

	var stop atomic.Bool
	var writerWG sync.WaitGroup
	writerWG.Go(func() {
		for i := 1; i <= 150 && !stop.Load(); i++ {
			hub.Queued(t.Context(), envelope.Request{
				ID:        fmt.Sprintf("req_snap_%d", i),
				From:      "muse",
				To:        "codex",
				Kind:      envelope.KindAsk,
				Body:      "snapshot",
				CreatedAt: time.Now(),
			})
		}
	})

	cursor := ""
	for i := range 200 {
		page, err := hub.PollEvents(t.Context(), "codex", "inbox.request", map[string]any{}, cursor, 0, 5)
		if err != nil {
			stop.Store(true)
			writerWG.Wait()
			t.Fatalf("PollEvents iter %d: %v", i, err)
		}
		nextSeq, err := mcpserver.ParseEventCursor(page.NextCursor)
		if err != nil {
			stop.Store(true)
			writerWG.Wait()
			t.Fatalf("invalid nextCursor %q: %v", page.NextCursor, err)
		}
		var prevSeq int64
		for _, ev := range page.Events {
			if ev.Seq <= prevSeq {
				stop.Store(true)
				writerWG.Wait()
				t.Fatalf("non-monotonic event seq %d after %d", ev.Seq, prevSeq)
			}
			if ev.Seq > page.MaxSeq || ev.Seq > nextSeq {
				stop.Store(true)
				writerWG.Wait()
				t.Fatalf("poll cursor fell behind returned event: ev.Seq=%d maxSeq=%d nextCursor=%s", ev.Seq, page.MaxSeq, page.NextCursor)
			}
			prevSeq = ev.Seq
		}
		if cursor != "" && !page.Truncated {
			reqSeq, _ := mcpserver.ParseEventCursor(cursor)
			if len(page.Events) > 0 && page.Events[0].Seq != reqSeq+1 {
				stop.Store(true)
				writerWG.Wait()
				t.Fatalf("unreported gap: cursor=%s first returned seq=%d (truncated=false)", cursor, page.Events[0].Seq)
			}
			if !page.HasMore && page.MaxSeq > reqSeq && len(page.Events) != int(page.MaxSeq-reqSeq) {
				stop.Store(true)
				writerWG.Wait()
				t.Fatalf("unreported eviction: cursor=%s maxSeq=%d got %d events (truncated=false)", cursor, page.MaxSeq, len(page.Events))
			}
		}
		cursor = page.NextCursor
	}
	stop.Store(true)
	writerWG.Wait()
}
