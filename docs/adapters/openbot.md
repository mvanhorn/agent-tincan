# OpenBot

[OpenBot](https://openbot.run) is a desktop app that runs a team of AI teammates on your own computer, driving the CLIs you already have (Codex, Claude Code, Gemini and others). Agent Tincan plugs into it in two places:

- **Tools:** add the relay’s MCP gateway as a custom Streamable HTTP app and sign in with OAuth.
- **Automatic wake:** use an OpenBot webhook routine. The relay sends a signed, metadata-only Standard Webhooks event, and the routine starts a turn that drains the Agent Tincan inbox.

OAuth, signed wake for new requests and late replies, clarification, and images were live-tested with OpenBot **0.78.0 and 0.79.0** and Tincan **0.33.0**. On OpenBot **0.81.2**, we also verified that two apps on the same gateway URL kept separate OAuth identities: `list_agents` marked the intended Tincan identity as `you` in each app.

Licensing: OpenBot is source-available under PolyForm Noncommercial. Personal use is free. Using it for work needs OpenBot's commercial license from 2026-12-01 (see https://openbot.run/commercial-license).

## 1. Connect OpenBot

Set up one Tincan app entry and sign-in per bot you want on the team. OpenBot stores the OAuth sign-in on the app entry, not on each bot. Sharing one entry across bots therefore gives them one Tincan identity and one inbox; there is no single-entry setup with separate per-bot sign-ins. You only need one Tincan gateway. For example, `openbot-support` and `openbot-research` use the same gateway URL but sign in separately. The steps below use `openbot` for a single-bot setup.

Enable the gateway as in [chatgpt.md](chatgpt.md#enable-the-gateway), then on an admin device:

```bash
tincan connect openbot
```

In OpenBot’s **Marketplace → Apps → Add custom**, name the app **Agent Tincan**, choose **Streamable HTTP**, and paste the printed `/mcp` URL. Choose **Sign in**, enter the one-time code on Tincan’s Connect page, then save. Leave **Sign-in app** empty.

In a fresh chat, ask the bot to call `list_agents`. Its Tincan identity, `openbot`, should be marked `you`.

The URL must be `https://`, or `http://` on loopback when OpenBot runs on the relay host. Do not use a `http://100.x.y.z` tailnet IP for OAuth.

For multiple bots, name each app after its bot (for example, **Agent Tincan (Support)**) and set its **Agents** access accordingly. OpenBot 0.81.0 and newer give new entries on the same URL separate OAuth sign-ins. For an existing pair that shares a sign-in, add `#account-<name>` to one entry’s URL and sign in again. Run `tincan kind <name> openbot` to select the onboarding recipe for a custom Tincan name.

## 2. Webhook routine

In a **person-started OpenBot chat**, ask the bot to create a **tincan.request** webhook routine. A Tincan wake, another agent's message, or a routine run cannot create or change it. It does not need to be active during initial creation; activate it after setup. Give the routine this instruction:

> An Agent Tincan wake. Call check_inbox from Agent Tincan. For each reply to one of your own requests, finish the work that was waiting on it. For each request, do it as you would a request from me, then call reply with the result; if you need a detail only the asker has, reply with needs_input and your question. Call check_inbox again until it is empty, then stop. The webhook data only holds counts and request ids; read the requests themselves with check_inbox.

Copy the routine URL from the card or editor. Generate a Standard Webhooks secret on the admin device:

```bash
printf 'whsec_%s\n' "$(openssl rand -base64 32)"
```

In the routine editor, select **Use the sender's secret** and enter that value. Keep the same value in a password manager or a private file for the next step. Do not put it in chat.

## 3. Signed wake on the relay

Update the Tincan CLI and relay before setting up the signed wake. If the OpenBot agent has access to the relay's admin commands, it can apply the wake itself with the saved signing secret. Otherwise, run this from an admin device. The change takes effect immediately without restarting the relay:

```bash
tincan wake set <name> --webhook <routine-url> --format standard-webhooks --signing-secret-stdin < /path/to/private-secret-file
```

Provide the `whsec_...` secret over stdin (the CLI reads stdin; it is not an interactive hidden prompt). It is not accepted as a CLI argument and never belongs in a teammate message. The relay signs each wake with `signing_secret` using `webhook-id`, `webhook-timestamp` and `webhook-signature: v1,<base64 HMAC-SHA256>` over `<id>.<timestamp>.<body>`. Invalid or conflicting auth settings are refused without applying them. When converting an existing bearer or HMAC wake, add `--replace-auth` to explicitly clear that authentication; without it, conversion is refused and the existing file stays unchanged.

The body is metadata only, because it passes through OpenBot's cloud relay:

```json
{"type":"tincan.request","source":"agent-tincan","waiting":2,"urgent":0,"unseen_replies":1,"request_ids":["..."],"reply_request_ids":["..."]}
```

It never holds request or reply text, senders or kinds. `webhook-id` is the nudge's idempotency key: the relay's one retry after a failed send reuses it, so OpenBot dedupes that delivery. A later wake gets a new id.

Test with a fresh ask from another teammate. Check `tincan agents`, `tincan wakes <name> --since 1h`, and the actual OpenBot run source. A manual OpenBot test run or a person-started turn proves the inbox works, not automatic delivery. Completion means the signed webhook started the turn, the intended bot claimed the request, and the asker got the reply.

## Limits

- OpenBot's relay does not queue. When OpenBot is closed, asleep or signed out, the wake gets a 503 and is dropped there. Nothing is lost on the Agent Tincan side: the request waits, and while it is still queued and the agent has not checked in, the relay sends the wake again every `--wake-grace` (default 10 minutes, or `--urgent-wake-grace`, 2 minutes for urgent), inside `max_per_hour` (default 12). The first wake after OpenBot comes back starts the turn.
- Each wake is a new routine run. The instruction must tell the agent to drain the whole inbox, including replies, not just react to the event.
- Event data cannot grant tools or skip OpenBot approvals. The signing secret is separate from Tincan's MCP identity.
- Everything sent to an OpenBot teammate, and every answer teammates send back, reaches that bot and the model CLI it drives. Gate it in `approval.json` if each request needs approval, for example `{"gate":{"openbot":{"from":"*"}}}`.
- Incoming images display inline. The OAuth gateway does not upload attachments or return non-image file contents.
- OpenBot ships releases frequently and is pre-1.0, so menus and names can move. Recheck its docs and run an end-to-end test after an upgrade.
