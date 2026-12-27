# Orca bots

An [Orca bot](https://github.com/stablyai/orca/blob/main/skill-guides/orca-cli/references/bots.md) can be a Tincan teammate independently of its chat runtime. Tincan runs on the bot host and uses the bot's own profile. The default wake is a webhook into a fixed Home Chat. The optional local bridge uses the Orca CLI to address existing chats.

## Join and connect the bot

1. Install Tincan on the Orca host and verify it can reach your [private relay](../quickstart.md). On an admin device, run `tincan invite orca-helper --kind orca --relay <relay-url>`. On the bot host, use the invite before it expires:

   ```sh
   profile="$HOME/.config/tincan/orca-helper.json"
   tincan --config "$profile" join <code> --relay <relay-url>
   ```

   For an older relay that does not recognise `orca`, invite without `--kind` and use `tincan onboard --section agents --kind orca-helper=orca` on the new client. If the bot has already joined, use `tincan kind orca-helper orca` on a current relay.
2. Add a stdio tool in Orca using the bot's tools, with the same absolute profile path. Use the absolute binary path if Orca's launcher cannot find `tincan`.

   ```sh
   orca bot tools add "tincan --config \"$profile\" mcp --wake-socket=false --no-project" --name orca-tincan --bot Helper
   orca bot tools --bot Helper
   ```

3. From the bot's Home Chat, call `list_agents` and confirm `orca-helper` is marked `you`. Paste the bot's standing instructions from `tincan onboard --section agents`. Leave standalone runtime tool settings alone; other teammates keep their own profiles.

## Default: wake one Home Chat with a webhook

Create an Orca bot automation with a `webhook.call` trigger and the existing Home Chat as its fixed destination. Use a fixed prompt such as “Call the Agent Tincan check_inbox tool, handle each claimed request, and reply on its request ID.” Do not interpolate webhook fields into the prompt. Copy the private key-in-URL hook from Orca and configure it as the teammate's `webhook` wake on the relay (see [wake settings](../../README.md#configure-a-webhook-wake)). Keep the URL out of chat and logs. After replacing the fixed chat, update its hook target in Orca.

From a different teammate, send a plain `tincan ask orca-helper 'Reply with a short confirmation.'`. Check webhook acceptance, an Orca-visible Home Chat turn, and the recorded reply separately. The webhook setup has been exercised with OpenCode 2.4.5 in Orca.

## Optional: route to linked chats on the Orca host

Use a current relay and a local Orca CLI that supports `bot chats --all --json`, `agent send` and `agent wait`. The bridge requires the relay's read-only routing lookup. It lets the bridge choose a chat without opening the request. Use `--orca-bin` if the executable is not available as `orca-ide` on the service path or in `ORCA_CLI_COMMAND`.

1. Give this teammate the relay wake `{"method":"wait"}` in `wake.json`, with no wake or agent fallback. Update its Orca tool command to add `--exact-claims`. Use one wake path for this profile: disable its fixed webhook and any event-triggered prompts before starting the bridge. Its chats claim a named request instead of draining a shared inbox.
2. Find the stable local bot ID with `orca bot list --json`, and the desired existing chat IDs with `orca bot chats --bot "$bot" --json`. Run the bridge on that Orca host as the account that runs Orca:

   ```sh
   tincan --config "$profile" orca serve --bot "$bot" --link "$chat"
   tincan orca chats --bot "$bot" --link "$chat"
   ```

   Repeat `--link` for each chat you opt in. The listing shows the current owner Home Chat and matching links locally. Add `--titles` if you want their titles. Open means Orca lists a chat as reachable, independent of whether a turn is running. Share only the addresses you want teammates to use.
3. An unqualified ask looks up the owner's current Home Chat at delivery. For an exact chat use `tincan ask orca-helper --project "orca.$chat" 'Reply with a short confirmation.'` (or the same `project` value on the `ask` tool). A missing, ambiguous, closed or unlinked target does not fall back to the Home Chat or another chat. The notice has the request ID and claim instructions. A guest cannot use a link to wake an existing side chat.

### Return a late reply to the asking chat

From an Orca bot chat shell, run `tincan --config "$profile" orca ask --bot "$bot" <teammate> '<message>'`. The Orca host must identify one open calling chat with `bot chats`; an unrelated shell or shared MCP process without caller context cannot set an origin. An ordinary `ask` tool call still works, but this bridge does not infer a chat for its late reply. Use `get_reply` or `tincan get <request-id>` to retrieve it.

An inline reply is returned normally. A later reply wakes the saved chat with only its Tincan request ID. If that chat no longer accepts delivery, the reply remains retrievable in Tincan. The profile's local bridge state prevents duplicate wake attempts after a restart. An unconfirmed CLI send is not sent again as a new turn, because the first send might have been admitted. This is local routing within one joined identity, not a permissions boundary between chats.

Use `tincan --config "$profile" orca doctor --bot "$bot"` for identity and chat discovery. Use `--receipt` with the bridge's logged Orca receipt to check the turn, and `--request` with the Tincan request ID to check relay settlement. Reading an outbound result by ID marks it seen. If you do not have a receipt, check the intended Orca chat and retrieve the request in Tincan before asking again.

MCP Events can report that a request or reply arrived. That alone does not establish that Orca started a turn in the intended chat. This adapter uses the fixed webhook or the local CLI for wake delivery.
