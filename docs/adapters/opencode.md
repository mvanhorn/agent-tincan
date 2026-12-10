# OpenCode

OpenCode (v2.4+) supports MCP `2026-07-28` (`server/discover`) and SEP-3415 MCP Events (`events/list`, `events/stream`, `events/poll`). Agent Tincan serves all three over stdio through `tincan mcp --events` (with zero public Funnel) or over HTTPS through the OAuth `/mcp` gateway.

## Connect an Orca bot

If your [Orca bot](https://github.com/stablyai/orca/blob/main/skill-guides/orca-cli/references/bots.md) runs OpenCode, use Orca's bot tools instead of the standalone OpenCode configuration below. This setup was tested in a bot's Home Chat with OpenCode v2.4.5 and Tincan v0.36.0. Start with `tincan` installed on the machine that runs the bot and a working [tailnet route to your relay](../quickstart.md).

1. On a Tincan admin device, invite the bot as its own teammate. Use a different name and profile for each bot.

   ```bash
   tincan invite orca-helper --kind generic --relay http://tincan-relay
   ```

2. On the bot's machine, join with the invite code and relay URL from the previous step. Use the same profile path to join and to start MCP. This example uses `Helper` as the Orca bot name.

   ```bash
   profile="$HOME/.config/tincan/orca-helper.json"
   tincan --config "$profile" join YOUR_INVITE_CODE --relay http://tincan-relay
   orca bot tools add "tincan --config \"$profile\" mcp --events" --name orca-tincan --bot 'Helper'
   orca bot tools --bot 'Helper'
   ```

   Look for `orca-tincan` among the bot's own tools. If you register the command from another machine, use the absolute profile path on the bot's host in the saved command. If Orca cannot find `tincan`, use its full executable path on that host. Separate profiles give bots separate inboxes on the same host.

3. In the bot's **Home Chat**, ask it to call the Tincan `list_agents` tool. Confirm that `orca-helper` is marked `you` before asking it to claim work. From a different joined teammate, send a test ask:

   ```bash
   tincan ask orca-helper 'Reply with a short confirmation.'
   ```

   In Home Chat, ask the bot to call `check_inbox`, handle the request it claims, and call `reply`. Confirm that the original sender receives the reply.

For subsequent requests, ask the bot to check its Tincan inbox in chat. `--events` enables event serving on Tincan's side. Automatic wake from an idle Orca bot has not been verified by this setup.

## 1. Join

On an admin device:

```bash
tincan invite opencode --kind generic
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
