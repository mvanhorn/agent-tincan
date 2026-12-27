package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

const (
	defaultStdioEventLogSize = 256
	defaultStdioRecheckDelay = 15 * time.Second
	maxStdioStreams          = 16
	stdioStreamBufSize       = 64

	rpcInvalidParams            = -32602
	rpcMethodNotFound           = -32601
	rpcInternalError            = -32603
	rpcEventSubscriptionEnded   = -32001
	rpcEventSubscriptionLimited = -32028
)

// EventPeeker is the non-destructive relay peek interface used by stdio
// SEP-3415 MCP Events to observe queued requests and unseen replies without
// claiming requests or marking replies seen.
type EventPeeker interface {
	Peek(ctx context.Context, hold time.Duration) (client.Waiting, error)
}

// EventsTransportOptions configures stdio SEP-3415 event serving.
type EventsTransportOptions struct {
	Version          string
	PollHold         time.Duration
	RecheckDelay     time.Duration
	MinHeartbeat     time.Duration
	MaxLogSize       int
	StreamBufferSize int
	Now              func() time.Time
	PingResponder    client.PingResponder
	// After numbers the events from here on, for a server that takes over
	// from one whose events are lost: an older cursor is then truncated.
	After int64
}

// EventsTransport wraps a stdio (or in-memory) MCP transport to advertise and
// serve SEP-3415 MCP Events (server/discover, events/list, events/poll,
// events/stream) alongside ordinary tools, without altering legacy <= 2025-11-25
// clients. Never wrap ChannelTransport with this; --channel stays pinned to <= 2025-11-25.
type EventsTransport struct {
	Inner  mcp.Transport
	Peeker EventPeeker
	Opts   EventsTransportOptions
}

// NewEventsTransport wraps inner with stdio SEP-3415 MCP Events support backed by peeker.
func NewEventsTransport(inner mcp.Transport, peeker EventPeeker, opts EventsTransportOptions) *EventsTransport {
	return &EventsTransport{
		Inner:  inner,
		Peeker: peeker,
		Opts:   opts,
	}
}

// Connect implements mcp.Transport.
func (t *EventsTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	innerConn, err := t.Inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	nowFn := t.Opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	pollHold := t.Opts.PollHold
	if pollHold <= 0 {
		pollHold = client.DefaultPollHold
	}
	recheck := t.Opts.RecheckDelay
	if recheck <= 0 {
		recheck = defaultStdioRecheckDelay
	}
	minHB := t.Opts.MinHeartbeat
	if minHB <= 0 {
		minHB = time.Duration(MinEventHeartbeatMs) * time.Millisecond
	}
	maxLog := t.Opts.MaxLogSize
	if maxLog <= 0 {
		maxLog = defaultStdioEventLogSize
	}
	streamBufSize := t.Opts.StreamBufferSize
	if streamBufSize <= 0 {
		streamBufSize = stdioStreamBufSize
	}
	ring := newStdioEventRing(maxLog, streamBufSize, nowFn)
	ring.maxSeq, ring.evictedSeq = t.Opts.After, t.Opts.After
	connCtx, cancel := context.WithCancel(context.Background())
	return &eventsConn{
		inner:           innerConn,
		peeker:          t.Peeker,
		pings:           t.Opts.PingResponder,
		version:         t.Opts.Version,
		pollHold:        pollHold,
		recheckDelay:    recheck,
		minHeartbeat:    minHB,
		now:             nowFn,
		ring:            ring,
		pendingInit:     map[string]string{},
		pendingDiscover: map[string]struct{}{},
		activeStreams:   map[string]context.CancelFunc{},
		ctx:             connCtx,
		cancel:          cancel,
	}, nil
}

type stdioEventStream struct {
	id        string
	eventName string
	filters   map[string]any
	ch        chan EventRecord
	dropped   atomic.Bool
}

type stdioEventRing struct {
	mu            sync.Mutex
	maxSize       int
	streamBufSize int
	now           func() time.Time
	evictedSeq    int64
	maxSeq        int64
	entries       []EventRecord
	seen          map[string]struct{}
	streams       map[*stdioEventStream]struct{}
}

func newStdioEventRing(maxSize, streamBufSize int, now func() time.Time) *stdioEventRing {
	if streamBufSize <= 0 {
		streamBufSize = stdioStreamBufSize
	}
	return &stdioEventRing{
		maxSize:       maxSize,
		streamBufSize: streamBufSize,
		now:           now,
		seen:          map[string]struct{}{},
		streams:       map[*stdioEventStream]struct{}{},
	}
}

// registerStream registers a live stream and atomically captures the ring's
// current head sequence under the same lock so events ingested by a newly
// started poller before runStream begins executing are never discarded.
func (r *stdioEventRing) registerStream(eventName string, filters map[string]any) (*stdioEventStream, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.streams) >= maxStdioStreams {
		return nil, 0, errors.New("too many active event streams")
	}
	s := &stdioEventStream{
		id:        NewEventID("stm_"),
		eventName: eventName,
		filters:   filters,
		ch:        make(chan EventRecord, r.streamBufSize),
	}
	r.streams[s] = struct{}{}
	return s, r.maxSeq, nil
}

func (r *stdioEventRing) unregisterStream(s *stdioEventStream) {
	if s == nil {
		return
	}
	r.mu.Lock()
	delete(r.streams, s)
	r.mu.Unlock()
}

// ingest converts a relay Peek snapshot into metadata-only EventRecords,
// deduplicating currently-waiting items while re-emitting requeues (Rev changes)
// or new reply generations.
func (r *stdioEventRing) ingest(w client.Waiting) {
	now := r.now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()

	still := make(map[string]struct{}, len(w.Pending)+len(w.Replies))
	queuedCount := max(w.Queued, len(w.Pending))

	for _, p := range w.Pending {
		if p.Kind == envelope.KindPing || p.ID == "" {
			continue
		}
		key := fmt.Sprintf("q:%s:%d", p.ID, p.Rev)
		still[key] = struct{}{}
		if _, ok := r.seen[key]; ok {
			continue
		}
		queuedAt := p.CreatedAt.UTC()
		if queuedAt.IsZero() {
			queuedAt = now
		}
		data := BuildInboxRequestData(p.ID, p.From, string(p.Kind), p.Urgent, queuedCount, queuedAt, p.Rev)
		r.appendLocked(EventRecord{
			EventID:   NewEventID("evt_"),
			Name:      EventInboxRequest,
			RequestID: p.ID,
			Urgent:    p.Urgent,
			Timestamp: now,
			Data:      data,
		})
	}

	for _, rep := range w.Replies {
		if rep.Request.Kind == envelope.KindPing || rep.Request.ID == "" {
			continue
		}
		status := rep.Status
		if status == "" {
			status = rep.Request.Status
		}
		var gen int64
		ts := now
		from := rep.Request.To
		if rep.Reply != nil {
			gen = rep.Reply.Generation
			if !rep.Reply.CreatedAt.IsZero() {
				ts = rep.Reply.CreatedAt.UTC()
			}
			if rep.Reply.From != "" {
				from = rep.Reply.From
			}
		}
		if status == envelope.StatusNeedsInput {
			key := fmt.Sprintf("n:%s:%d", rep.Request.ID, gen)
			still[key] = struct{}{}
			if _, ok := r.seen[key]; ok {
				continue
			}
			data := BuildRequestNeedsInputData(rep.Request.ID, from, ts)
			r.appendLocked(EventRecord{
				EventID:   NewEventID("evt_"),
				Name:      EventRequestNeedsInput,
				RequestID: rep.Request.ID,
				Timestamp: now,
				Data:      data,
			})
			continue
		}
		key := fmt.Sprintf("r:%s:%d:%s", rep.Request.ID, gen, status)
		still[key] = struct{}{}
		if _, ok := r.seen[key]; ok {
			continue
		}
		data := BuildRequestRepliedData(rep.Request.ID, from, string(status), ts)
		r.appendLocked(EventRecord{
			EventID:   NewEventID("evt_"),
			Name:      EventRequestReplied,
			RequestID: rep.Request.ID,
			Timestamp: now,
			Data:      data,
		})
	}

	r.seen = still
}

func (r *stdioEventRing) appendLocked(rec EventRecord) {
	r.maxSeq++
	rec.Seq = r.maxSeq
	rec.Cursor = FormatEventCursor(rec.Seq)
	r.entries = append(r.entries, rec)
	if len(r.entries) > r.maxSize {
		drop := len(r.entries) - r.maxSize
		r.evictedSeq = r.entries[drop-1].Seq
		r.entries = append([]EventRecord(nil), r.entries[drop:]...)
	}
	for s := range r.streams {
		if !MatchesEventFilter(s.eventName, s.filters, rec.Name, rec.RequestID, rec.Urgent) {
			continue
		}
		select {
		case s.ch <- rec:
		default:
			s.dropped.Store(true)
		}
	}
}

func (r *stdioEventRing) readEvents(eventName string, filters map[string]any, afterCursor string, maxAge time.Duration, limit int) (EventPage, error) {
	if limit <= 0 {
		limit = DefaultPollMaxEvents
	}
	if limit > max(r.maxSize, MaxPollEvents) {
		limit = max(r.maxSize, MaxPollEvents)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	var afterSeq int64
	truncated := false
	if afterCursor != "" {
		reqSeq, err := ParseEventCursor(afterCursor)
		if err != nil {
			return EventPage{}, err
		}
		switch {
		case reqSeq > r.maxSeq, reqSeq < r.evictedSeq:
			truncated = true
			afterSeq = r.evictedSeq
		default:
			afterSeq = reqSeq
		}
	} else {
		truncated = r.evictedSeq > 0
		afterSeq = r.evictedSeq
	}

	var cutoff time.Time
	if maxAge > 0 {
		cutoff = r.now().UTC().Add(-maxAge)
	}

	events := make([]EventRecord, 0, min(limit, 16))
	hasMore := false
	for _, rec := range r.entries {
		if rec.Seq <= afterSeq {
			continue
		}
		if !cutoff.IsZero() && rec.Timestamp.Before(cutoff) {
			truncated = true
			continue
		}
		if !MatchesEventFilter(eventName, filters, rec.Name, rec.RequestID, rec.Urgent) {
			continue
		}
		if len(events) >= limit {
			hasMore = true
			break
		}
		events = append(events, rec)
	}

	nextCursor := FormatEventCursor(r.maxSeq)
	if hasMore && len(events) > 0 {
		nextCursor = events[len(events)-1].Cursor
	}
	return EventPage{
		Events:     events,
		NextCursor: nextCursor,
		MaxSeq:     r.maxSeq,
		Truncated:  truncated,
		HasMore:    hasMore,
	}, nil
}

type eventsConn struct {
	inner        mcp.Connection
	peeker       EventPeeker
	pings        client.PingResponder
	version      string
	pollHold     time.Duration
	recheckDelay time.Duration
	minHeartbeat time.Duration
	now          func() time.Time
	ring         *stdioEventRing

	writeMu sync.Mutex

	stateMu         sync.Mutex
	pendingInit     map[string]string
	pendingDiscover map[string]struct{}
	activeStreams   map[string]context.CancelFunc

	pollOnce  sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func (c *eventsConn) SessionID() string { return c.inner.SessionID() }

func (c *eventsConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.cancel()
		c.wg.Wait()
		err = c.inner.Close()
	})
	return err
}

func (c *eventsConn) writeMessage(ctx context.Context, msg jsonrpc.Message) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.inner.Write(ctx, msg)
}

func (c *eventsConn) writeResult(ctx context.Context, id jsonrpc.ID, result any) error {
	b, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return c.writeMessage(ctx, &jsonrpc.Response{ID: id, Result: b})
}

func (c *eventsConn) writeError(ctx context.Context, id jsonrpc.ID, code int64, msg string) error {
	return c.writeMessage(ctx, &jsonrpc.Response{
		ID:    id,
		Error: &jsonrpc.Error{Code: code, Message: msg},
	})
}

func (c *eventsConn) writeNotification(ctx context.Context, method string, params any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.writeMessage(ctx, &jsonrpc.Request{Method: method, Params: b})
}

func (c *eventsConn) serverInfo() map[string]any {
	return map[string]any{
		"name":    "agent-tincan",
		"version": c.version,
	}
}

func (c *eventsConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.inner.Read(ctx)
		if err != nil {
			return msg, err
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok {
			return msg, nil
		}
		switch req.Method {
		case "initialize":
			var p struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if key, ok := rpcIDKey(req.ID); ok {
				c.stateMu.Lock()
				c.pendingInit[key] = p.ProtocolVersion
				c.stateMu.Unlock()
			}
			return msg, nil

		case "server/discover":
			if key, ok := rpcIDKey(req.ID); ok {
				c.stateMu.Lock()
				c.pendingDiscover[key] = struct{}{}
				c.stateMu.Unlock()
			}
			// If a client sent bare `server/discover` without _meta.protocolVersion,
			// supply the default 2026-07-28 _meta so go-sdk initializes the session
			// in 2026-07-28 mode cleanly.
			req.Params = ensureDiscoverMeta(req.Params)
			return req, nil

		case "notifications/cancelled":
			var p struct {
				RequestID any `json:"requestId"`
			}
			if json.Unmarshal(req.Params, &p) == nil && p.RequestID != nil {
				if c.cancelStreamByRaw(p.RequestID) {
					continue
				}
			}
			return msg, nil

		case "events/list":
			_ = c.writeResult(ctx, req.ID, map[string]any{
				"resultType": "complete",
				"_meta": map[string]any{
					ServerInfoMetaKey: c.serverInfo(),
				},
				"events": StdioEventCatalog(),
			})
			continue

		case "events/poll":
			r := req
			c.wg.Go(func() {
				c.handlePoll(c.ctx, r)
			})
			continue

		case "events/stream":
			c.handleStream(ctx, req)
			continue
		}

		if strings.HasPrefix(req.Method, "events/") {
			_ = c.writeError(ctx, req.ID, rpcMethodNotFound, fmt.Sprintf("unsupported events method %q on stdio transport", req.Method))
			continue
		}
		return msg, nil
	}
}

func (c *eventsConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if resp, ok := msg.(*jsonrpc.Response); ok && resp.Error == nil && len(resp.Result) > 0 {
		if key, ok := rpcIDKey(resp.ID); ok {
			c.stateMu.Lock()
			initVer, isInit := c.pendingInit[key]
			delete(c.pendingInit, key)
			_, isDiscover := c.pendingDiscover[key]
			delete(c.pendingDiscover, key)
			c.stateMu.Unlock()

			if isDiscover {
				if aug, ok := augmentStdioDiscoverResult(resp.Result, c.serverInfo()); ok {
					clone := *resp
					clone.Result = aug
					resp = &clone
					msg = resp
				}
			} else if isInit && initVer >= EventsProtocolVersion {
				if aug, ok := augmentStdioInitResult(resp.Result); ok {
					clone := *resp
					clone.Result = aug
					resp = &clone
					msg = resp
				}
			}
		}
	}
	return c.writeMessage(ctx, msg)
}

func (c *eventsConn) startPolling() {
	if c.peeker == nil {
		return
	}
	c.pollOnce.Do(func() {
		c.wg.Go(c.pollLoop)
	})
}

func (c *eventsConn) pollLoop() {
	var retries client.PongRetries
	defer retries.Wait()
	backoff := time.Second
	for c.ctx.Err() == nil {
		w, err := c.peeker.Peek(c.ctx, c.pollHold)
		if err != nil {
			if c.ctx.Err() == nil {
				log.Printf("tincan mcp events: peek: %v", err)
				sleepEventCtx(c.ctx, backoff)
				backoff = min(backoff*2, 30*time.Second)
			}
			continue
		}
		backoff = time.Second
		if c.pings != nil {
			w = answerStdioPings(c.ctx, c.pings, w, &retries)
		}
		c.ring.ingest(w)
		if w.Total > 0 {
			sleepEventCtx(c.ctx, c.recheckDelay)
		}
	}
}

func answerStdioPings(ctx context.Context, r client.PingResponder, w client.Waiting, retries *client.PongRetries) client.Waiting {
	if w.Pings == 0 && len(w.Pending) == 0 {
		return w
	}
	rest := w.Pending[:0:0]
	for _, p := range w.Pending {
		if p.Kind != envelope.KindPing {
			rest = append(rest, p)
			continue
		}
		_, retry, _ := client.AnswerPings(ctx, r, client.Inbox{Requests: []envelope.Request{{ID: p.ID, Kind: envelope.KindPing}}}, "mcp-events")
		retries.Go(ctx, retry)
	}
	w.Pending = rest
	w.Total = max(w.Total-w.Pings, 0)
	w.Queued = max(w.Queued-w.Pings, 0)
	w.Pings = 0
	return w
}

func (c *eventsConn) handlePoll(ctx context.Context, req *jsonrpc.Request) {
	var p struct {
		Name      string         `json:"name"`
		Event     string         `json:"event"`
		Cursor    string         `json:"cursor"`
		MaxEvents int            `json:"maxEvents"`
		Limit     int            `json:"limit"`
		MaxAgeMs  int64          `json:"maxAgeMs"`
		Filters   map[string]any `json:"filters"`
		Input     map[string]any `json:"input"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 && json.Unmarshal(req.Params, &p) != nil {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "invalid poll params")
		return
	}
	rawName := strings.TrimSpace(p.Name)
	if rawName == "" {
		rawName = strings.TrimSpace(p.Event)
	}
	rawFilters := p.Filters
	if rawFilters == nil {
		rawFilters = p.Input
	}
	if rawFilters == nil {
		rawFilters = p.Arguments
	}
	eventName, filters, errMsg := validateStdioEventSelector(rawName, rawFilters)
	if errMsg != "" {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, errMsg)
		return
	}
	limit := p.MaxEvents
	if limit == 0 {
		limit = p.Limit
	}
	if limit < 0 {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "maxEvents must not be negative")
		return
	}
	if limit == 0 {
		limit = DefaultPollMaxEvents
	}
	if limit > MaxPollEvents {
		limit = MaxPollEvents
	}
	if p.MaxAgeMs < 0 {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "maxAgeMs must not be negative")
		return
	}
	cursor := strings.TrimSpace(p.Cursor)
	if cursor != "" {
		if _, err := ParseEventCursor(cursor); err != nil {
			_ = c.writeError(ctx, req.ID, rpcInvalidParams, err.Error())
			return
		}
	}

	// Perform a quick non-blocking peek so stateless pollers always see fresh relay state.
	if c.peeker != nil {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		w, err := c.peeker.Peek(pctx, 0)
		cancel()
		if err == nil {
			c.ring.ingest(w)
		}
	}

	page, err := c.ring.readEvents(eventName, filters, cursor, time.Duration(p.MaxAgeMs)*time.Millisecond, limit)
	if err != nil {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, err.Error())
		return
	}
	wireEvents := make([]map[string]any, 0, len(page.Events))
	for _, ev := range page.Events {
		wireEvents = append(wireEvents, ev.WireMap())
	}
	_ = c.writeResult(ctx, req.ID, map[string]any{
		"resultType": "complete",
		"_meta": map[string]any{
			ServerInfoMetaKey: c.serverInfo(),
		},
		"events":     wireEvents,
		"cursor":     page.NextCursor,
		"nextCursor": page.NextCursor,
		"hasMore":    page.HasMore,
		"truncated":  page.Truncated,
		"nextPollMs": DefaultEventPollMs,
	})
}

func (c *eventsConn) handleStream(ctx context.Context, req *jsonrpc.Request) {
	var p struct {
		Name        string         `json:"name"`
		Event       string         `json:"event"`
		Cursor      string         `json:"cursor"`
		HeartbeatMs int            `json:"heartbeatMs"`
		MaxAgeMs    int64          `json:"maxAgeMs"`
		Filters     map[string]any `json:"filters"`
		Input       map[string]any `json:"input"`
		Arguments   map[string]any `json:"arguments"`
	}
	if len(bytes.TrimSpace(req.Params)) > 0 && json.Unmarshal(req.Params, &p) != nil {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "invalid stream params")
		return
	}
	rawName := strings.TrimSpace(p.Name)
	if rawName == "" {
		rawName = strings.TrimSpace(p.Event)
	}
	rawFilters := p.Filters
	if rawFilters == nil {
		rawFilters = p.Input
	}
	if rawFilters == nil {
		rawFilters = p.Arguments
	}
	eventName, filters, errMsg := validateStdioEventSelector(rawName, rawFilters)
	if errMsg != "" {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, errMsg)
		return
	}
	if p.MaxAgeMs < 0 {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "maxAgeMs must not be negative")
		return
	}
	if p.HeartbeatMs < 0 {
		_ = c.writeError(ctx, req.ID, rpcInvalidParams, "heartbeatMs must not be negative")
		return
	}
	heartbeatMs := p.HeartbeatMs
	if heartbeatMs == 0 {
		heartbeatMs = DefaultEventHeartbeatMs
	}
	minHB := max(int(c.minHeartbeat/time.Millisecond), 1)
	if heartbeatMs < minHB {
		heartbeatMs = minHB
	}
	if heartbeatMs > MaxEventHeartbeatMs {
		heartbeatMs = MaxEventHeartbeatMs
	}
	cursor := strings.TrimSpace(p.Cursor)
	if cursor != "" {
		if _, err := ParseEventCursor(cursor); err != nil {
			_ = c.writeError(ctx, req.ID, rpcInvalidParams, err.Error())
			return
		}
	}

	stream, startHead, err := c.ring.registerStream(eventName, filters)
	if err != nil {
		_ = c.writeError(ctx, req.ID, rpcEventSubscriptionLimited, err.Error())
		return
	}

	streamCtx, cancel := context.WithCancel(c.ctx)
	key, hasKey := rpcIDKey(req.ID)
	if hasKey {
		c.stateMu.Lock()
		if prev, exists := c.activeStreams[key]; exists {
			prev()
		}
		c.activeStreams[key] = cancel
		c.stateMu.Unlock()
	}

	subID := req.ID.Raw()
	if subID == nil {
		subID = stream.id
	}
	subMeta := map[string]any{EventsSubscriptionIDMetaKey: subID}

	// Start the relay peek loop AFTER registering the stream and capturing
	// startHead so waiting items observed by the first peek have seq > startHead
	// and are guaranteed to be pushed live to this stream.
	c.startPolling()

	c.wg.Go(func() {
		defer cancel()
		defer c.ring.unregisterStream(stream)
		defer func() {
			if hasKey {
				c.stateMu.Lock()
				delete(c.activeStreams, key)
				c.stateMu.Unlock()
			}
		}()
		c.runStream(streamCtx, stream, startHead, subMeta, eventName, filters, cursor, time.Duration(p.MaxAgeMs)*time.Millisecond, heartbeatMs)
	})
}

func (c *eventsConn) runStream(ctx context.Context, stream *stdioEventStream, startHead int64, subMeta map[string]any, eventName string, filters map[string]any, cursor string, maxAge time.Duration, heartbeatMs int) {
	var lastSentSeq int64
	if cursor == "" {
		lastSentSeq = startHead
		if err := c.writeNotification(ctx, "notifications/events/active", map[string]any{
			"_meta":       subMeta,
			"cursor":      FormatEventCursor(startHead),
			"truncated":   false,
			"heartbeatMs": heartbeatMs,
		}); err != nil {
			return
		}
	} else {
		page, err := c.ring.readEvents(eventName, filters, cursor, maxAge, c.ring.maxSize)
		if err != nil {
			return
		}
		activeCursor := page.NextCursor
		if len(page.Events) > 0 {
			activeCursor = FormatEventCursor(page.Events[0].Seq - 1)
		}
		if err := c.writeNotification(ctx, "notifications/events/active", map[string]any{
			"_meta":       subMeta,
			"cursor":      activeCursor,
			"truncated":   page.Truncated,
			"heartbeatMs": heartbeatMs,
		}); err != nil {
			return
		}
		for _, ev := range page.Events {
			params := ev.WireMap()
			params["_meta"] = subMeta
			if err := c.writeNotification(ctx, "notifications/events/event", params); err != nil {
				return
			}
			lastSentSeq = ev.Seq
		}
		if page.MaxSeq > lastSentSeq {
			lastSentSeq = page.MaxSeq
		}
	}

	hbTicker := time.NewTicker(time.Duration(heartbeatMs) * time.Millisecond)
	defer hbTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-stream.ch:
			if stream.dropped.Swap(false) {
				for {
					catchup, err := c.ring.readEvents(eventName, filters, FormatEventCursor(lastSentSeq), 0, c.ring.maxSize)
					if err != nil {
						_ = c.writeNotification(ctx, "notifications/events/terminated", stdioTerminatedParams(subMeta, "catchup_failed", FormatEventCursor(lastSentSeq), false))
						return
					}
					if catchup.Truncated {
						// Do not silently advance lastSentSeq past evicted events:
						// terminate so the client reconciles via check_inbox or
						// reconnects from its last cursor (receiving truncated=true).
						_ = c.writeNotification(ctx, "notifications/events/terminated", stdioTerminatedParams(subMeta, "cursor_truncated", FormatEventCursor(lastSentSeq), true))
						return
					}
					for _, cev := range catchup.Events {
						if cev.Seq <= lastSentSeq {
							continue
						}
						params := cev.WireMap()
						params["_meta"] = subMeta
						if err := c.writeNotification(ctx, "notifications/events/event", params); err != nil {
							return
						}
						lastSentSeq = cev.Seq
					}
					if !catchup.HasMore {
						if catchup.MaxSeq > lastSentSeq {
							lastSentSeq = catchup.MaxSeq
						}
						break
					}
				}
			}
			if ev.Seq <= lastSentSeq {
				continue
			}
			params := ev.WireMap()
			params["_meta"] = subMeta
			if err := c.writeNotification(ctx, "notifications/events/event", params); err != nil {
				return
			}
			lastSentSeq = ev.Seq
		case <-hbTicker.C:
			if err := c.writeNotification(ctx, "notifications/events/heartbeat", map[string]any{
				"_meta":  subMeta,
				"cursor": FormatEventCursor(lastSentSeq),
			}); err != nil {
				return
			}
		}
	}
}

func stdioTerminatedParams(subMeta map[string]any, reason, cursor string, truncated bool) map[string]any {
	data := map[string]any{
		"reason": reason,
		"cursor": cursor,
	}
	msg := "event stream terminated: " + reason
	if truncated {
		data["truncated"] = true
		msg = "event stream fell behind retained log (cursor truncated); reconnect or call check_inbox"
	}
	return map[string]any{
		"_meta":  subMeta,
		"reason": reason,
		"error": map[string]any{
			"code":    rpcEventSubscriptionEnded,
			"message": msg,
			"data":    data,
		},
	}
}

func (c *eventsConn) cancelStreamByRaw(raw any) bool {
	key, ok := rawIDKey(raw)
	if !ok {
		return false
	}
	c.stateMu.Lock()
	cancel, exists := c.activeStreams[key]
	if exists {
		delete(c.activeStreams, key)
	}
	c.stateMu.Unlock()
	if exists {
		cancel()
	}
	return exists
}

func validateStdioEventSelector(rawName string, rawFilters map[string]any) (string, map[string]any, string) {
	if rawName == "*" {
		rawName = ""
	}
	if rawName != "" {
		if !KnownEvent(rawName) {
			return "", nil, fmt.Sprintf("unknown event %q", rawName)
		}
		filters, err := ValidateEventFilters(rawName, rawFilters)
		if err != nil {
			return "", nil, err.Error()
		}
		return rawName, filters, ""
	}
	if len(rawFilters) > 0 {
		return "", nil, "filters require a specific event name"
	}
	return "", map[string]any{}, ""
}

func rpcIDKey(id jsonrpc.ID) (string, bool) {
	if !id.IsValid() {
		return "", false
	}
	return rawIDKey(id.Raw())
}

func rawIDKey(raw any) (string, bool) {
	switch v := raw.(type) {
	case string:
		return "s:" + v, true
	case int64:
		return "i:" + strconv.FormatInt(v, 10), true
	case int:
		return "i:" + strconv.Itoa(v), true
	case float64:
		if math.Trunc(v) == v {
			return "i:" + strconv.FormatInt(int64(v), 10), true
		}
		return "f:" + strconv.FormatFloat(v, 'f', -1, 64), true
	default:
		return "", false
	}
}

func ensureDiscoverMeta(params json.RawMessage) json.RawMessage {
	var m map[string]any
	if len(bytes.TrimSpace(params)) > 0 {
		if err := json.Unmarshal(params, &m); err != nil {
			return params
		}
	}
	if m == nil {
		m = map[string]any{}
	}
	meta, _ := m["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		m["_meta"] = meta
	}
	if _, ok := meta["io.modelcontextprotocol/protocolVersion"]; !ok {
		meta["io.modelcontextprotocol/protocolVersion"] = EventsProtocolVersion
	}
	if _, ok := meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
		meta["io.modelcontextprotocol/clientCapabilities"] = map[string]any{}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return params
	}
	return b
}

func augmentStdioDiscoverResult(raw json.RawMessage, info map[string]any) (json.RawMessage, bool) {
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil || res == nil {
		return nil, false
	}
	res["protocolVersion"] = EventsProtocolVersion
	res["serverInfo"] = info
	if _, ok := res["supportedVersions"]; !ok {
		res["supportedVersions"] = SupportedEventProtocols
	}
	meta, _ := res["_meta"].(map[string]any)
	if meta == nil {
		meta = map[string]any{}
		res["_meta"] = meta
	}
	if _, ok := meta[ServerInfoMetaKey]; !ok {
		meta[ServerInfoMetaKey] = info
	}
	augmentStdioCapabilities(res)
	out, err := json.Marshal(res)
	if err != nil {
		return nil, false
	}
	return out, true
}

func augmentStdioInitResult(raw json.RawMessage) (json.RawMessage, bool) {
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil || res == nil {
		return nil, false
	}
	res["protocolVersion"] = EventsProtocolVersion
	augmentStdioCapabilities(res)
	out, err := json.Marshal(res)
	if err != nil {
		return nil, false
	}
	return out, true
}

func augmentStdioCapabilities(res map[string]any) {
	caps, _ := res["capabilities"].(map[string]any)
	if caps == nil {
		caps = map[string]any{}
		res["capabilities"] = caps
	}
	caps["events"] = map[string]any{}
	exts, _ := caps["extensions"].(map[string]any)
	if exts == nil {
		exts = map[string]any{}
		caps["extensions"] = exts
	}
	exts[EventsExtensionID] = map[string]any{
		"deliveryModes": []string{"stream", "poll"},
	}
}

func sleepEventCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
