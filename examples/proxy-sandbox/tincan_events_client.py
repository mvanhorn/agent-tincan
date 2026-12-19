#!/usr/bin/env python3
"""MCP Events client for Agent Tincan in a proxy sandbox (e.g. Muse).

Speaks JSON-RPC over stdio to `tincan mcp --events`. No webhook, no
inbound connection: poll is one-shot deduped by a saved seen-set (event
cursors are per-MCP-process, never reuse them across invocations), stream holds
events/stream and exits on the first event so the runtime can wake an
agent. Metadata only; request bodies are read later with check_inbox.

Usage:
  tincan_events_client.py poll --state <file> [--dry-run]
  tincan_events_client.py stream [--timeout <secs>]
  tincan_events_client.py [--session <chat-id>] tool <name> [json-args]
  tincan_events_client.py routes [--routes <file>]

Session routing: --session (or TINCAN_SESSION) is passed to tincan as
its session id, so replies go only to that session. An ask made with a
session records request_id -> session in the routes file
(TINCAN_ROUTES, default routes.json beside this script) so a wake
worker can dispatch the reply to the asking chat.

Environment:
  TINCAN_BIN          path to tincan binary (default ~/.local/bin/tincan)
  TINCAN_PROXY_PORT   tunnel proxy port to rewrite proxy env to (default 3130;
                      set empty to leave proxy env untouched)

Exit codes: 0 ok/event, 2 stream heartbeat timeout, 1 error.
Never prints proxy credentials or relay keys.
"""
import argparse
import fcntl
import json
import os
import re
import select
import subprocess
import sys
import time
from urllib.parse import urlparse, urlunparse

EVENTS = ["inbox.request", "request.replied", "request.needs_input"]
PROTOCOL = "2026-07-28"


def proxy_env():
    env = dict(os.environ)
    port = os.environ.get("TINCAN_PROXY_PORT", "3130")
    if not port:
        return env
    for key in list(env):
        if key.lower().endswith("_proxy") and env[key]:
            p = urlparse(env[key])
            if not p.hostname:
                continue
            auth = f"{p.username}:{p.password}@" if p.username else ""
            env[key] = urlunparse(p._replace(netloc=f"{auth}{p.hostname}:{port}"))
    return env


class Mcp:
    def __init__(self, session="main"):
        binary = os.environ.get(
            "TINCAN_BIN", os.path.expanduser("~/.local/bin/tincan"))
        env = proxy_env()
        # Unset session makes tincan mint a fresh one per process, which
        # hides replies from later invocations; default to a stable one.
        env["TINCAN_SESSION"] = session or "main"
        self.proc = subprocess.Popen(
            [binary, "mcp", "--events"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL, env=env)  # undrained pipe would block tincan's peek logger
        self.buf = b""
        self.next_id = 1
        self.notifications = []

    def send(self, obj):
        self.proc.stdin.write((json.dumps(obj) + "\n").encode())
        self.proc.stdin.flush()

    def read_line(self, timeout):
        # Raw fd reads with our own line buffer: buffered text IO can hold
        # a complete line that select() cannot see.
        end = time.time() + timeout
        while True:
            if b"\n" in self.buf:
                line, self.buf = self.buf.split(b"\n", 1)
                if line.strip():
                    return json.loads(line)
                continue
            remaining = end - time.time()
            if remaining <= 0:
                raise TimeoutError("timed out waiting for tincan mcp")
            ready, _, _ = select.select(
                [self.proc.stdout], [], [], remaining)
            if ready:
                chunk = os.read(self.proc.stdout.fileno(), 65536)
                if not chunk:
                    raise RuntimeError("tincan mcp closed stdout: " +
"see tincan doctor")
                self.buf += chunk

    def request(self, method, params=None, timeout=20):
        rid = self.next_id
        self.next_id += 1
        self.send({"jsonrpc": "2.0", "id": rid, "method": method,
                   "params": params or {}})
        while True:
            msg = self.read_line(timeout)
            if msg.get("id") == rid:
                if "error" in msg:
                    raise RuntimeError(f"{method} error: {msg['error']}")
                return msg.get("result", {})
            self.notifications.append(msg)

    def initialize(self):
        result = self.request("initialize", {
            "protocolVersion": PROTOCOL,
            "capabilities": {},
            "clientInfo": {"name": "muse-tincan-events", "version": "0.3.0"},
        })
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
        return result

    def close(self):
        try:
            self.proc.terminate()
            self.proc.wait(timeout=5)
        except Exception:
            self.proc.kill()


def load_state(path):
    try:
        with open(path) as f:
            return json.load(f)
    except (FileNotFoundError, json.JSONDecodeError):
        return {"cursors": {}}


def save_state(path, state):
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    tmp = f"{path}.tmp.{os.getpid()}"
    with open(tmp, "w") as f:
        json.dump(state, f, indent=2)
        f.write("\n")
    os.replace(tmp, path)


def event_key(name, event):
    data = event.get("data", event) if isinstance(event, dict) else {}
    # updated_at distinguishes clarification rounds; rev distinguishes
    # requeues of the same request (queued_at stays the original send).
    return "|".join([name, str(data.get("request_id", "")),
                     str(data.get("replied_at") or data.get("updated_at")
                         or data.get("queued_at")
                         or data.get("status", "")),
                     str(data.get("rev", ""))])


def revless_inbox_key(key):
    # Older relays leave rev zero or absent, so the key cannot tell a
    # requeue from the first send of the same request.
    return (key.startswith("inbox.request|")
            and key.rsplit("|", 1)[1] in ("", "0"))


def cmd_poll(args):
    state = load_state(args.state)
    seen = state.setdefault("seen", [])
    pending = state.setdefault("pending", [])
    # State from an older client may hold rev-less inbox keys in seen;
    # they cannot prove a wake was consumed, so drop them.
    seen[:] = [k for k in seen if not revless_inbox_key(k)]
    mcp = Mcp(session=args.session or os.environ.get('TINCAN_SESSION',''))
    found = []
    current = set()
    try:
        mcp.initialize()
        for name in EVENTS:
            # No cursor: cursors index a per-process ring and restart
            # every invocation. Dedupe by event identity instead.
            result = mcp.request("events/poll", {"name": name})
            for event in result.get("events", []):
                key = event_key(name, event)
                current.add(key)
                if key not in seen:
                    # Pending, not seen: repeat the wake until the event
                    # leaves the waiting set, so a dropped wake retries.
                    if key not in pending:
                        pending.append(key)
                    found.append({"name": name, "event": event})
            if result.get("truncated"):
                found.append({"name": name, "event": {"truncated": True}})
    finally:
        mcp.close()
    for key in list(pending):
        if key not in current:
            pending.remove(key)
            # A rev-less inbox key must never retire to seen: the same
            # key returns when a claim lapses, and that requeue must wake.
            if key not in seen and not revless_inbox_key(key):
                seen.append(key)
    state["seen"] = seen[-500:]
    state["pending"] = pending[-500:]
    if not args.dry_run:
        state["last_poll_at"] = time.strftime("%Y-%m-%dT%H:%M:%S%z")
        save_state(args.state, state)
    print(json.dumps({"events": found, "count": len(found),
                      "dry_run": bool(args.dry_run)}))
    return 0


def cmd_stream(args):
    seen = set()
    if args.state:
        seen = {k for k in load_state(args.state).get("seen", [])
                if not revless_inbox_key(k)}
    mcp = Mcp(session=args.session or os.environ.get('TINCAN_SESSION',''))
    try:
        mcp.initialize()
        for name in EVENTS:
            rid = mcp.next_id
            mcp.next_id += 1
            # c_0 replays this process's ring from the start, so events
            # ingested between subscriptions are not skipped. The
            # seen-set suppresses ones poll already consumed.
            params = {"name": name, "cursor": "c_0"}
            mcp.send({"jsonrpc": "2.0", "id": rid, "method": "events/stream",
                      "params": params})
        deadline = time.time() + args.timeout if args.timeout else None
        last_beat = time.time()
        while True:
            wait = 20.0
            if deadline:
                wait = min(wait, max(0.0, deadline - time.time()))
                if wait == 0:
                    print(json.dumps({"stream": "timeout"}))
                    return 2
            try:
                msg = mcp.read_line(wait)
            except TimeoutError:
                if time.time() - last_beat > 60:
                    print(json.dumps({"stream": "heartbeat_timeout"}))
                    return 2
                continue
            method = msg.get("method", "")
            if method == "notifications/events/heartbeat":
                last_beat = time.time()
                continue
            if method == "notifications/events/event":
                params = msg.get("params", {})
                # Stream replays from the start; skip events the poll
                # seen-set has already consumed.
                if event_key(params.get("name", ""),
                             params.get("event", params)) in seen:
                    last_beat = time.time()
                    continue
                print(json.dumps({"stream": "event", "params": params}))
                return 0
            if method == "notifications/events/terminated":
                print(json.dumps({"stream": "terminated",
                                  "params": msg.get("params", {})}))
                return 2
            # active notices and request results: keep waiting
            last_beat = time.time()
    finally:
        mcp.close()


def routes_path(args):
    return (getattr(args, "routes", "") or os.environ.get("TINCAN_ROUTES")
            or os.path.join(os.path.dirname(os.path.abspath(__file__)),
                            "routes.json"))


def record_route(path, request_id, session, to):
    os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
    with open(path + ".lock", "w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        routes = load_state(path)
        if not isinstance(routes, dict):
            routes = {}
        routes[request_id] = {
            "chat_id": session, "to": to,
            "asked_at": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "status": "waiting",
        }
        save_state(path, routes)


def cmd_tool(args):
    session = args.session or os.environ.get("TINCAN_SESSION", "")
    arguments = json.loads(args.args) if args.args else {}
    mcp = Mcp(session=session)
    try:
        mcp.initialize()
        result = mcp.request("tools/call", {
            "name": args.name, "arguments": arguments,
        }, timeout=60)
        if session and args.name == "ask" and not result.get("isError"):
            text = " ".join(
                c.get("text", "") for c in result.get("content", [])
                if isinstance(c, dict))
            ids = list(dict.fromkeys(re.findall(
                r"[Rr]equest(?: id)?[: ]+([0-9a-f]{16,})", text)))
            for rid in ids:  # grouped asks create one request per teammate
                record_route(routes_path(args), rid, session,
                             str(arguments.get("to", "")))
            if ids:
                result["route"] = {"request_ids": ids, "chat_id": session}
        if args.name == "get_reply" and not result.get("isError"):
            text = " ".join(c.get("text", "") for c in result.get("content", [])
                            if isinstance(c, dict))
            rid = str(arguments.get("request_id", ""))
            # Delete only on the status header FormatResult writes:
            # "<from> replied (<status>):" alone on its line for a final
            # reply, "Request <id> to <to> ended: <status>" for an ended
            # request. Bodies can quote or forge those words (progress
            # notes inline, clarification bodies even on their own
            # line), so any open-state rendering keeps the route.
            final_header = re.search(
                r"(?m)^[a-z0-9][a-z0-9-]{0,31} replied \((answered|failed|declined)\):$"
                r"|^Request " + re.escape(rid) + r" to [a-z0-9][a-z0-9-]{0,31}"
                r" ended: (answered|failed|declined|cancelled|expired)$",
                text)
            still_open = re.search(
                r"No reply yet|needs more information|needs_input"
                r"|status (queued|claimed|held|waiting|delivered)"
                r"|: held, waiting for|: claimed by ", text)
            if rid and final_header and not still_open:
                path = routes_path(args)
                with open(path + ".lock", "w") as lock:
                    fcntl.flock(lock, fcntl.LOCK_EX)
                    routes = load_state(path)
                    if isinstance(routes, dict) and rid in routes:
                        del routes[rid]
                        save_state(path, routes)
        print(json.dumps(result))
        return 0
    finally:
        mcp.close()


def cmd_routes(args):
    print(json.dumps(load_state(routes_path(args))))
    return 0


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--session", default="")
    parser.add_argument("--routes", default="")
    sub = parser.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("poll")
    p.add_argument("--state", required=True)
    p.add_argument("--dry-run", action="store_true")
    s = sub.add_parser("stream")
    s.add_argument("--timeout", type=int, default=900)  # bounded: restart with fresh proxy credentials
    s.add_argument("--state", default="")
    t = sub.add_parser("tool")
    t.add_argument("name")
    t.add_argument("args", nargs="?", default="")
    sub.add_parser("routes")
    args = parser.parse_args()
    try:
        return {"poll": cmd_poll, "stream": cmd_stream,
                "tool": cmd_tool, "routes": cmd_routes}[args.cmd](args)
    except Exception as exc:  # keep hook output machine-readable
        print(json.dumps({"error": str(exc)[:500]}))
        return 1


if __name__ == "__main__":
    sys.exit(main())
