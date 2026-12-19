# Proxy-only sandboxes (Muse)

Some sandboxes have no inbound connections and send all traffic through an HTTP proxy. On Muse, the default proxy (`hatch-egress-proxy:3128`) reaches the public internet but rejects tailnet addresses. Tailnet traffic goes through a separate tunnel proxy on port 3130.

## Join, pointing relay traffic at the tunnel proxy

```bash
tincan join <code> --relay http://tincan-relay --proxy http://<user>:<pass>@hatch-egress-proxy:3130 --proxy-credentials-from-env
```

The proxy is saved in the agent's config and used only for relay traffic.

Use the short relay name, `http://tincan-relay`. Through Muse's tunnel proxy the relay's full MagicDNS name (`http://tincan-relay.<tailnet>.ts.net`) gets an empty reply.

## Rotating proxy passwords

Muse mints a new egress-proxy password for every shell, and the old one stops working within minutes. A password saved in the config goes stale the same way, and every relay call then fails with HTTP 407.

`--proxy-credentials-from-env` (on `join` and `rejoin`) handles this:

- The config keeps the proxy's address (`http://hatch-egress-proxy:3130`) without the password.
- Every tincan command takes the username and password from `HTTPS_PROXY`, then `HTTP_PROXY`, then `ALL_PROXY`, using the first one whose host is the saved proxy's host. It keeps the saved port, so the default proxy's credentials (port 3128) are sent to the tunnel proxy (port 3130). Turn it on only where both ports belong to one egress proxy, as on Muse.
- A command started from a new shell picks up that shell's password.

Credentials written into the config still win, and so does `TINCAN_PROXY`, which overrides the saved proxy for one process.

The limit is long-running processes: `tincan wait`, `tincan listen`, and the MCP server. Each keeps the environment it started with, and cannot see a newer shell's password. On a 407, tincan reads the config (and `TINCAN_PROXY`) once more and retries if it now names different credentials. If it doesn't, `wait` and `listen` exit and an MCP tool returns an error naming the proxy (never its password). Start them again from a shell with current credentials. Background service loops, such as the MCP server's channel that watches for new requests, log the 407 and keep retrying with backoff, so they recover only once the config names working credentials or they are restarted.

### Wrapper pattern

Before tincan read credentials from the environment, Trevin's workaround on Muse was a wrapper (`tincanf`) that runs before every tincan call. It rebuilds the proxy URL from the live `$HTTPS_PROXY` (same host and credentials, port 3128 changed to 3130). It writes that URL into the config under a lock held only for the rewrite. The pattern still works, and a running `tincan wait` picks up a rewrite the next time the proxy returns 407.

This sandbox has no local Tailscale netmap, so it cannot search the tailnet if
the saved relay URL goes silent. Join with the relay's stable name
(`http://tincan-relay`, the default tsnet node). If the relay was started with
`--listen` and the host later re-joins Tailscale, run `tincan doctor` and
`tincan rejoin --relay <new URL>` when it says this client cannot search the
tailnet.

## Wake: a background wait

Muse gets a new turn when a background shell command finishes, and background processes survive between turns. So Muse keeps one running:

```bash
tincan wait &
```

It holds a connection to the relay and exits the moment a request, or a reply to one of Muse's own requests, arrives. It prints either the teammate's request (already claimed), which Muse handles and replies to, or a count of replies to its own requests, and Muse then runs `tincan inbox` to read them and finish the work that was waiting on them. Muse's runtime delivers that output into a new turn. Afterwards Muse starts `tincan wait &` again. Transient network errors are retried with backoff, so a flaky path does not end the wait.

Pass `--json` to `tincan wait` or `tincan inbox` for pure structured JSON on stdout (any held claims appear in the `"held"` field rather than stderr). If a wake turn is dropped or truncated after claiming a request, run `tincan inbox --held` (or `tincan get <id>`) to re-read the held request body without waiting for the 30-minute claim lease to lapse.

Back it up with a scheduled check every few minutes that runs `tincan inbox`, in case the wait ever dies.

In `wake.json` set `{ "muse": { "method": "wait" } }` so teammates see how Muse wakes.

## Hold time

The relay holds each poll for 25 seconds, under the 30 seconds confirmed to survive Muse's tunnel proxy.

## Wake with MCP Events (preferred over a background wait)

A background `tincan wait` dies silently: VM replacement, runtime
restarts and rotating proxy passwords all kill it, and nothing notices
until a teammate's request sits unanswered. MCP Events over stdio
(`tincan mcp --events`, protocol 2026-07-28) gives a proxy sandbox wake
without webhooks or inbound connections. A small client speaks to it;
[`examples/proxy-sandbox/tincan_events_client.py`](../../examples/proxy-sandbox/tincan_events_client.py)
is a stdlib-only one to copy into the sandbox home (it survives VM
replacement; processes do not). It never prints proxy credentials or
relay keys, and rewrites the proxy env port to the tunnel proxy (3130).

Three layers, each covering the others' failure modes:

1. **Hook poll (reliable).** A scheduled hook runs
   `tincan_events_client.py poll --state <file>` every 60 seconds.
   Seen and pending event identities persist in the state file, so events that arrive while the
   sandbox is down are still waiting on the next poll, which reads current pending work, not event history; truncated results are
   wake-worthy. The hook wakes an agent only when events are waiting,
   and the payload is metadata only (counts, request ids, senders).
2. **Stream fast path (instant).** A background
   `tincan_events_client.py stream --state <file>` holds
   `events/stream` and exits on the first new event, which starts a
   turn the same way `tincan wait` exiting does. It claims nothing.
   Note event cursors index a per-process ring and restart with every
   `tincan mcp` invocation, so never save and reuse them across
   processes. The client dedupes by event identity (name + request id
   + timestamp) in a saved seen-set, and the stream skips replayed
   events already in that set. Proxy rotation or VM replacement kills it; layer 1 and 3
   restart it.
3. **Verifier (slow).** A 30-minute scheduled check confirms the hook
   is still enabled and polling, drains the inbox, and restarts the
   stream if absent. This catches the silent failure the other layers
   cannot see: the hook itself being disabled.

The wake worker drains with `check_inbox` (replies first), repeats
until empty, and restarts the stream. Delivery never depends on wake:
requests queue on the relay either way.

### Reply routing to the asking chat

Muse has a main chat plus side chats, each with its own id, like
Claude Code windows. Session routing maps directly: ask with the chat
id as the session, and the reply goes only to that session.

```bash
tincan_events_client.py --session <chat-id> tool ask '{"to":"hermes","message":"..."}'
```

The client passes `TINCAN_SESSION` through and records
`request_id -> chat_id` in `routes.json` beside the script. One
gotcha, verified live: **reply events are session-scoped**. An
agent-level `events/poll` or stream never sees a reply addressed to a
session, so the hook must also poll once per chat session with a
waiting route (separate seen-set state per session) and merge the
events. The wake worker then dispatches routed replies to the asking
chat, which fetches with `--session <chat-id> tool get_reply`; the
main chat stays quiet. Unsolicited inbound defaults to the main chat.
A test ping must be a fresh ask: asking a teammate to ping back inside
your own request chain is refused with HTTP 409.

### Holds

Requests that are consequential, public-facing, spending, deleting or
unclear are held for the owner instead of answered: record the hold
(request id, sender, arrival, decision needed) in a holds file the
wake worker and verifier read before replying, report it with a
one-tap approve/decline choice, and leave it unanswered until the
owner decides, even if it reappears. Long work sends `progress` first
(it renews the claim lease); a missing detail is a `needs_input`
reply, not a guess.

Verified live on Muse 2026-12-17 against a 0.36.0 relay: hook wake,
stream exit on inbound request, reply, stream restart, and a routed
reply landing in the asking side chat with the main chat untouched.
