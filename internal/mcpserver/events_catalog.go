package mcpserver

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SEP-3415 / MCP 2026-07-28 protocol and catalog identifiers.
const (
	EventsProtocolVersion       = "2026-07-28"
	EventsExtensionID           = "io.modelcontextprotocol/events"
	EventsSubscriptionIDMetaKey = "io.modelcontextprotocol/subscriptionId"
	ServerInfoMetaKey           = "io.modelcontextprotocol/serverInfo"

	EventInboxRequest      = "inbox.request"
	EventRequestReplied    = "request.replied"
	EventRequestNeedsInput = "request.needs_input"

	DefaultEventPollMs      = 5000
	DefaultEventHeartbeatMs = 15000
	MinEventHeartbeatMs     = 1000
	MaxEventHeartbeatMs     = 60000
	DefaultPollMaxEvents    = 50
	MaxPollEvents           = 100
)

// SupportedEventProtocols lists the MCP protocol versions advertised by
// non-channel servers in server/discover.
var SupportedEventProtocols = []string{
	EventsProtocolVersion,
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
	"2024-11-05",
}

var (
	// ErrUnknownEvent means a request named an event not in Agent Tincan's catalog.
	ErrUnknownEvent = errors.New("unknown event name")
	// ErrInvalidCursor means a cursor string is malformed.
	ErrInvalidCursor = errors.New("invalid event cursor")
)

// EventDefinition describes one event in Agent Tincan's MCP Events catalog.
// Both Delivery (SEP-3415: push/poll/webhook) and DeliveryModes
// (webhook/stream/poll) are emitted for broad client compatibility across
// OpenCode, Codex, T3 Code, ChatGPT/Dots, OpenClaw, and Hermes.
type EventDefinition struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	DeliveryModes []string       `json:"deliveryModes"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

// EventRecord is one metadata-only event occurrence stored in a bounded per-agent log.
type EventRecord struct {
	Seq       int64          `json:"-"`
	EventID   string         `json:"eventId"`
	Name      string         `json:"name"`
	RequestID string         `json:"-"`
	Urgent    bool           `json:"-"`
	Timestamp time.Time      `json:"-"`
	Cursor    string         `json:"cursor"`
	Data      map[string]any `json:"data"`
}

// WireMap returns the JSON-serializable SEP-3415 occurrence object.
func (e EventRecord) WireMap() map[string]any {
	return map[string]any{
		"eventId":   e.EventID,
		"name":      e.Name,
		"timestamp": e.Timestamp.UTC().Format(time.RFC3339),
		"cursor":    e.Cursor,
		"data":      e.Data,
	}
}

// EventPage is the result of a cursor-paginated read from an event log.
type EventPage struct {
	Events     []EventRecord
	NextCursor string
	MaxSeq     int64
	Truncated  bool
	HasMore    bool
}

// EventCatalog builds Agent Tincan's 3-event catalog with the given delivery lists.
func EventCatalog(delivery, deliveryModes []string) []EventDefinition {
	cloneStrings := func(in []string) []string {
		out := make([]string, len(in))
		copy(out, in)
		return out
	}
	return []EventDefinition{
		{
			Name:          EventInboxRequest,
			Description:   "A request was queued or requeued for this agent. Payload is metadata-only; call check_inbox to read pending requests.",
			Delivery:      cloneStrings(delivery),
			DeliveryModes: cloneStrings(deliveryModes),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"urgent_only": map[string]any{
						"type":        "boolean",
						"description": "When true, deliver events only for urgent requests.",
					},
				},
				"additionalProperties": false,
			},
			PayloadSchema: map[string]any{
				"type":     "object",
				"required": []string{"request_id", "from", "kind", "urgent", "queued_count", "queued_at", "hint"},
				"properties": map[string]any{
					"request_id":   map[string]any{"type": "string"},
					"from":         map[string]any{"type": "string"},
					"kind":         map[string]any{"type": "string", "enum": []string{"ask", "notify", "ping"}},
					"urgent":       map[string]any{"type": "boolean"},
					"queued_count": map[string]any{"type": "integer", "minimum": 0},
					"queued_at":    map[string]any{"type": "string", "format": "date-time"},
					"rev":          map[string]any{"type": "integer", "minimum": 0},
					"hint":         map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:          EventRequestReplied,
			Description:   "A reply arrived for an ask this agent sent. Payload is metadata-only; call get_reply or check_inbox to read the response.",
			Delivery:      cloneStrings(delivery),
			DeliveryModes: cloneStrings(deliveryModes),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"request_id": map[string]any{
						"type":        "string",
						"description": "Optional request ID to match replies for a single ask.",
					},
				},
				"additionalProperties": false,
			},
			PayloadSchema: map[string]any{
				"type":     "object",
				"required": []string{"request_id", "from", "status", "replied_at", "hint"},
				"properties": map[string]any{
					"request_id": map[string]any{"type": "string"},
					"from":       map[string]any{"type": "string"},
					"status":     map[string]any{"type": "string"},
					"replied_at": map[string]any{"type": "string", "format": "date-time"},
					"hint":       map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
		{
			Name:          EventRequestNeedsInput,
			Description:   "A teammate asked for clarification on a request this agent sent. Payload is metadata-only; call check_inbox or get_reply to answer.",
			Delivery:      cloneStrings(delivery),
			DeliveryModes: cloneStrings(deliveryModes),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"request_id": map[string]any{
						"type":        "string",
						"description": "Optional request ID to match clarifications for a single ask.",
					},
				},
				"additionalProperties": false,
			},
			PayloadSchema: map[string]any{
				"type":     "object",
				"required": []string{"request_id", "from", "updated_at", "hint"},
				"properties": map[string]any{
					"request_id": map[string]any{"type": "string"},
					"from":       map[string]any{"type": "string"},
					"updated_at": map[string]any{"type": "string", "format": "date-time"},
					"hint":       map[string]any{"type": "string"},
				},
				"additionalProperties": false,
			},
		},
	}
}

// StdioEventCatalog returns the catalog advertised by stdio `tincan mcp`.
func StdioEventCatalog() []EventDefinition {
	return EventCatalog([]string{"push", "poll"}, []string{"stream", "poll"})
}

// KnownEvent reports whether name is in Agent Tincan's MCP Events catalog.
func KnownEvent(name string) bool {
	switch name {
	case EventInboxRequest, EventRequestReplied, EventRequestNeedsInput:
		return true
	default:
		return false
	}
}

// ValidateEventFilters validates subscription/poll/stream filters against the
// event's inputSchema and returns a normalized copy.
func ValidateEventFilters(name string, filters map[string]any) (map[string]any, error) {
	if !KnownEvent(name) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownEvent, name)
	}
	out := map[string]any{}
	if len(filters) == 0 {
		return out, nil
	}
	switch name {
	case EventInboxRequest:
		for k, v := range filters {
			if k != "urgent_only" {
				return nil, fmt.Errorf("unknown filter %q for %s", k, name)
			}
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("filter urgent_only must be a boolean")
			}
			out["urgent_only"] = b
		}
	case EventRequestReplied, EventRequestNeedsInput:
		for k, v := range filters {
			if k != "request_id" {
				return nil, fmt.Errorf("unknown filter %q for %s", k, name)
			}
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("filter request_id must be a string")
			}
			s = strings.TrimSpace(s)
			if len(s) > 128 {
				return nil, fmt.Errorf("filter request_id is too long")
			}
			if s != "" {
				out["request_id"] = s
			}
		}
	}
	return out, nil
}

// MatchesEventFilter reports whether an event record matches the requested
// eventName ("" or "*" matches all catalog events) and normalized filters.
func MatchesEventFilter(wantEvent string, filters map[string]any, evName, reqID string, urgent bool) bool {
	if wantEvent != "" && wantEvent != "*" && wantEvent != evName {
		return false
	}
	switch evName {
	case EventInboxRequest:
		if urgentOnly, _ := filters["urgent_only"].(bool); urgentOnly && !urgent {
			return false
		}
	case EventRequestReplied, EventRequestNeedsInput:
		if wantID, _ := filters["request_id"].(string); wantID != "" && wantID != reqID {
			return false
		}
	}
	return true
}

// FormatEventCursor formats a monotonic per-agent sequence number as an opaque cursor.
func FormatEventCursor(seq int64) string {
	if seq < 0 {
		seq = 0
	}
	return "c_" + strconv.FormatInt(seq, 10)
}

// ParseEventCursor parses an opaque cursor produced by FormatEventCursor.
func ParseEventCursor(raw string) (int64, error) {
	after, ok := strings.CutPrefix(strings.TrimSpace(raw), "c_")
	if !ok || after == "" {
		return 0, fmt.Errorf("%w: %q", ErrInvalidCursor, raw)
	}
	seq, err := strconv.ParseInt(after, 10, 64)
	if err != nil || seq < 0 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidCursor, raw)
	}
	return seq, nil
}

// NewEventID mints a random opaque identifier with prefix (e.g. "evt_", "sub_").
func NewEventID(prefix string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// BuildInboxRequestData builds the strict metadata-only payload for inbox.request.
func BuildInboxRequestData(requestID, from, kind string, urgent bool, queuedCount int, queuedAt time.Time, rev int64) map[string]any {
	switch kind {
	case "ask", "notify", "ping":
	default:
		kind = "ask"
	}
	if queuedCount < 0 {
		queuedCount = 0
	}
	return map[string]any{
		"request_id":   requestID,
		"from":         from,
		"kind":         kind,
		"urgent":       urgent,
		"queued_count": queuedCount,
		"queued_at":    queuedAt.UTC().Format(time.RFC3339),
		"rev":          rev,
		"hint":         "Call check_inbox to read pending requests.",
	}
}

// BuildRequestRepliedData builds the strict metadata-only payload for request.replied.
func BuildRequestRepliedData(requestID, from, status string, repliedAt time.Time) map[string]any {
	if status == "" {
		status = "answered"
	}
	return map[string]any{
		"request_id": requestID,
		"from":       from,
		"status":     status,
		"replied_at": repliedAt.UTC().Format(time.RFC3339),
		"hint":       "Call get_reply to read the response.",
	}
}

// BuildRequestNeedsInputData builds the strict metadata-only payload for request.needs_input.
func BuildRequestNeedsInputData(requestID, from string, updatedAt time.Time) map[string]any {
	return map[string]any{
		"request_id": requestID,
		"from":       from,
		"updated_at": updatedAt.UTC().Format(time.RFC3339),
		"hint":       "Call check_inbox or get_reply to answer the clarification.",
	}
}
