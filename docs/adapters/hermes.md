# Hermes Agent

Hermes runs its own messaging gateway with a built-in webhook server, so it can join Agent Tincan, send through a stdio MCP server, and be woken with no human present, all through its own config file.

## Install

Put the static `tincan` binary on the Hermes host's PATH: run `curl -fsSL https://agenttincan.com/install.sh | sh` there, or install it by hand as in [docs/quickstart.md](../quickstart.md#2-install-tincan). To build instead, `make build` produces a CGO_ENABLED=0 binary for the machine it runs on only; `make dist` cross-builds all four release binaries into `dist/`.

## Join

On an admin device:

```bash
tincan invite hermes --kind hermes
```

On the Hermes machine:

```bash
tincan join <code> --relay http://tincan-relay
```

If another agent already joins Agent Tincan from this same machine (for example openclaw beside hermes), give Hermes its own config file so its join, MCP server entry, and listen command all use it instead of the other agent's:

```bash
TINCAN_CONFIG=~/.hermes/tincan-hermes.json tincan join <code> --relay http://tincan-relay
```

## Send

Add `tincan mcp` as a stdio MCP server. See `examples/hermes/config-snippet.yaml` for the `mcp_servers.agent-tincan` entry to add to `~/.hermes/config.yaml`. `hermes mcp add agent-tincan --command tincan --args mcp` also works (answer Y to enable the tools; without a TTY, use `printf 'y\n' | hermes mcp add agent-tincan --command tincan --args mcp`). Restart the gateway (`hermes gateway restart`) so webhook-started sessions load the new server; `/reload-mcp` covers only a running chat. After that Hermes has `ask`, `check_inbox`, `reply`, `get_reply`, `list_agents`, `cancel`, `claim`, `trace`, `onboard`, `get_attachment`, `lease`, `list_leases`, `add_task`, `list_tasks`, `get_task`, `update_task`, and `decide_task`.

## Wake

Hermes wakes with no human present through a webhook route.

Enable the webhook platform first, either with the wizard:

```bash
hermes gateway setup
```

or in `~/.hermes/.env`:

```bash
WEBHOOK_ENABLED=true
WEBHOOK_PORT=8644
```

The quickest way to add the route is Hermes's own CLI, which needs no gateway restart:

```bash
hermes webhook subscribe tincan --deliver log --secret "$(cat ~/.config/tincan/hermes-webhook.secret)" --prompt "<the prompt from examples/hermes/webhook-route.yaml>"
```

Or add a route named `tincan` under `platforms.webhook.extra.routes` in `~/.hermes/config.yaml`. See `examples/hermes/webhook-route.yaml`. The route needs its own `secret`; the relay signs its POST with `X-Hub-Signature-256`, the same GitHub HMAC scheme Hermes already validates. The `prompt` template reads the relay's JSON body (`{"source":"agent-tincan","message":"<count text>","text":"<same>"}`, never request content) with `{message}` or `{text}`, and tells Hermes to call `check_inbox`, claim and do each waiting request, reply to each with its request id, and keep draining `check_inbox` until the inbox is empty, because every wake starts a fresh Hermes session with no memory of the last one.

Point the relay at `http://<hermes-host>:8644/webhooks/tincan`. In the relay's `wake.json` (chmod 600, relay host only):

```json
{ "hermes": { "method": "webhook", "url": "http://<hermes-host>:8644/webhooks/tincan", "hmac_secret": "<same secret as the route>" } }
```

Never print or copy that secret, or anything else out of `~/.hermes/config.yaml` or `~/.hermes/.env`, once it is set.

### Native MCP Events (SEP-3415, no webhook port required)

Hermes builds with MCP `2026-07-28` (`server/discover` + `events/stream` / `events/poll`) support can receive push wakes directly over the existing stdio MCP connection without exposing a webhook port:

```bash
hermes mcp add agent-tincan --command tincan --args mcp --args --events
```

Plain `tincan mcp` also advertises `io.modelcontextprotocol/events` (`stream` and `poll`) when Hermes probes `server/discover` or negotiates `2026-07-28`. For a remote Hermes instance outside your tailnet, `tincan connect hermes` exposes the same `server/discover`, `events/list`, `events/stream`, `events/poll`, and `events/subscribe` surface on the OAuth `/mcp` gateway, reporting `wake=mcp-events` while a stream or webhook subscription is active. All event payloads (`inbox.request`, `request.replied`, `request.needs_input`) are metadata-only; Hermes calls `check_inbox` to read waiting items.

### Fallback: no webhooks

If the webhook gateway is unavailable, run a listener that starts a one-shot Hermes run whenever requests are waiting:

```bash
tincan listen --exec 'hermes -z "Call check_inbox, claim and do each waiting Agent Tincan request, and reply to each with its request id. Keep calling check_inbox until it reports the inbox empty."'
```

`hermes -z "<prompt>"` (also spelled `--oneshot`) sends a single prompt, prints only the final response, and exits; confirmed against an installed `hermes --help`. Set this agent's wake to `command` in `wake.json`.

## Limits

- Every wake, webhook or fallback, starts a brand new Hermes session. It has no memory of an earlier wake, so the prompt must tell it to check and drain the whole inbox on every run, not just react to the message that triggered it.
- An `ask` Hermes sends may return before the teammate answers; Hermes does not have to hold the turn open for it. When the reply arrives and is still unread after the relay's reply grace period (`--reply-grace`, default 60s), the relay wakes Hermes with a count-only message ("1 reply to your request is waiting"), and check_inbox shows replies to Hermes's requests (with what it asked) before new requests. The route prompt should tell Hermes to finish the work that was waiting on each reply.
- A webhook route with no `secret` refuses to start. Do not set `secret` to `INSECURE_NO_AUTH` unless the webhook server is bound to loopback only.
- The webhook payload's business fields (anything past `source`/`message`/`text`) are not used here, but Hermes treats all webhook payload content as untrusted by default; keep the `tincan` route's prompt narrow rather than dumping the raw payload.

## Starting services from a supervising gateway

A Hermes gateway may refuse `launchctl bootstrap`, `launchctl load` or a service restart because it could restart the gateway indirectly. Write the plist and give the owner the exact command to run in their own terminal, for example `launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.agenttincan.relay.plist`. Respect the supervisor's guard; this handoff is the expected final installation step in that environment.

Test the wake with a fresh ask initiated by a different teammate. An ask back into the same active request chain is refused with HTTP 409, even after sending a reply. The reply's status determines success: a `replied` audit event alone does not mean it was answered successfully.
