# T3 Code (`t3-code`)

T3 Code can join your Agent Tincan team as a two-way teammate (`tincan t3 serve`). It bridges the Agent Tincan relay and T3 Code's external `/mcp` server using T3 Code's tools and SEP-3415 MCP Events (`events/stream` with `events/poll` catch-up).

Verified live against T3 Code Nightly `0.1.13-nightly.20261125.5258`.

## What it does

1. Normal-mode dispatched coding work with stacked headers: any teammate on your tailnet can ask `t3` to run a task. The bridge launches a real T3 Code thread with `runtimeMode: "full-access"` (normal mode, configurable via `--runtime-mode`), `generateTitle: true` for clean auto-generated titles, optional git worktree isolation (`worktree:`), provider/model/effort selection (`provider:`, `model:`, `effort:`), and `mode: plan|default`. It uploads any Tincan attachments, posts a progress note with the thread link, and replies when `thread.run_settled` fires.
2. Full thread orchestration from any teammate: teammates can list and search T3 threads (`threads`, `find`), list projects and enabled models (`projects`, `models`), switch an existing thread's provider, model, or effort level mid-conversation (`switch`), steer a running turn or queue a follow-up (`steer`, `queue`), interrupt a running turn (`stop`), fork an existing thread into a second model for a cross-model review (`fork`), and organize threads (`settle`, `unsettle`, `archive`, `unarchive`, `pin`, `unpin`, `snooze`, `unsnooze`).
3. Mid-run questions vs permission prompts: when a dispatched thread emits `thread.needs_input` for an answerable user question (`t3_pending_request` `list`), the bridge relays it via Tincan `needs_input` and forwards the asker's `tincan answer` back via `t3_pending_request` `respond`. T3 permission and approval prompts are never approved over Agent Tincan; the bridge notes that owner approval is required directly in T3 Code and waits for `thread.input_resolved`.
4. Opt-in interactive thread babysitting: you (`tincan t3 watch <thread-url-or-id> --notify <agent>`) or a teammate (`tincan ask t3 "watch <thread-url-or-id>"`) can subscribe an existing interactive T3 thread to notify on `thread.run_settled`, `thread.needs_input`, and `pr.watch_wake`. If the thread already settled before the watch started, the bridge answers right away.
5. Universal outbound from every T3 provider with late-reply wakeup: `tincan t3 install` wires `agent-tincan` (`tincan mcp` pinned to `t3.json`) into T3 Code's unconfigured providers (T3-isolated Antigravity profiles under `~/.t3/userdata/providers/antigravity/*/config/mcp_config.json`, Claude custom `homePath`s from `~/.t3/userdata/settings.json`, OpenCode `~/.config/opencode/opencode.json`, and Codex `~/.codex/config.toml`). Existing standalone `agent-tincan` entries (such as `claude-code` in `~/.claude.json` or `codex` in `~/.codex/config.toml`) are left untouched unless you pass `--override-shared`. When ANY local teammate runs inside a T3 thread (`T3CODE_THREAD_ID` in the environment) and sends an ask that does not answer inline, `tincan mcp` and `tincan ask` record the route in `t3-routes.json`, and `tincan t3 serve` delivers the late reply directly back into that exact T3 thread (with a `Re: "..."` prompt snippet) without touching the standalone agent's own inbox. Inside T3 threads, `tincan mcp` also injects short T3-aware instructions so the model knows late replies wake the thread automatically.

## Setup

Upgrade the relay to v0.34.0 or later first so it accepts the `t3-code` kind.

1. Invite the `t3` teammate from an admin device:

```bash
tincan invite t3 --kind t3-code
```

2. Join on the machine running T3 Code, with its own config:

```bash
TINCAN_CONFIG=~/.config/tincan/t3.json tincan join <code> --relay http://tincan-relay
```

3. Authorize Agent Tincan against T3 Code's `/mcp` server:

```bash
tincan t3 auth --full-access --config ~/.config/tincan/t3.json
```

This runs OAuth 2.1 PKCE (with a 15-minute approval window) against T3 Code's local origin (discovered from `~/.t3/userdata/server-runtime.json`, or pass `--t3-url https://<host>` for a remote T3 host), opens T3 Code's approval page so you can choose `Full access`, verifies `events/list` and `orchestrator_capabilities`, and saves the bearer token (plus detected `runtime_mode_ceiling`) at mode `0600` in `~/.config/tincan/t3-auth.json`. Passing `--full-access` (or `--yolo`, or `--require-mode <mode>`) fails non-zero without overwriting credentials if T3 Code clamped the token below the requested level. After saving, `tincan t3 auth` automatically restarts a running local `com.agenttincan.t3` / `tincan-t3.service` daemon (pass `--no-restart` to skip), and `tincan t3 serve` also hot-reloads `t3-auth.json` if updated on disk.

When T3 Code is installed locally, `tincan t3 auth` also runs T3's local `auth pairing create` command and prints a fresh sign-in code right below the approval URL in case your browser asks to pair first.

To approve from another device on your tailnet (for example when T3 Code is exposed over Tailscale Serve), pass `--remote-approve`. T3 Code takes a plain http callback on loopback only, so the callback listener stays on `127.0.0.1`, no local browser opens, and `tincan` prints an `ssh -N -L ...` command. Run it on the computer with the browser, leave it running, then open the approval URL there. A phone cannot forward the port, so approve from a computer. `--listen-host <ip>` binds the listener elsewhere, but T3 Code refuses a plain http callback on any other address.

For headless setups with an existing `0600` bearer token file, pass `--token-file <path>`. Note that T3 CLI-issued `mcp-client` tokens are clamped by T3 Code to `approval-required` (`Supervised`); use browser OAuth and pick `Full access` so dispatched threads run in normal mode.

4. Wire T3's providers and install the background service:

```bash
tincan t3 install --config ~/.config/tincan/t3.json --notify-expiry <teammate> --start
```

On macOS this writes `~/Library/LaunchAgents/com.agenttincan.t3.plist` (logging to `~/Library/Logs/tincan-t3.log`) and loads it. On Linux it writes `~/.config/systemd/user/tincan-t3.service`. Pass `--wire-providers=false` to skip editing provider MCP configs, or `--override-shared` to repoint shared `~/.claude.json` / `~/.codex/config.toml` entries to `t3.json`.

Runtime mode, expiry alerts, and model selection flags on `tincan t3 install` and `tincan t3 serve`:

- `--runtime-mode <mode>`: default T3 `runtimeMode` for launched threads (`full-access`/`yolo`, `auto`, `auto-accept-edits`, `approval-required`/`supervised`, or `inherit`; defaults to `full-access`). Pass `--yolo` as shorthand for `--runtime-mode full-access`. Guest asks are always hard-clamped to Scratch + `approval-required` regardless of the bridge's token ceiling or `--runtime-mode`.
- `--notify-expiry <agent>`: Agent Tincan teammate notified once per day when `t3-auth.json` is within 5 days of expiry. If T3 Code ever issues an OAuth `refresh_token`, the bridge rotates credentials automatically within 24 hours of expiry before alerting.
- `--default-project <name>`: default T3 project title or folder basename for asks without a project header or `--project`.
- `--default-provider <id-or-driver>`: default T3 provider instance ID (such as `claude-gmail` or `claudeAgent`, matched first) or driver kind (`claudeAgent`, `codex`, `antigravity`, `opencode`).
- `--default-model <id-or-alias>`: default T3 model ID or friendly alias for launched threads. When omitted on Scratch or a project without `defaultModelSelection`, `tincan t3 serve` queries `orchestrator_capabilities` and picks the first enabled provider and model (`claudeAgent`, then `codex`, `antigravity`, `opencode`, or any other enabled provider).

```bash
tincan t3 install --config ~/.config/tincan/t3.json --runtime-mode full-access --notify-expiry <teammate> --default-provider claudeAgent --default-model claude-sonnet-5-5 --start
tincan t3 serve --config ~/.config/tincan/t3.json --default-provider codex --default-model gpt-6.2-sol
```

5. Check everything with:

```bash
tincan t3 doctor --config ~/.config/tincan/t3.json
```

`tincan t3 doctor` checks the relay, `t3-auth.json` validity and expiry, the token's `t3 mode ceiling`, SEP-3415 `events/list` + `events/stream`, service status, saved bridge state, and every discovered T3 provider.

The mode ceiling check reads the live ceiling from `orchestrator_capabilities`, says whether `t3-auth.json` records it, and compares it with the mode the bridge's threads run in (the LaunchAgent's `--runtime-mode`, else `full-access`). When the ceiling is lower, T3 Code refuses every send into those threads with `runtime_mode_escalation_denied`, and doctor warns with the fix: run `tincan t3 auth --full-access --config <t3.json>` and choose Full access on T3 Code's approval page. Tokens issued before v0.35 never saved `runtime_mode_ceiling`; `tincan t3 serve` now records it on start and logs a warning when it is too low.

### Late-reply delivery failures

When T3 Code rejects a late reply, the bridge sorts the error:

- Permanent (`runtime_mode_escalation_denied`, `permission_denied`, and other refusals a retry cannot fix): the bridge stops trying that route, logs one line with the fix, and forwards the reply to the asking teammate's Tincan inbox as a notify so it is not lost. A reply to the bridge's own ask is acked and logged with its request id (`tincan get <id>`).
- Thread gone: the reply is acked and dropped, as before.
- Anything else: retried with exponential backoff from 5 seconds up to 10 minutes. The failure line logs on the first failure and then at most once every 10 minutes per reply.

6. On the relay host, set `t3` to `{"method": "wait"}` in `wake.json` (no secret fields).

## Directives

Teammates can address `t3` with plain prompts (launches a new T3 thread), stacked launch headers, or deterministic single-line directives.

### Stacked launch headers

Put one or more header lines at the top of a launch prompt (in any order, separated by a blank line or directly before the prompt body):

- `project: <name>`: match a T3 project by ID, title, or workspace folder basename (`--project <name>` on `tincan ask` works the same way).
- `worktree: <true|branch> [from <base>]`: launch the thread in a fresh git worktree (`worktree: true` lets T3 pick a branch, or name `<branch>` and optional `from <base>`). Requires a project (cannot combine with Scratch).
- `provider: <instance-or-driver>`: pick an exact T3 provider instance ID (`claude-gmail`, `claudeAgent`) or driver (`codex`, `antigravity`, `opencode`).
- `model: <id-or-alias>`: pick a model ID or friendly alias (`opus`, `sonnet`, `haiku`, `codex`, `astra`, `sol`, `gemini`, `neon`, `flash`, `deepseek`) or substring across enabled providers.
- `effort: <low|medium|high|max>`: auto-mapped to each provider's native option (`effort` for Claude, `reasoningEffort` for Codex, `thought_level` for Antigravity, `variant` for OpenCode).
- `mode: <plan|full-access|yolo|auto|auto-accept-edits|approval-required>`: sets T3 `interactionMode` (`plan`) or per-thread `runtimeMode` (`full-access`/`normal`/`yolo`, `auto`, `auto-accept-edits`, `approval-required`/`supervised`).

Example:

```text
project: agent-tincan
worktree: feat/clean-logs from origin/main
model: codex
effort: high
mode: plan

Audit the bridge logging and propose a cleanup plan.
```

### Thread inspection and orchestration directives

Every directive below accepts raw thread IDs, `https://app.t3.codes/threads/<env>/<id>`, or `t3-thread://` links.

- `threads [project] [running]`: list recent T3 threads (optionally filtered to a project or only running/active threads).
- `find <query>` (or `search <query>`): search active T3 threads by title, branch, PR, project, or message text.
- `projects`: list configured T3 projects and their workspace paths.
- `models`: list enabled T3 providers, models, effort options, and the token's live mode ceiling.
- `status <thread>`: read the thread's current status, pending request count, and latest assistant message.
- `watch <thread> [note]`: opt an existing T3 thread into notifications on settle, input, or PR watch wake.
- `unwatch <thread>`: remove your watches on that thread.
- `switch <thread> to <provider-or-model> [effort <level>]`: switch an existing thread's provider, model, or effort level mid-conversation without restarting it.
- `thread: <thread>` (followed by message) or `send <thread>: <message>`: send a follow-up message into an existing T3 thread and reply when that turn settles (optional `provider:` / `model:` / `effort:` headers can be stacked with `thread:` to switch before sending).
- `steer <thread>: <message>`: steer a currently running turn mid-flight (`mode: "steer"`).
- `queue <thread>: <message>`: queue a follow-up turn behind the current turn (`mode: "queue"`).
- `stop <thread>` (or `interrupt <thread>`): interrupt a running turn on an existing T3 thread.
- `fork <thread> [to <provider-or-model>] [effort <level>]: <prompt>`: fork an existing thread's context into a new thread (optionally switching to another model for a cross-model second opinion) and run `<prompt>` there.
- `settle <thread>`, `unsettle <thread>`, `archive <thread>`, `unarchive <thread>`, `pin <thread>`, `unpin <thread>`, `snooze <thread> [duration]` (e.g. `2h`, default `1h`), `unsnooze <thread>`: organize T3 threads.

## Shell commands

- `tincan t3 auth [--config <path>] [--t3-url <url>] [--listen-host <ip>] [--remote-approve] [--no-browser] [--token-file <path>] [--full-access|--yolo|--require-mode <mode>] [--no-restart]`
- `tincan t3 serve [--config <path>] [--t3-url <url>] [--default-project <name>] [--default-provider <id>] [--default-model <id>] [--runtime-mode <mode>|--yolo] [--notify-expiry <agent>]`
- `tincan t3 install [--config <path>] [--runtime-mode <mode>|--yolo] [--notify-expiry <agent>] [--default-project <name>] [--default-provider <id>] [--default-model <id>] [--wire-providers=true] [--override-shared] [--start]`
- `tincan t3 threads [--project <name>] [--running] [--limit <n>] [--json]`
- `tincan t3 models [--json]`
- `tincan t3 switch <thread-id-or-url> [--provider <p>] [--model <m>] [--effort <e>]`
- `tincan t3 watch <thread-id-or-url> --notify <agent> [--events settled,needs_input,pr_watch] [--note "..."] [--once]`
- `tincan t3 unwatch <thread-id-or-url> [--notify <agent>]`
- `tincan t3 doctor [--json]`

## Trust and limits

- Credentials: `~/.config/tincan/t3-auth.json` is stored `0600` in a `0700` directory and is never logged, printed by `doctor`, or included in error text. Outbound HTTP to T3 Code refuses redirects and requires `https://` for any non-loopback `--t3-url`.
- Permission prompts: `tincan t3 serve` never approves T3 tool or permission prompts over Agent Tincan.
- Guests: requests marked `FromGuest` are declined on every directive that reads or mutates existing threads, projects, or models (`threads`, `find`, `projects`, `models`, `status`, `watch`, `unwatch`, `switch`, `thread:`/`send`, `steer`, `queue`, `stop`, `fork`, `settle`/`archive`/`pin`/`snooze`) with zero T3 calls. Ordinary guest asks launch isolated Scratch threads clamped to `approval-required` with Tincan's guest framing.
- External route polling: when `tincan t3 serve` polls late replies for standalone teammates (`claude-code`, `codex`) running inside T3 threads, it only reads configs inside the same directory as `t3-routes.json` and calls `Get(request_id, 0)` on the exact recorded request IDs, never `Poll` on their inbox.
- Laptop sleep: if T3 Code runs on a laptop that sleeps overnight, both T3 threads and `tincan t3 serve` pause until the machine wakes (saved SEP-3415 cursors catch up via `events/poll` on wake). For unattended overnight runs, keep the Mac awake or point `--t3-url` at an always-on T3 host.
- Token expiry: T3 Code MCP OAuth sessions live 30 days today (`authorization_code` only, no `refresh_token` yet). `tincan t3 serve` supports automatic `refresh_token` rotation as soon as T3 Code enables it, notifies `--notify-expiry <agent>` once per day starting 5 days before expiry, and `tincan t3 doctor` warns within 72 hours.
