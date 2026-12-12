package t3bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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

type fakeT3Server struct {
	t   *testing.T
	srv *httptest.Server

	mu             sync.Mutex
	projects       []T3Project
	capabilities   CapabilitiesResult
	threads        map[string]ThreadReadResult
	pendingIDs     map[string][]string
	pendingDetails map[string]PendingQuestion
	launchCalls    []map[string]any
	sendCalls      []map[string]any
	respondCalls   []map[string]any
	configureCalls []map[string]any
	listCalls      []map[string]any
	interruptCalls []map[string]any
	forkCalls      []map[string]any
	organizeCalls  []map[string]any
	threadConfigs  map[string]ThreadConfigResult
	failConfigure  bool
	sendErrText    map[string]string // threadId -> t3_thread_send error text
	refreshHits    int
	readCalls      []string
	streamChans    map[string][]chan EventOccurrence
	nextThreadSeq  int
}

func newFakeT3Server(t *testing.T) *fakeT3Server {
	t.Helper()
	f := &fakeT3Server{
		t:        t,
		projects: []T3Project{{ID: "proj-1", Title: "Agent Tincan", WorkspaceRoot: "/Users/test/agent-tincan"}},
		capabilities: CapabilitiesResult{
			RuntimeMode: "full-access",
			Providers: []CapabilityProvider{
				{
					ProviderInstanceID: "claude-gmail",
					DriverKind:         "claudeAgent",
					CanRunChildTask:    true,
					Models: []CapabilityModel{{
						ID:      "claude-opus-5-5",
						Options: []CapabilityOption{{ID: "effort", Values: []any{"low", "medium", "high", "max"}}},
					}},
				},
				{
					ProviderInstanceID: "claudeAgent",
					DriverKind:         "claudeAgent",
					CanRunChildTask:    true,
					Models: []CapabilityModel{{
						ID:      "claude-sonnet-5-5",
						Options: []CapabilityOption{{ID: "effort", Values: []any{"low", "medium", "high"}}},
					}},
				},
				{
					ProviderInstanceID: "codex",
					DriverKind:         "codex",
					CanRunChildTask:    true,
					Models: []CapabilityModel{{
						ID:      "gpt-6.2-sol",
						Options: []CapabilityOption{{ID: "reasoningEffort", Values: []any{"low", "medium", "high", "xhigh"}}},
					}},
				},
				{
					ProviderInstanceID: "antigravity",
					DriverKind:         "antigravity",
					CanRunChildTask:    true,
					Models: []CapabilityModel{{
						ID:      "gemini-4-neon",
						Options: []CapabilityOption{{ID: "thought_level", Values: []any{"low", "medium", "high"}}},
					}},
				},
			},
		},
		threads:        map[string]ThreadReadResult{},
		threadConfigs:  map[string]ThreadConfigResult{},
		pendingIDs:     map[string][]string{},
		pendingDetails: map[string]PendingQuestion{},
		streamChans:    map[string][]chan EventOccurrence{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeT3Server) emit(eventName string, ev EventOccurrence) {
	f.mu.Lock()
	chans := append([]chan EventOccurrence(nil), f.streamChans[eventName]...)
	f.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (f *fakeT3Server) waitStreamReady(eventName string) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		n := len(f.streamChans[eventName])
		f.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.t.Fatalf("timed out waiting for stream %s", eventName)
}

func (f *fakeT3Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/oauth/token" {
		f.mu.Lock()
		f.refreshHits++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-rotated-tok",
			"refresh_token": "fresh-refresh-tok",
			"expires_in":    2592000,
		})
		return
	}
	var req struct {
		ID     int64          `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	switch req.Method {
	case "events/stream":
		name, _ := req.Params["name"].(string)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		ch := make(chan EventOccurrence, 16)
		f.mu.Lock()
		f.streamChans[name] = append(f.streamChans[name], ch)
		f.mu.Unlock()
		fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/events/active\",\"params\":{\"cursor\":\"c0\",\"truncated\":false,\"heartbeatMs\":5000}}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				b, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"method":  "notifications/events/event",
					"params":  ev,
				})
				fmt.Fprintf(w, "data: %s\n\n", b)
				if flusher != nil {
					flusher.Flush()
				}
			}
		}
	case "events/poll":
		writeRPC(w, req.ID, map[string]any{"events": []any{}, "cursor": "c0", "truncated": false, "hasMore": false})
	case "tools/call":
		tool, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		f.handleTool(w, req.ID, tool, args)
	default:
		http.Error(w, "unknown method", 404)
	}
}

func (f *fakeT3Server) handleTool(w http.ResponseWriter, id int64, tool string, args map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch tool {
	case "orchestrator_capabilities":
		writeTool(w, id, f.capabilities)
	case "t3_project_list":
		writeTool(w, id, ProjectListResult{Projects: f.projects})
	case "t3_thread_launch":
		f.launchCalls = append(f.launchCalls, args)
		f.nextThreadSeq++
		tid := fmt.Sprintf("thr-%d", f.nextThreadSeq)
		link := "https://app.t3.codes/threads/env-1/" + tid
		title, _ := args["title"].(string)
		f.threads[tid] = ThreadReadResult{
			Thread: ThreadSummary{ThreadID: tid, Title: title, Link: link, Status: "running", ActiveRunID: "run-1"},
		}
		writeTool(w, id, LaunchThreadResult{ThreadID: tid, Link: link, Title: title})
	case "t3_thread_send":
		f.sendCalls = append(f.sendCalls, args)
		tid, _ := args["threadId"].(string)
		if tid == "deleted-thr" {
			writeRPC(w, id, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": "thread not found"}},
			})
			return
		}
		if text := f.sendErrText[tid]; text != "" {
			writeRPC(w, id, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": text}},
			})
			return
		}
		writeTool(w, id, map[string]any{"ok": true})
	case "t3_thread_read":
		tid, _ := args["threadId"].(string)
		f.readCalls = append(f.readCalls, tid)
		tr, ok := f.threads[tid]
		if !ok {
			writeRPC(w, id, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": "thread not found"}},
			})
			return
		}
		writeTool(w, id, tr)
	case "t3_pending_request":
		action, _ := args["action"].(string)
		tid, _ := args["threadId"].(string)
		switch action {
		case "list":
			writeTool(w, id, PendingRequestList{RequestIDs: f.pendingIDs[tid]})
		case "read":
			rid, _ := args["requestId"].(string)
			pq := f.pendingDetails[rid]
			pq.RequestID = rid
			writeTool(w, id, pq)
		case "respond":
			f.respondCalls = append(f.respondCalls, args)
			writeTool(w, id, map[string]any{"ok": true})
		}
	case "t3_thread_configure":
		f.configureCalls = append(f.configureCalls, args)
		tid, _ := args["threadId"].(string)
		if _, hasMS := args["modelSelection"]; hasMS && f.failConfigure {
			writeRPC(w, id, map[string]any{
				"isError": true,
				"content": []map[string]any{{"type": "text", "text": "model unavailable"}},
			})
			return
		}
		if cfg, ok := f.threadConfigs[tid]; ok && args["modelSelection"] == nil {
			writeTool(w, id, cfg)
			return
		}
		writeTool(w, id, map[string]any{"ok": true})
	case "t3_thread_list":
		f.listCalls = append(f.listCalls, args)
		var list []ThreadListItem
		for _, tr := range f.threads {
			list = append(list, ThreadListItem{
				ID:     tr.Thread.ThreadID,
				Title:  tr.Thread.Title,
				Status: tr.Thread.Status,
				Link:   tr.Thread.Link,
			})
		}
		writeTool(w, id, map[string]any{"threads": list})
	case "t3_thread_search":
		q, _ := args["query"].(string)
		var list []ThreadListItem
		for _, tr := range f.threads {
			if strings.Contains(strings.ToLower(tr.Thread.Title), strings.ToLower(q)) {
				list = append(list, ThreadListItem{
					ID:     tr.Thread.ThreadID,
					Title:  tr.Thread.Title,
					Status: tr.Thread.Status,
					Link:   tr.Thread.Link,
				})
			}
		}
		writeTool(w, id, map[string]any{"threads": list})
	case "t3_thread_interrupt":
		f.interruptCalls = append(f.interruptCalls, args)
		writeTool(w, id, map[string]any{"ok": true})
	case "t3_thread_transfer":
		f.forkCalls = append(f.forkCalls, args)
		f.nextThreadSeq++
		tid := fmt.Sprintf("thr-fork-%d", f.nextThreadSeq)
		link := "https://app.t3.codes/threads/env-1/" + tid
		f.threads[tid] = ThreadReadResult{
			Thread: ThreadSummary{ThreadID: tid, Title: "Forked thread", Link: link, Status: "idle"},
		}
		writeTool(w, id, LaunchThreadResult{ThreadID: tid, Link: link, Title: "Forked thread"})
	case "t3_thread_organize":
		f.organizeCalls = append(f.organizeCalls, args)
		writeTool(w, id, map[string]any{"ok": true})
	default:
		http.Error(w, "unknown tool "+tool, 404)
	}
}

func writeRPC(w http.ResponseWriter, id int64, res any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
}

func writeTool(w http.ResponseWriter, id int64, sc any) {
	writeRPC(w, id, map[string]any{"structuredContent": sc, "isError": false})
}

func TestBridgeConsumesRelayAgentWatchNoticesWithoutLaunching(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	fake := newFakeT3Server(t)
	mcpCli, err := NewMCPClient(fake.srv.URL, "tok", "0.36.0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:  t3Relay,
		T3:     mcpCli,
		State:  NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes: NewRouteStore(filepath.Join(dir, "t3-routes.json")),
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, from, body string
		wantLaunch       bool
	}{
		{"idle", client.RelaySender, "test-agent is idle now. No reply needed.", false},
		{"offline", client.RelaySender, "test-agent is not busy now (offline). No reply needed.", false},
		{"teammate notify", "grokbot", "test-agent is idle now. No reply needed.", true},
		{"other relay notice", client.RelaySender, "About your request: test-agent is idle now. No reply needed.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := mesh.Store.Enqueue(t.Context(), envelope.Request{
				From: tc.from, To: "t3", Kind: envelope.KindNotify, Hop: 1,
				Chain: []string{tc.from}, Body: tc.body,
			}, time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			before := len(fake.launchCalls)
			fake.mu.Unlock()
			br.handleInboundRequest(t.Context(), req)
			fake.mu.Lock()
			launched := len(fake.launchCalls) > before
			fake.mu.Unlock()
			if launched != tc.wantLaunch {
				t.Fatalf("launched = %v, want %v", launched, tc.wantLaunch)
			}
			if !tc.wantLaunch {
				_, status, err := mesh.Store.Request(t.Context(), req.ID)
				if err != nil || status != envelope.StatusAnswered {
					t.Fatalf("watch notice status = %s, err = %v; want answered", status, err)
				}
			}
		})
	}
}

func TestBridgeInboundLaunchQuestionPermissionAndSettle(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	mcpCli, err := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- br.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	for _, ev := range WatchedMilestoneEvents {
		fake.waitStreamReady(ev)
	}

	// AE1: Grok Bot asks t3 with project directive.
	sent, err := grok.Send(ctx, "t3", "project: agent-tincan\nSummarize the last 3 commits", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatalf("grok.Send: %v", err)
	}

	// Wait for launch call.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.launchCalls)
		fake.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	fake.mu.Lock()
	if len(fake.launchCalls) != 1 || fake.launchCalls[0]["projectId"] != "proj-1" {
		t.Fatalf("unexpected launch calls: %+v", fake.launchCalls)
	}
	// AE2a: Emit an UNLISTED permission prompt -> must NOT call respond or needs_input.
	fake.pendingIDs["thr-1"] = nil
	fake.mu.Unlock()

	fake.emit("thread.needs_input", EventOccurrence{
		EventID: "evt_perm_1",
		Cursor:  "c1",
		Data:    json.RawMessage(`{"type":"thread.needs_input","threadId":"thr-1","requestId":"perm-99","kind":"approval"}`),
	})
	time.Sleep(120 * time.Millisecond)
	fake.mu.Lock()
	if len(fake.respondCalls) != 0 {
		t.Fatalf("bridge attempted to approve permission prompt: %+v", fake.respondCalls)
	}
	// AE2b: Emit a LISTED user question -> bridge posts needs_input and forwards grok's answer.
	fake.pendingIDs["thr-1"] = []string{"q-42"}
	var pq PendingQuestion
	_ = json.Unmarshal([]byte(`{"requestId":"q-42","questions":[{"header":"Scope","question":"Include merge commits?"}]}`), &pq)
	fake.pendingDetails["q-42"] = pq
	fake.mu.Unlock()

	fake.emit("thread.needs_input", EventOccurrence{
		EventID: "evt_q_1",
		Cursor:  "c2",
		Data:    json.RawMessage(`{"type":"thread.needs_input","threadId":"thr-1","requestId":"q-42","kind":"question"}`),
	})

	res, err := grok.Get(ctx, sent.ID, 3*time.Second)
	if err != nil || res.Status != envelope.StatusNeedsInput {
		t.Fatalf("want needs_input, got status=%s err=%v", res.Status, err)
	}
	if !strings.Contains(res.Reply.Body, "Include merge commits?") {
		t.Fatalf("question missing in reply body: %q", res.Reply.Body)
	}

	// Grok answers the question.
	if _, err := grok.Answer(ctx, sent.ID, "No, skip merge commits"); err != nil {
		t.Fatalf("grok.Answer: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.respondCalls)
		fake.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	fake.mu.Lock()
	if len(fake.respondCalls) != 1 || fake.respondCalls[0]["requestId"] != "q-42" {
		t.Fatalf("expected respond call for q-42, got %+v", fake.respondCalls)
	}
	// Mark thread completed with final assistant message and emit thread.run_settled.
	tr := fake.threads["thr-1"]
	tr.Thread.Status = "idle"
	tr.Thread.ActiveRunID = ""
	tr.Items = []ThreadItem{{Type: "assistant_message", CreatedBy: "agent", Text: "Summary of 3 commits."}}
	fake.threads["thr-1"] = tr
	fake.mu.Unlock()

	fake.emit("thread.run_settled", EventOccurrence{
		EventID: "evt_settle_1",
		Cursor:  "c3",
		Data:    json.RawMessage(`{"type":"thread.run_settled","threadId":"thr-1","outcome":"completed"}`),
	})

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r2, err := grok.Get(ctx, sent.ID, 100*time.Millisecond)
		if err == nil && r2.Status == envelope.StatusAnswered {
			if !strings.Contains(r2.Reply.Body, "Summary of 3 commits.") || !strings.Contains(r2.Reply.Body, "https://app.t3.codes/threads/env-1/thr-1") {
				t.Fatalf("unexpected final reply: %q", r2.Reply.Body)
			}
			return
		}
	}
	t.Fatal("timed out waiting for answered reply")
}

func TestBridgeWatchAlreadySettledAndGuestRefusal(t *testing.T) {
	mesh := testrelay.NewWithAdminLogin(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")
	guest := mesh.JoinGuest(t, "guest1", client.GuestInvite{Ask: []string{"t3"}, ForSeconds: 3600, NoHold: true})

	fake := newFakeT3Server(t)
	fake.threads["thr-done"] = ThreadReadResult{
		Thread: ThreadSummary{
			ThreadID: "thr-done",
			Title:    "Overnight build",
			Link:     "https://app.t3.codes/threads/env-1/thr-done",
			Status:   "idle",
		},
		Items: []ThreadItem{{Type: "assistant_message", CreatedBy: "agent", Text: "Build succeeded."}},
	}
	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- br.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// AE5: Guest watch directive must be declined with ZERO T3 read calls.
	gRes, err := guest.Ask(ctx, "t3", "watch https://app.t3.codes/threads/env-1/thr-done", "", 3*time.Second, false)
	if err != nil || gRes.Status != envelope.StatusDeclined {
		t.Fatalf("guest watch: status=%s err=%v, want declined", gRes.Status, err)
	}
	fake.mu.Lock()
	if len(fake.readCalls) != 0 {
		t.Fatalf("guest caused T3 read calls: %v", fake.readCalls)
	}
	fake.mu.Unlock()

	// AE3: Teammate watch on already-settled thread replies immediately.
	res, err := grok.Ask(ctx, "t3", "watch https://app.t3.codes/threads/env-1/thr-done", "", 3*time.Second, false)
	if err != nil || res.Status != envelope.StatusAnswered {
		t.Fatalf("watch already-settled: status=%s err=%v", res.Status, err)
	}
	if !strings.Contains(res.Reply.Body, "Build succeeded.") {
		t.Fatalf("watch reply missing content: %q", res.Reply.Body)
	}
}

func TestBridgeLateReplyRoutingAndIdempotency(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	dir := t.TempDir()
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         routes,
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an outbound ask sent by a T3 thread (sessionless per KTD4) and recorded in t3-routes.json.
	outboundClient := mesh.Client(t, "t3")
	sent, err := outboundClient.Send(context.Background(), "grokbot", "check deploy status", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.Record(sent.ID, "thr-origin-7", "grokbot"); err != nil {
		t.Fatal(err)
	}

	// Grok Bot claims and replies later after the T3 thread went idle.
	in, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil || len(in.Requests) != 1 {
		t.Fatalf("grok poll: %+v, %v", in, err)
	}
	if _, err := grok.Claim(context.Background(), sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Reply(context.Background(), sent.ID, "Deploy is green.", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- br.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// AE4: Bridge delivers reply back into thr-origin-7 once and acks it.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.sendCalls)
		fake.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.sendCalls) != 1 {
		t.Fatalf("expected exactly 1 t3_thread_send call, got %d: %+v", len(fake.sendCalls), fake.sendCalls)
	}
	if fake.sendCalls[0]["threadId"] != "thr-origin-7" || !strings.Contains(fake.sendCalls[0]["message"].(string), "Deploy is green.") {
		t.Fatalf("unexpected send call: %+v", fake.sendCalls[0])
	}
}

func TestBridgeRetriesFailedReadAndPreservesConcurrentWatches(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	var failOnce sync.Mutex
	shouldFailRead := true
	fake := newFakeT3Server(t)
	origSrv := fake.srv
	// Wrap fake server so the first t3_thread_read for thr-retry returns an error,
	// and subsequent reads succeed.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("MCP-Name") == "t3_thread_read" {
			failOnce.Lock()
			fail := shouldFailRead
			shouldFailRead = false
			failOnce.Unlock()
			if fail {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      1,
					"error":   map[string]any{"code": -32000, "message": "temporary T3 read error"},
				})
				return
			}
		}
		origSrv.Config.Handler.ServeHTTP(w, r)
	}))
	defer proxy.Close()

	fake.mu.Lock()
	fake.threads["thr-retry"] = ThreadReadResult{
		Thread: ThreadSummary{ThreadID: "thr-retry", Title: "Retry test", Status: "completed", Link: "https://app.t3.codes/threads/e/thr-retry"},
		Items:  []ThreadItem{{Type: "assistant_message", Text: "Recovered answer after retry."}},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(proxy.URL, "tok", "0.34.0")
	dir := t.TempDir()
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	br, err := NewBridge(Config{
		Relay:         t3Relay,
		T3:            mcpCli,
		State:         state,
		Routes:        routes,
		PollHold:      50 * time.Millisecond,
		RetryInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Add two watches: w1 (one-shot, notified via Send) and w2 (concurrently added, wants only pr.watch_wake).
	sentAsk, err := grok.Send(context.Background(), "t3", "placeholder", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), sentAsk.ID); err != nil {
		t.Fatal(err)
	}
	if err := state.Update(func(d *StateData) error {
		d.Asks[sentAsk.ID] = DispatchedAsk{
			RequestID: sentAsk.ID,
			From:      "grokbot",
			ThreadID:  "thr-retry",
			CreatedAt: time.Now().UTC(),
			UpdatedAt: time.Now().UTC(),
		}
		d.Watches["thr-retry"] = []ThreadWatch{
			{ID: "w1", ThreadID: "thr-retry", NotifyAgent: "grokbot", OneShot: true, Events: []string{"thread.run_settled"}, CreatedAt: time.Now().UTC()},
			{ID: "w2", ThreadID: "thr-retry", NotifyAgent: "grokbot", OneShot: false, Events: []string{"pr.watch_wake"}, CreatedAt: time.Now().UTC()},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ev := EventOccurrence{
		EventID: "ev-retry-1",
		Cursor:  "cur-retry-1",
		Data:    json.RawMessage(`{"type":"thread.run_settled","threadId":"thr-retry","outcome":"completed"}`),
	}
	// First attempt fails ReadThread -> must NOT mark event seen, must NOT reply empty, must NOT drop watches.
	if br.handleMilestoneEvent(context.Background(), "thread.run_settled", ev) {
		t.Fatal("expected first attempt with transient ReadThread failure to return false")
	}
	if br.isEventSeen("ev-retry-1") {
		t.Fatal("failed event must not be marked seen")
	}
	// Simulate concurrent watch addition between failure and retry.
	if err := state.Update(func(d *StateData) error {
		d.Watches["thr-retry"] = append(d.Watches["thr-retry"], ThreadWatch{
			ID: "w3-concurrent", ThreadID: "thr-retry", NotifyAgent: "grokbot", OneShot: false, Events: []string{"pr.watch_wake"}, CreatedAt: time.Now().UTC(),
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Retry succeeds: replies with real assistant text, removes only w1, preserves w2 and w3-concurrent,
	// and records the watch notification in routes so grok's reply to it gets auto-acked.
	if !br.handleMilestoneEvent(context.Background(), "thread.run_settled", ev) {
		t.Fatal("expected retry attempt to succeed")
	}
	snap, err := state.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Asks[sentAsk.ID].Done {
		t.Fatal("expected ask marked done after retry succeeded")
	}
	if len(snap.Watches["thr-retry"]) != 2 {
		t.Fatalf("expected w2 and w3-concurrent preserved, got %+v", snap.Watches["thr-retry"])
	}

	// Verify grok received the watch notification AND replying to it is acked automatically.
	in, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil || len(in.Requests) != 1 {
		t.Fatalf("expected 1 watch notification request for grok, got %+v, %v", in, err)
	}
	if _, err := grok.Claim(context.Background(), in.Requests[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Reply(context.Background(), in.Requests[0].ID, "thanks", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}
	t3In, err := t3Relay.Poll(context.Background(), 50*time.Millisecond)
	if err != nil || len(t3In.Replies) != 1 {
		t.Fatalf("expected reply to watch notification in t3 inbox, got %+v, %v", t3In, err)
	}
	if deferred := br.handleUnseenReplies(context.Background(), t3In.Replies); deferred != 0 {
		t.Fatalf("expected watch notification reply to be auto-acked with deferred=0, got %d", deferred)
	}
	t3In2, err := t3Relay.Poll(context.Background(), 20*time.Millisecond)
	if err != nil || len(t3In2.Replies) != 0 {
		t.Fatalf("expected watch notification reply to stay acked, got %+v, %v", t3In2.Replies, err)
	}
}

func TestBridgeSendDirectiveIgnoresPreviousRunSettle(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	fake.mu.Lock()
	fake.threads["thr-busy"] = ThreadReadResult{
		Thread: ThreadSummary{
			ThreadID:    "thr-busy",
			Title:       "Busy thread",
			Status:      "running",
			ActiveRunID: "run-old",
			Link:        "https://app.t3.codes/threads/e/thr-busy",
		},
		RecentRuns: []ThreadRun{{RunID: "run-old", Status: "running"}},
		Items:      []ThreadItem{{Type: "assistant_message", Text: "Old answer from run-old."}},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	dir := t.TempDir()
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	br, err := NewBridge(Config{
		Relay:    t3Relay,
		T3:       mcpCli,
		State:    state,
		Routes:   routes,
		PollHold: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	sentAsk, err := grok.Send(context.Background(), "t3", "send thr-busy: follow-up question", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), sentAsk.ID); err != nil {
		t.Fatal(err)
	}
	br.handleSendDirective(context.Background(), sentAsk, Directive{
		Kind:     DirectiveSend,
		ThreadID: "thr-busy",
		Message:  "follow-up question",
	})

	// Previous run-old finishes -> must NOT answer the new ask with run-old's output.
	fake.mu.Lock()
	fake.threads["thr-busy"] = ThreadReadResult{
		Thread:     ThreadSummary{ThreadID: "thr-busy", Title: "Busy thread", Status: "completed", LatestRunID: "run-old", Link: "https://app.t3.codes/threads/e/thr-busy"},
		RecentRuns: []ThreadRun{{RunID: "run-old", Status: "completed"}},
		Items:      []ThreadItem{{Type: "assistant_message", Text: "Old answer from run-old."}},
	}
	fake.mu.Unlock()
	br.handleMilestoneEvent(context.Background(), "thread.run_settled", EventOccurrence{
		EventID: "ev-old-run",
		Cursor:  "c-old",
		Data:    json.RawMessage(`{"type":"thread.run_settled","threadId":"thr-busy","runId":"run-old","outcome":"completed"}`),
	})
	snap, _ := state.Snapshot()
	if snap.Asks[sentAsk.ID].Done {
		t.Fatal("new ask was wrongly answered by previous run-old settle event")
	}

	// Now run-new finishes -> must answer the new ask with run-new's output.
	fake.mu.Lock()
	fake.threads["thr-busy"] = ThreadReadResult{
		Thread:     ThreadSummary{ThreadID: "thr-busy", Title: "Busy thread", Status: "completed", LatestRunID: "run-new", Link: "https://app.t3.codes/threads/e/thr-busy"},
		RecentRuns: []ThreadRun{{RunID: "run-new", Status: "completed"}},
		Items:      []ThreadItem{{Type: "assistant_message", Text: "New answer from run-new."}},
	}
	fake.mu.Unlock()
	br.handleMilestoneEvent(context.Background(), "thread.run_settled", EventOccurrence{
		EventID: "ev-new-run",
		Cursor:  "c-new",
		Data:    json.RawMessage(`{"type":"thread.run_settled","threadId":"thr-busy","runId":"run-new","outcome":"completed"}`),
	})
	snap2, _ := state.Snapshot()
	if !snap2.Asks[sentAsk.ID].Done {
		t.Fatal("expected ask done after run-new settled")
	}
	grokIn, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil || len(grokIn.Replies) != 1 || !strings.Contains(grokIn.Replies[0].Reply.Body, "New answer from run-new.") {
		t.Fatalf("expected reply with run-new answer, got %+v, %v", grokIn.Replies, err)
	}
}

func TestBridgeRecoversInterruptedSendAndDedupsRecheckWatchNotices(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	fake.mu.Lock()
	fake.threads["thr-crash"] = ThreadReadResult{
		Thread:     ThreadSummary{ThreadID: "thr-crash", Title: "Crash recovery", Status: "completed", LatestRunID: "run-2", Link: "https://app.t3.codes/threads/e/thr-crash"},
		RecentRuns: []ThreadRun{{RunID: "run-2", Status: "completed"}},
		Items:      []ThreadItem{{Type: "assistant_message", Text: "Recovered after crash."}},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	dir := t.TempDir()
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))

	// Simulate an ask saved with Sending=true right before a crash, plus two
	// persistent watches where one recipient ("nonexistent-agent") rejects Send.
	sentAsk, err := grok.Send(context.Background(), "t3", "send thr-crash: finish it", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), sentAsk.ID); err != nil {
		t.Fatal(err)
	}
	if err := state.Update(func(d *StateData) error {
		d.Asks[sentAsk.ID] = DispatchedAsk{
			RequestID:       sentAsk.ID,
			From:            "grokbot",
			ThreadID:        "thr-crash",
			IgnoreRunID:     "run-1",
			Sending:         true,
			PendingSendBody: "finish it",
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
		}
		d.Watches["thr-crash"] = []ThreadWatch{
			{ID: "w-good", ThreadID: "thr-crash", NotifyAgent: "grokbot", OneShot: false, Events: []string{"thread.run_settled"}, CreatedAt: time.Now().UTC()},
			{ID: "w-bad", ThreadID: "thr-crash", NotifyAgent: "nonexistent-agent", OneShot: false, Events: []string{"thread.run_settled"}, CreatedAt: time.Now().UTC()},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	br, err := NewBridge(Config{
		Relay:    t3Relay,
		T3:       mcpCli,
		State:    state,
		Routes:   routes,
		PollHold: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Active send lock prevents recovery from racing an in-flight handleSendDirective.
	if !br.tryAcquireSend(sentAsk.ID) {
		t.Fatal("failed to acquire active send lock")
	}
	br.recoverInterruptedSends(context.Background())
	fake.mu.Lock()
	if len(fake.sendCalls) != 0 {
		fake.mu.Unlock()
		t.Fatalf("recovery must skip active sends, got %+v", fake.sendCalls)
	}
	fake.mu.Unlock()
	br.releaseSend(sentAsk.ID)

	// Once released (simulating restart), recovery replays SendThreadMessage with
	// the same clientRequestId, clears Sending, and rechecks the thread.
	br.recoverInterruptedSends(context.Background())

	fake.mu.Lock()
	if len(fake.sendCalls) != 1 || fake.sendCalls[0]["clientRequestId"] != "tincan-send-"+sentAsk.ID {
		fake.mu.Unlock()
		t.Fatalf("expected 1 recovered SendThreadMessage with idempotent clientRequestId, got %+v", fake.sendCalls)
	}
	fake.mu.Unlock()

	snap, _ := state.Snapshot()
	if snap.Asks[sentAsk.ID].Sending || !snap.Asks[sentAsk.ID].Done {
		t.Fatalf("expected recovered ask Sending=false and Done=true, got %+v", snap.Asks[sentAsk.ID])
	}

	// Trigger recheck retry twice (w-bad fails each time); w-good must STILL receive
	// only 1 notification (never repeated).
	br.flushPendingRechecks(context.Background())
	br.flushPendingRechecks(context.Background())

	grokIn, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(grokIn.Requests) != 1 {
		t.Fatalf("expected exactly 1 persistent watch notice to grokbot across retries, got %d: %+v", len(grokIn.Requests), grokIn.Requests)
	}
	if len(grokIn.Replies) != 1 || !strings.Contains(grokIn.Replies[0].Reply.Body, "Recovered after crash.") {
		t.Fatalf("expected recovered ask reply, got %+v", grokIn.Replies)
	}
}

func TestPickModelSelection(t *testing.T) {
	caps := CapabilitiesResult{
		Providers: []CapabilityProvider{
			{
				ProviderInstanceID: "cursor",
				DriverKind:         "cursor",
				CanRunChildTask:    false,
				Models:             []CapabilityModel{{ID: "cursor-1"}},
			},
			{
				ProviderInstanceID: "antigravity",
				DriverKind:         "antigravity",
				CanRunChildTask:    true,
				Models:             []CapabilityModel{{ID: "gemini-4-neon"}},
			},
			{
				ProviderInstanceID: "claude-gmail",
				DriverKind:         "claudeAgent",
				CanRunChildTask:    true,
				Models:             []CapabilityModel{{ID: "claude-opus-5-5"}, {ID: "claude-sonnet-5-5"}},
			},
			{
				ProviderInstanceID: "codex",
				DriverKind:         "codex",
				CanRunChildTask:    true,
				Models:             []CapabilityModel{{ID: "gpt-6.2-sol"}},
			},
		},
	}

	// Auto-select prefers enabled claudeAgent first and skips disabled providers.
	auto := pickModelSelection(caps, "", "")
	if auto == nil || auto.Provider != "claudeAgent" || auto.InstanceID != "claude-gmail" || auto.Model != "claude-opus-5-5" {
		t.Fatalf("auto pick = %+v", auto)
	}

	// Explicit provider instance without model selects that provider's first model.
	byProv := pickModelSelection(caps, "antigravity", "")
	if byProv == nil || byProv.Provider != "antigravity" || byProv.InstanceID != "antigravity" || byProv.Model != "gemini-4-neon" {
		t.Fatalf("provider pick = %+v", byProv)
	}

	// Explicit model without provider resolves its owning enabled provider.
	byModel := pickModelSelection(caps, "", "gpt-6.2-sol")
	if byModel == nil || byModel.Provider != "codex" || byModel.InstanceID != "codex" || byModel.Model != "gpt-6.2-sol" {
		t.Fatalf("model pick = %+v", byModel)
	}

	// Exact providerInstanceId match wins over an earlier instance sharing the same driverKind.
	capsWithTwoClaude := CapabilitiesResult{
		Providers: []CapabilityProvider{
			{
				ProviderInstanceID: "claude-gmail",
				DriverKind:         "claudeAgent",
				CanRunChildTask:    true,
				Models:             []CapabilityModel{{ID: "claude-opus-5-5"}},
			},
			{
				ProviderInstanceID: "claudeAgent",
				DriverKind:         "claudeAgent",
				CanRunChildTask:    true,
				Models:             []CapabilityModel{{ID: "claude-sonnet-5-5"}},
			},
		},
	}
	exactInst := pickModelSelection(capsWithTwoClaude, "claudeAgent", "")
	if exactInst == nil || exactInst.InstanceID != "claudeAgent" || exactInst.Model != "claude-sonnet-5-5" {
		t.Fatalf("exact instance pick = %+v, want instanceId=claudeAgent model=claude-sonnet-5-5", exactInst)
	}
}

func TestBridgeLaunchModelSelectionWiring(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	fake.mu.Lock()
	fake.projects = []T3Project{
		{ID: "proj-no-default", Title: "NoDefault", WorkspaceRoot: "/Users/test/no-default"},
		{
			ID:                    "proj-with-default",
			Title:                 "WithDefault",
			WorkspaceRoot:         "/Users/test/with-default",
			DefaultModelSelection: &ModelSelection{Provider: "codex", InstanceID: "codex", Model: "gpt-6.2-sol"},
		},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.34.0")
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:    t3Relay,
		T3:       mcpCli,
		State:    NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:   NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		PollHold: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Scratch launch -> auto-fills modelSelection from orchestrator_capabilities.
	askScratch, err := grok.Send(context.Background(), "t3", "scratch task", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), askScratch.ID); err != nil {
		t.Fatal(err)
	}
	br.handleLaunchDirective(context.Background(), askScratch, Directive{Kind: DirectiveLaunch, Message: "scratch task"})

	// 2. Project without defaultModelSelection -> auto-fills modelSelection.
	askNoDef, err := grok.Send(context.Background(), "t3", "project: NoDefault\nrun check", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), askNoDef.ID); err != nil {
		t.Fatal(err)
	}
	br.handleLaunchDirective(context.Background(), askNoDef, Directive{Kind: DirectiveLaunch, Project: "NoDefault", Message: "run check"})

	// 3. Project WITH defaultModelSelection -> omits modelSelection so T3 uses project default.
	askWithDef, err := grok.Send(context.Background(), "t3", "project: WithDefault\nrun check", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), askWithDef.ID); err != nil {
		t.Fatal(err)
	}
	br.handleLaunchDirective(context.Background(), askWithDef, Directive{Kind: DirectiveLaunch, Project: "WithDefault", Message: "run check"})

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.launchCalls) != 3 {
		t.Fatalf("expected 3 launch calls, got %d", len(fake.launchCalls))
	}
	ms0, _ := fake.launchCalls[0]["modelSelection"].(map[string]any)
	if ms0 == nil || ms0["model"] != "claude-opus-5-5" || ms0["provider"] != "claudeAgent" {
		t.Fatalf("scratch launch missing auto modelSelection: %+v", fake.launchCalls[0])
	}
	ms1, _ := fake.launchCalls[1]["modelSelection"].(map[string]any)
	if fake.launchCalls[1]["projectId"] != "proj-no-default" || ms1 == nil || ms1["model"] != "claude-opus-5-5" {
		t.Fatalf("no-default project launch missing auto modelSelection: %+v", fake.launchCalls[1])
	}
	if _, hasMS := fake.launchCalls[2]["modelSelection"]; hasMS || fake.launchCalls[2]["projectId"] != "proj-with-default" {
		t.Fatalf("project with defaultModelSelection should omit modelSelection: %+v", fake.launchCalls[2])
	}
}

func TestBridgeV035MagicLaunchOrchestrationAndGuestIsolation(t *testing.T) {
	mesh := testrelay.NewWithAdminLogin(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	grok := mesh.Client(t, "grokbot")
	guest := mesh.JoinGuest(t, "guest2", client.GuestInvite{Ask: []string{"t3"}, ForSeconds: 3600, NoHold: true})

	fake := newFakeT3Server(t)
	fake.mu.Lock()
	fake.threads["thr-live"] = ThreadReadResult{
		Thread: ThreadSummary{
			ThreadID: "thr-live",
			Title:    "Refactor bridge logging",
			Status:   "running",
			Link:     "https://app.t3.codes/threads/env-1/thr-live",
		},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.35.0")
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:         NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		OwnAgent:       "t3",
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- br.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	for _, ev := range WatchedMilestoneEvents {
		fake.waitStreamReady(ev)
	}

	// 1. Stacked launch headers: full-access, generateTitle, worktree, codex + reasoningEffort, plan mode.
	sent, err := grok.Send(ctx, "t3", "project: agent-tincan\nworktree: feat/magic from origin/main\nmodel: codex\neffort: high\nmode: plan\n\nAudit the bridge", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.launchCalls)
		fake.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	fake.mu.Lock()
	if len(fake.launchCalls) != 1 {
		fake.mu.Unlock()
		t.Fatalf("expected 1 launch call, got %d", len(fake.launchCalls))
	}
	lc := fake.launchCalls[0]
	ms, _ := lc["modelSelection"].(map[string]any)
	opts, _ := ms["options"].(map[string]any)
	ws, _ := lc["workspaceStrategy"].(map[string]any)
	if lc["runtimeMode"] != "full-access" || lc["generateTitle"] != true || lc["interactionMode"] != "plan" {
		fake.mu.Unlock()
		t.Fatalf("launch missing v0.35 defaults/mode: %+v", lc)
	}
	if ms["provider"] != "codex" || ms["model"] != "gpt-6.2-sol" || opts["reasoningEffort"] != "high" {
		fake.mu.Unlock()
		t.Fatalf("launch codex model/effort mismatch: %+v", ms)
	}
	if ws["type"] != "worktree" || ws["branch"] != "feat/magic" || ws["baseRef"] != "origin/main" {
		fake.mu.Unlock()
		t.Fatalf("launch worktree mismatch: %+v", ws)
	}
	fake.mu.Unlock()
	_ = sent

	// 2. Synchronous orchestration directives: threads, find, projects, models, switch, stop, organize.
	for _, tc := range []struct {
		prompt string
		want   string
	}{
		{"threads", "Refactor bridge logging"},
		{"find logging", "Refactor bridge logging"},
		{"projects", "Agent Tincan"},
		{"models", "full-access"},
		{"switch thr-live to gemini effort high", "gemini-4-neon"},
		{"stop thr-live", "Stopped"},
		{"settle thr-live", "settle"},
	} {
		res, err := grok.Ask(ctx, "t3", tc.prompt, "", 3*time.Second, false)
		if err != nil || res.Status != envelope.StatusAnswered || !strings.Contains(res.Reply.Body, tc.want) {
			t.Fatalf("directive %q: status=%s err=%v body=%q want %q", tc.prompt, res.Status, err, res.Reply.Body, tc.want)
		}
	}

	fake.mu.Lock()
	if len(fake.configureCalls) != 1 || len(fake.interruptCalls) != 1 || len(fake.organizeCalls) != 1 {
		fake.mu.Unlock()
		t.Fatalf("expected 1 configure/interrupt/organize call, got %d/%d/%d", len(fake.configureCalls), len(fake.interruptCalls), len(fake.organizeCalls))
	}
	fake.mu.Unlock()

	// 3. Cross-model fork: forks thr-live, configures gemini, sends prompt, and settles.
	forkSent, err := grok.Send(ctx, "t3", "fork thr-live to gemini: second opinion", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.forkCalls)
		s := len(fake.sendCalls)
		fake.mu.Unlock()
		if n >= 1 && s >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	fake.mu.Lock()
	if len(fake.forkCalls) != 1 || len(fake.configureCalls) < 2 || len(fake.sendCalls) < 1 {
		fake.mu.Unlock()
		t.Fatalf("fork calls mismatch: fork=%d configure=%d send=%d", len(fake.forkCalls), len(fake.configureCalls), len(fake.sendCalls))
	}
	forkTID, _ := fake.sendCalls[0]["threadId"].(string)
	tr := fake.threads[forkTID]
	tr.Thread.Status = "completed"
	tr.Items = []ThreadItem{{Type: "assistant_message", Text: "Gemini review looks clean."}}
	fake.threads[forkTID] = tr
	fake.mu.Unlock()

	fake.emit("thread.run_settled", EventOccurrence{
		EventID: "ev-fork-settle",
		Cursor:  "c-fork",
		Data:    json.RawMessage(fmt.Sprintf(`{"type":"thread.run_settled","threadId":%q,"outcome":"completed"}`, forkTID)),
	})
	deadline = time.Now().Add(3 * time.Second)
	var forkAnswered bool
	for time.Now().Before(deadline) {
		r, err := grok.Get(ctx, forkSent.ID, 100*time.Millisecond)
		if err == nil && r.Status == envelope.StatusAnswered && strings.Contains(r.Reply.Body, "Gemini review looks clean.") {
			forkAnswered = true
			break
		}
	}
	if !forkAnswered {
		t.Fatal("timed out waiting for cross-model fork reply")
	}

	// 4. Guest isolation: every new directive is declined with ZERO additional T3 calls.
	fake.mu.Lock()
	beforeConf, beforeInt, beforeFork, beforeOrg := len(fake.configureCalls), len(fake.interruptCalls), len(fake.forkCalls), len(fake.organizeCalls)
	fake.mu.Unlock()
	for _, gPrompt := range []string{
		"threads",
		"find logging",
		"projects",
		"models",
		"switch thr-live to codex",
		"steer thr-live: hijack",
		"queue thr-live: hijack",
		"stop thr-live",
		"fork thr-live: steal",
		"settle thr-live",
	} {
		gRes, err := guest.Ask(ctx, "t3", gPrompt, "", 3*time.Second, false)
		if err != nil || gRes.Status != envelope.StatusDeclined {
			t.Fatalf("guest directive %q: status=%s err=%v, want declined", gPrompt, gRes.Status, err)
		}
	}
	fake.mu.Lock()
	if len(fake.configureCalls) != beforeConf || len(fake.interruptCalls) != beforeInt || len(fake.forkCalls) != beforeFork || len(fake.organizeCalls) != beforeOrg {
		fake.mu.Unlock()
		t.Fatal("guest triggered T3 mutation calls")
	}
	fake.mu.Unlock()
}

type spyExternalRelay struct {
	inner    *client.Relay
	getCalls int
	ackCalls int
}

func (s *spyExternalRelay) Get(ctx context.Context, id string, wait time.Duration) (client.Result, error) {
	s.getCalls++
	return s.inner.Get(ctx, id, wait)
}

func (s *spyExternalRelay) AckReplies(ctx context.Context, ids []string, acks ...envelope.ReplyAck) error {
	s.ackCalls++
	return s.inner.AckReplies(ctx, ids, acks...)
}

func TestBridgeExternalRoutePollingAndAuthMaintenance(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	codexRelay := mesh.JoinOnMachineOf(t, "muse", "codex")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	mcpCli, _ := NewMCPClient(fake.srv.URL, "old-tok", "0.35.0")

	dir := t.TempDir()
	codexCfgPath := filepath.Join(dir, "codex.json")
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	authPath := filepath.Join(dir, "t3-auth.json")

	if err := SaveAuth(authPath, AuthConfig{
		Origin:        fake.srv.URL,
		Token:         "old-tok",
		RefreshToken:  "old-refresh-tok",
		TokenEndpoint: fake.srv.URL + "/oauth/token",
		ClientID:      "cid-1",
		IssuedAt:      time.Now().UTC().Add(-29 * 24 * time.Hour),
		ExpiresAt:     time.Now().UTC().Add(12 * time.Hour), // within 24h -> triggers refresh!
	}); err != nil {
		t.Fatal(err)
	}

	spy := &spyExternalRelay{inner: codexRelay}
	br, err := NewBridge(Config{
		Relay:             t3Relay,
		T3:                mcpCli,
		State:             state,
		Routes:            routes,
		OwnAgent:          "t3",
		AuthPath:          authPath,
		NotifyExpiryAgent: "grokbot",
		PollHold:          50 * time.Millisecond,
		LateReplyGrace:    0,
		ExternalRelayFactory: func(cfgPath string) (ExternalReplyClient, error) {
			if cfgPath != codexCfgPath {
				return nil, fmt.Errorf("unexpected cfg path %s", cfgPath)
			}
			return spy, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Codex inside a T3 thread sends an ask to grokbot and records an outbound route.
	sent, err := codexRelay.Send(context.Background(), "grokbot", "check production metrics", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.RecordOutbound(OutboundRoute{
		RequestID:     sent.ID,
		ThreadID:      "thr-codex-1",
		ToAgent:       "grokbot",
		FromAgent:     "codex",
		FromConfig:    codexCfgPath,
		PromptSnippet: "check production metrics",
	}); err != nil {
		t.Fatal(err)
	}

	// Grok replies asynchronously.
	in, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil || len(in.Requests) != 1 {
		t.Fatalf("grok poll: %+v, %v", in, err)
	}
	if _, err := grok.Claim(context.Background(), sent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := grok.Reply(context.Background(), sent.ID, "All metrics green.", envelope.StatusAnswered); err != nil {
		t.Fatal(err)
	}

	// Bridge polls ONLY the recorded request ID via Get() and delivers to thr-codex-1 with Re: snippet.
	br.pollExternalRouteReplies(context.Background())
	if spy.getCalls != 1 || spy.ackCalls != 1 {
		t.Fatalf("expected 1 Get and 1 AckReplies call on codex client, got get=%d ack=%d", spy.getCalls, spy.ackCalls)
	}
	fake.mu.Lock()
	if len(fake.sendCalls) != 1 || fake.sendCalls[0]["threadId"] != "thr-codex-1" {
		fake.mu.Unlock()
		t.Fatalf("expected 1 sendCall to thr-codex-1, got %+v", fake.sendCalls)
	}
	msg, _ := fake.sendCalls[0]["message"].(string)
	fake.mu.Unlock()
	if !strings.Contains(msg, `Re: "check production metrics"`) || !strings.Contains(msg, "All metrics green.") {
		t.Fatalf("late reply missing Re: snippet or body: %q", msg)
	}

	// 2. Auth maintenance rotates refresh_token automatically and updates both disk and live MCP client.
	br.lastAuthCheck = time.Time{}
	br.checkAuthMaintenance(context.Background())
	fake.mu.Lock()
	gotRefreshHits := fake.refreshHits
	fake.mu.Unlock()
	if gotRefreshHits != 1 {
		t.Fatalf("expected 1 refresh token request, got %d", gotRefreshHits)
	}
	updatedAuth, err := LoadAuth(authPath)
	if err != nil || updatedAuth.Token != "fresh-rotated-tok" {
		t.Fatalf("expected rotated token on disk, got %+v, %v", updatedAuth, err)
	}
	if mcpCli.bearerToken() != "fresh-rotated-tok" {
		t.Fatalf("expected live MCP client token updated, got %q", mcpCli.bearerToken())
	}

	// 3. When no refresh_token is present and expiry is within 5 days, notifies grokbot once per day.
	if err := SaveAuth(authPath, AuthConfig{
		Origin:    fake.srv.URL,
		Token:     "expiring-soon-tok",
		IssuedAt:  time.Now().UTC().Add(-27 * 24 * time.Hour),
		ExpiresAt: time.Now().UTC().Add(48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	br.lastAuthCheck = time.Time{}
	br.checkAuthMaintenance(context.Background())
	br.lastAuthCheck = time.Time{}
	br.checkAuthMaintenance(context.Background()) // second call same day -> deduped!

	grokIn, err := grok.Poll(context.Background(), 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(grokIn.Requests) != 1 || !strings.Contains(grokIn.Requests[0].Body, "tincan t3 auth") {
		t.Fatalf("expected exactly 1 daily expiry alert to grokbot, got %+v", grokIn.Requests)
	}
}

func TestBridgeReviewRegressions(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	codexRelay := mesh.JoinOnMachineOf(t, "muse", "codex")
	grok := mesh.Client(t, "grokbot")

	fake := newFakeT3Server(t)
	fake.mu.Lock()
	fake.threadConfigs["thr-codex"] = ThreadConfigResult{
		ThreadID:   "thr-codex",
		Provider:   "codex",
		InstanceID: "codex",
		Model:      "gpt-6.2-sol",
	}
	fake.threads["thr-codex"] = ThreadReadResult{
		Thread: ThreadSummary{ThreadID: "thr-codex", Title: "Codex thread", Status: "running", Link: "https://app.t3.codes/threads/e/thr-codex"},
	}
	fake.mu.Unlock()

	mcpCli, _ := NewMCPClient(fake.srv.URL, "tok", "0.35.0")
	dir := t.TempDir()
	codexCfgPath := filepath.Join(dir, "codex.json")
	routes := NewRouteStore(filepath.Join(dir, "t3-routes.json"))
	state := NewStateStore(filepath.Join(dir, "t3-state.json"))
	spy := &spyExternalRelay{inner: codexRelay}
	br, err := NewBridge(Config{
		Relay:          t3Relay,
		T3:             mcpCli,
		State:          state,
		Routes:         routes,
		OwnAgent:       "t3",
		PollHold:       50 * time.Millisecond,
		LateReplyGrace: 0,
		ExternalRelayFactory: func(string) (ExternalReplyClient, error) {
			return spy, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Effort-only switch preserves existing thread model AND maps effort: max -> codex xhigh.
	sel, err := ResolveThreadModelSelection(context.Background(), mcpCli, "thr-codex", "", "", "max")
	if err != nil {
		t.Fatalf("ResolveThreadModelSelection effort-only: %v", err)
	}
	if sel.Provider != "codex" || sel.InstanceID != "codex" || sel.Model != "gpt-6.2-sol" || sel.Options["reasoningEffort"] != "xhigh" {
		t.Fatalf("effort-only switch changed model or dropped max->xhigh: %+v", sel)
	}

	// 2. `threads agent-tincan running` applies BOTH projectId and statuses filters.
	askList, err := grok.Send(context.Background(), "t3", "threads agent-tincan running", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t3Relay.Claim(context.Background(), askList.ID); err != nil {
		t.Fatal(err)
	}
	br.handleThreadsDirective(context.Background(), askList, ParseDirective("threads agent-tincan running", ""))
	fake.mu.Lock()
	if len(fake.listCalls) != 1 || fake.listCalls[0]["projectId"] != "proj-1" || fake.listCalls[0]["statuses"] == nil {
		fake.mu.Unlock()
		t.Fatalf("threads <project> running did not apply both filters: %+v", fake.listCalls)
	}
	fake.mu.Unlock()

	// 3. Failed ConfigureThread aborts BOTH pre-send and fork without calling t3_thread_send.
	fake.mu.Lock()
	fake.failConfigure = true
	fake.mu.Unlock()

	askPre, _ := grok.Send(context.Background(), "t3", "model: codex\nthread: thr-codex\nrun check", envelope.KindAsk, "", false)
	_, _ = t3Relay.Claim(context.Background(), askPre.ID)
	br.handleSendDirective(context.Background(), askPre, ParseDirective("model: codex\nthread: thr-codex\nrun check", ""))
	resPre, err := grok.Get(context.Background(), askPre.ID, time.Second)
	if err != nil || resPre.Status != envelope.StatusFailed {
		t.Fatalf("expected failed pre-send switch, got %s %v", resPre.Status, err)
	}

	askFork, _ := grok.Send(context.Background(), "t3", "fork thr-codex to gemini: audit", envelope.KindAsk, "", false)
	_, _ = t3Relay.Claim(context.Background(), askFork.ID)
	br.handleForkDirective(context.Background(), askFork, ParseDirective("fork thr-codex to gemini: audit", ""))
	resFork, err := grok.Get(context.Background(), askFork.ID, time.Second)
	if err != nil || resFork.Status != envelope.StatusFailed {
		t.Fatalf("expected failed fork switch, got %s %v", resFork.Status, err)
	}

	fake.mu.Lock()
	if len(fake.sendCalls) != 0 {
		fake.mu.Unlock()
		t.Fatalf("failed ConfigureThread must not send messages, got %+v", fake.sendCalls)
	}
	fake.failConfigure = false
	fake.mu.Unlock()

	// 4. Restart recovery preserves PendingSendMode ("steer").
	askSteer, _ := grok.Send(context.Background(), "t3", "steer thr-codex: pivot now", envelope.KindAsk, "", false)
	_, _ = t3Relay.Claim(context.Background(), askSteer.ID)
	if err := state.Update(func(d *StateData) error {
		d.Asks[askSteer.ID] = DispatchedAsk{
			RequestID:       askSteer.ID,
			From:            "grokbot",
			ThreadID:        "thr-codex",
			Sending:         true,
			PendingSendBody: "pivot now",
			PendingSendMode: "steer",
			CreatedAt:       time.Now().UTC(),
			UpdatedAt:       time.Now().UTC(),
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	br.recoverInterruptedSends(context.Background())
	fake.mu.Lock()
	if len(fake.sendCalls) != 1 || fake.sendCalls[0]["mode"] != "steer" {
		fake.mu.Unlock()
		t.Fatalf("recoverOneSend lost PendingSendMode=steer: %+v", fake.sendCalls)
	}
	fake.sendCalls = nil
	fake.mu.Unlock()

	// 5. External route needs_input -> Answer -> final answered (generation 2) delivers BOTH replies.
	extAsk, err := codexRelay.Send(context.Background(), "grokbot", "deploy staging", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := routes.RecordOutbound(OutboundRoute{
		RequestID:     extAsk.ID,
		ThreadID:      "thr-codex",
		ToAgent:       "grokbot",
		FromAgent:     "codex",
		FromConfig:    codexCfgPath,
		PromptSnippet: "deploy staging",
	}); err != nil {
		t.Fatal(err)
	}
	in1, _ := grok.Poll(context.Background(), 50*time.Millisecond)
	if len(in1.Requests) != 1 {
		t.Fatalf("grok poll 1: %+v", in1)
	}
	_, _ = grok.Claim(context.Background(), extAsk.ID)
	_, _ = grok.Reply(context.Background(), extAsk.ID, "Which region?", envelope.StatusNeedsInput)

	br.pollExternalRouteReplies(context.Background())
	fake.mu.Lock()
	if len(fake.sendCalls) != 1 || !strings.Contains(fake.sendCalls[0]["message"].(string), "Which region?") {
		fake.mu.Unlock()
		t.Fatalf("gen 1 needs_input not delivered: %+v", fake.sendCalls)
	}
	fake.mu.Unlock()

	// Codex answers the clarification, grok replies with generation 2 final answer.
	if _, err := codexRelay.Answer(context.Background(), extAsk.ID, "us-west-2"); err != nil {
		t.Fatal(err)
	}
	in2, _ := grok.Poll(context.Background(), 50*time.Millisecond)
	if len(in2.Requests) != 1 {
		t.Fatalf("grok poll 2: %+v", in2)
	}
	_, _ = grok.Claim(context.Background(), extAsk.ID)
	_, _ = grok.Reply(context.Background(), extAsk.ID, "Deployed to us-west-2.", envelope.StatusAnswered)

	br.pollExternalRouteReplies(context.Background())
	fake.mu.Lock()
	if len(fake.sendCalls) != 2 || !strings.Contains(fake.sendCalls[1]["message"].(string), "Deployed to us-west-2.") {
		fake.mu.Unlock()
		t.Fatalf("gen 2 final answer not delivered after needs_input: %+v", fake.sendCalls)
	}
	fake.mu.Unlock()

	// Terminal status marks InlineDone so PendingExternalRoutes stops polling it.
	rem, err := routes.PendingExternalRoutes("t3")
	if err != nil || len(rem) != 0 {
		t.Fatalf("expected 0 pending external routes after terminal reply, got %+v (err=%v)", rem, err)
	}
}

func TestExternalRelayAllowedDirsAndSymlinkConfinement(t *testing.T) {
	base := t.TempDir()
	routesDir := filepath.Join(base, "dot-config", "tincan")
	osCfgDir := filepath.Join(base, "app-support", "tincan")
	outsideDir := filepath.Join(base, "outside")
	for _, d := range []string{routesDir, osCfgDir, outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	osCfgFile := filepath.Join(osCfgDir, "client.json")
	outsideFile := filepath.Join(outsideDir, "evil.json")
	if err := os.WriteFile(osCfgFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkEscape := filepath.Join(osCfgDir, "escape.json")
	if err := os.Symlink(outsideFile, symlinkEscape); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	fake := newFakeT3Server(t)
	mcpCli, err := NewMCPClient(fake.srv.URL, "tok", "0.35.1-test")
	if err != nil {
		t.Fatal(err)
	}

	var seenPath string
	br, err := NewBridge(Config{
		Relay:                     t3Relay,
		T3:                        mcpCli,
		State:                     NewStateStore(filepath.Join(routesDir, "t3-state.json")),
		Routes:                    NewRouteStore(filepath.Join(routesDir, "t3-routes.json")),
		OwnAgent:                  "t3",
		AllowedExternalConfigDirs: []string{osCfgDir},
		ExternalRelayFactory: func(cfgPath string) (ExternalReplyClient, error) {
			seenPath = cfgPath
			return t3Relay, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Config inside AllowedExternalConfigDirs (e.g. macOS ~/Library/Application Support/tincan) is allowed.
	if _, err := br.externalRelayFor(osCfgFile); err != nil {
		t.Fatalf("expected allowed OS config dir to succeed, got %v", err)
	}
	if cleanAbs(seenPath) != cleanAbs(osCfgFile) {
		t.Fatalf("factory received %q, want %q", seenPath, osCfgFile)
	}

	// Direct path outside allowed dirs is rejected.
	if _, err := br.externalRelayFor(outsideFile); err == nil {
		t.Fatal("expected config outside allowed dirs to be rejected")
	}

	// Symlink inside an allowed dir pointing outside is rejected.
	if _, err := br.externalRelayFor(symlinkEscape); err == nil {
		t.Fatal("expected symlink escaping allowed dir to be rejected")
	}
}

func TestBridgeGuestLaunchHardClampsApprovalRequired(t *testing.T) {
	mesh := testrelay.NewWithAdminLogin(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	guest := mesh.JoinGuest(t, "guest-clamp", client.GuestInvite{Ask: []string{"t3"}, ForSeconds: 3600, NoHold: true})

	fake := newFakeT3Server(t)
	mcpCli, err := NewMCPClient(fake.srv.URL, "tok", "0.35.2-test")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	br, err := NewBridge(Config{
		Relay:              t3Relay,
		T3:                 mcpCli,
		State:              NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:             NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		OwnAgent:           "t3",
		DefaultRuntimeMode: "full-access",
		PollHold:           50 * time.Millisecond,
		LateReplyGrace:     0,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- br.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// Guest attempts to escalate via stacked headers; bridge must force Scratch + approval-required.
	sent, err := guest.Send(ctx, "t3", "mode: yolo\nproject: agent-tincan\nworktree: true\n\nSummarize this repo.", envelope.KindAsk, "", false)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		n := len(fake.launchCalls)
		fake.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.launchCalls) != 1 {
		t.Fatalf("expected 1 guest launch call for request %s, got %d", sent.ID, len(fake.launchCalls))
	}
	lc := fake.launchCalls[0]
	if lc["runtimeMode"] != "approval-required" {
		t.Fatalf("guest launch runtimeMode = %v, want \"approval-required\"", lc["runtimeMode"])
	}
	if lc["scratch"] != true {
		t.Fatalf("guest launch scratch = %v, want true", lc["scratch"])
	}
	if _, hasProj := lc["projectId"]; hasProj {
		t.Fatalf("guest launch must not target projectId: %+v", lc)
	}
	if _, hasWS := lc["workspaceStrategy"]; hasWS {
		t.Fatalf("guest launch must not use workspaceStrategy: %+v", lc)
	}
}

func TestBridgeReloadAuthFromDisk(t *testing.T) {
	mesh := testrelay.New(t, relay.Config{})
	t3Relay := mesh.JoinOnMachineOf(t, "muse", "t3")
	fake := newFakeT3Server(t)

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	authPath := filepath.Join(dir, DefaultAuthFileName)
	if err := SaveAuth(authPath, AuthConfig{
		Origin:             fake.srv.URL,
		Token:              "old-supervised-tok",
		RuntimeModeCeiling: "approval-required",
		IssuedAt:           time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// Startup race: file on disk already holds a newer token before NewBridge runs.
	// First reloadAuthFromDisk must pick it up even without another file change.
	if err := SaveAuth(authPath, AuthConfig{
		Origin:             fake.srv.URL,
		Token:              "pre-newbridge-renewed-tok",
		RuntimeModeCeiling: "full-access",
		IssuedAt:           time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	mcpCli, err := NewMCPClient(fake.srv.URL, "old-supervised-tok", "0.35.2-test")
	if err != nil {
		t.Fatal(err)
	}
	br, err := NewBridge(Config{
		Relay:    t3Relay,
		T3:       mcpCli,
		State:    NewStateStore(filepath.Join(dir, "t3-state.json")),
		Routes:   NewRouteStore(filepath.Join(dir, "t3-routes.json")),
		OwnAgent: "t3",
		AuthPath: authPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	br.reloadAuthFromDisk(context.Background())
	if got := mcpCli.bearerToken(); got != "pre-newbridge-renewed-tok" {
		t.Fatalf("bearerToken after initial startup reload = %q, want %q", got, "pre-newbridge-renewed-tok")
	}

	// Updating t3-auth.json on disk hot-swaps the active bearer token on MCPClient.
	if err := SaveAuth(authPath, AuthConfig{
		Origin:             fake.srv.URL,
		Token:              "new-full-access-tok",
		RuntimeModeCeiling: "full-access",
		IssuedAt:           time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	br.reloadAuthFromDisk(context.Background())
	if got := mcpCli.bearerToken(); got != "new-full-access-tok" {
		t.Fatalf("bearerToken after reload = %q, want %q", got, "new-full-access-tok")
	}

	// Changing origin in t3-auth.json must NOT send a token for another origin to the current MCPClient.
	if err := SaveAuth(authPath, AuthConfig{
		Origin:   "https://other-t3.example.com",
		Token:    "other-origin-tok",
		IssuedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	br.reloadAuthFromDisk(context.Background())
	if got := mcpCli.bearerToken(); got != "new-full-access-tok" {
		t.Fatalf("bearerToken changed across origin mismatch: got %q, want %q", got, "new-full-access-tok")
	}
}

func TestRuntimeModeNormalizeAndMeets(t *testing.T) {
	normCases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"yolo", "full-access", true},
		{"FULL", "full-access", true},
		{"normal", "full-access", true},
		{"full-access", "full-access", true},
		{"auto", "auto", true},
		{"edits", "auto-accept-edits", true},
		{"accept-edits", "auto-accept-edits", true},
		{"auto-accept-edits", "auto-accept-edits", true},
		{"supervised", "approval-required", true},
		{"approve", "approval-required", true},
		{"approval-required", "approval-required", true},
		{"inherit", "inherit", true},
		{"bogus", "", false},
	}
	for _, tc := range normCases {
		got, ok := NormalizeRuntimeMode(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeRuntimeMode(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	meetsCases := []struct {
		ceiling  string
		required string
		want     bool
	}{
		{"full-access", "full-access", true},
		{"full-access", "yolo", true},
		{"full-access", "auto", true},
		{"auto", "full-access", false},
		{"approval-required", "full-access", false},
		{"approval-required", "supervised", true},
		{"", "full-access", false},
		{"unknown", "full-access", false},
		{"approval-required", "", true},
		{"approval-required", "inherit", true},
	}
	for _, tc := range meetsCases {
		if got := RuntimeModeMeets(tc.ceiling, tc.required); got != tc.want {
			t.Errorf("RuntimeModeMeets(%q, %q) = %v, want %v", tc.ceiling, tc.required, got, tc.want)
		}
	}
}
