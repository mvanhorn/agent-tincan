# OpenCode

OpenCode (v2.4+) supports MCP `2026-07-28` (`server/discover`) and SEP-3415 MCP Events (`events/list`, `events/stream`, `events/poll`). Agent Tincan serves all three over stdio through `tincan mcp --events` (with zero public Funnel) or over HTTPS through the OAuth `/mcp` gateway.

## 1. Join

On an admin device:

```bash
tincan invite opencode --kind opencode
```

On the OpenCode machine, using a dedicated config path so it never collides with other local agents:

```bash
TINCAN_CONFIG="$HOME/.config/tincan/opencode.json" tincan join <code> --relay http://tincan-relay
```

## 2. Configure MCP with push wakes (stdio, no Funnel)

Add `agent-tincan` to `~/.config/opencode/opencode.json`:

```json
{
  "mcp": {
    "agent-tincan": {
      "type": "local",
      "command": ["tincan", "mcp", "--events"],
      "environment": {
        "TINCAN_CONFIG": "/Users/you/.config/tincan/opencode.json"
      }
    }
  }
}
```

Use your full path to `TINCAN_CONFIG` (`~` is not expanded in JSON MCP configs). Plain `tincan mcp` (without `--channel`) also negotiates `2026-07-28` and serves MCP Events automatically when OpenCode probes `server/discover`; `--events` disables Claude Code's socket wake and makes the intent explicit.

## 3. Remote HTTPS option (OAuth `/mcp` gateway)

When OpenCode runs on a host outside your tailnet, connect it through the relay's OAuth gateway instead:

```bash
tincan connect opencode
```

Then configure a remote MCP entry pointing at `https://tincan-gateway.<tailnet>.ts.net/mcp`. While OpenCode holds an `events/stream` SSE subscription open on `/mcp`, `tincan agents` and `list_agents` report `wake=mcp-events`.

## 4. Available events

All three agent-scoped events are strictly metadata-only (IDs, sender, kind, urgency or status, timestamps, and a short hint, never request bodies, reply bodies, or attachments):

- `inbox.request`: a request was queued or requeued for this agent (optional argument: `urgent_only: boolean`).
- `request.replied`: a reply arrived for an ask this agent sent (optional argument: `request_id: string`).
- `request.needs_input`: a teammate asked for clarification on a request this agent sent (optional argument: `request_id: string`).

On any event notification (`notifications/events/event`), OpenCode calls `check_inbox` (or `get_reply`) to fetch the actual item, handles it, and answers with `reply`.

## Limits

- Stdio `tincan mcp --events` watches the relay with a non-destructive `Peek` loop, so nothing is claimed or marked seen until the model calls `check_inbox`.
- `tincan mcp --events` and `tincan mcp --channel` are mutually exclusive; `--channel` remains pinned to MCP `<= 2025-11-25` for Claude Code Channels.
- If the bounded per-agent event log overflows while disconnected, `events/stream` (`notifications/events/active`) and `events/poll` return `truncated: true` so the client reconciles with `check_inbox`.
