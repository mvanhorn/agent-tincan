package gateway

import "github.com/mvanhorn/agent-tincan/internal/mcpserver"

// MCP Events protocol and catalog identifiers.
const (
	EventsProtocolVersion = mcpserver.EventsProtocolVersion
	EventsExtensionID     = mcpserver.EventsExtensionID
	WakeMethodMCPEvents   = "mcp-events"

	EventInboxRequest      = mcpserver.EventInboxRequest
	EventRequestReplied    = mcpserver.EventRequestReplied
	EventRequestNeedsInput = mcpserver.EventRequestNeedsInput
)

// ErrUnknownEvent means a subscription named an event not in Agent Tincan's catalog.
var ErrUnknownEvent = mcpserver.ErrUnknownEvent

// EventDefinition describes one event in Agent Tincan's MCP Events catalog.
type EventDefinition = mcpserver.EventDefinition

// EventCatalog returns the agent-scoped events served on /mcp across webhook,
// stream (push), and poll delivery modes.
func EventCatalog() []EventDefinition {
	return mcpserver.EventCatalog(
		[]string{"push", "poll", "webhook"},
		[]string{"webhook", "stream", "poll"},
	)
}

// KnownEvent reports whether name is in Agent Tincan's MCP Events catalog.
func KnownEvent(name string) bool {
	return mcpserver.KnownEvent(name)
}

// ValidateEventFilters validates subscription, poll, or stream filters against
// the event's inputSchema and returns a normalized copy.
func ValidateEventFilters(name string, filters map[string]any) (map[string]any, error) {
	return mcpserver.ValidateEventFilters(name, filters)
}
