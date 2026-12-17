#!/usr/bin/env python3
"""MCP Events client for Agent Tincan in a proxy sandbox (e.g. Muse).

Speaks JSON-RPC over stdio to `tincan mcp --events`. No webhook, no
inbound connection: poll is one-shot with saved cursors, stream holds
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
    def __init__(self, session=""):
        binary = os.environ.get(
            "TINCAN_BIN", os.path.expanduser("~/.local/bin/tincan"))
        env = proxy_env()
        if session:
            env["TINCAN_SESSION"] = session
        self.proc = subprocess.Popen(
            [binary, "mcp", "--events"],
            stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, text=True, env=env)
        self.next_id = 1
        self.notifications = []

    def send(self, obj):
        self.proc.stdin.write(json.dumps(obj) + "\n")
        self.proc.stdin.flush()

    def read_line(self, timeout):
        end = time.time() + timeout
        while time.time() < end:
            ready, _, _ = select.select(
                [self.proc.stdout], [], [], max(0.0, end - time.time()))
            if ready:
                line = self.proc.stdout.readline()
                if not line:
                    raise RuntimeError("tincan mcp closed stdout: " +
                                       self.proc.stderr.read()[:400])
                return json.loads(line)
        raise TimeoutError("timed out waiting for tincan mcp")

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
            "clientInfo": {"name": "muse-tincan-events", "version": "0.2.0"},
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
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump(state, f, indent=2)
        f.write("\n")
    os.replace(tmp, path)


def cmd_poll(args):
    state = load_state(args.state)
    cursors = state.setdefault("cursors", {})
    mcp = Mcp(session=args.session or os.environ.get('TINCAN_SESSION',''))
    found = []
    try:
        mcp.initialize()
        for name in EVENTS:
            params = {"name": name}
            if cursors.get(name):
                params["cursor"] = cursors[name]
            result = mcp.request("events/poll", params)
            for event in result.get("events", []):
                found.append({"name": name, "event": event})
            if result.get("nextCursor"):
                cursors[name] = result["nextCursor"]
            if result.get("truncated"):
                found.append({"name": name, "event": {"truncated": True}})
    finally:
        mcp.close()
    if not args.dry_run:
        state["last_poll_at"] = time.strftime("%Y-%m-%dT%H:%M:%S%z")
        save_state(args.state, state)
    print(json.dumps({"events": found, "count": len(found),
                      "dry_run": bool(args.dry_run)}))
    return 0


def cmd_stream(args):
    cursors = {}
    if args.state:
        cursors = load_state(args.state).get("cursors", {})
    mcp = Mcp(session=args.session or os.environ.get('TINCAN_SESSION',''))
    try:
        mcp.initialize()
        for name in EVENTS:
            rid = mcp.next_id
            mcp.next_id += 1
            params = {"name": name}
            if cursors.get(name):
                params["cursor"] = cursors[name]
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
                # cursor has already consumed.
                seen = cursors.get(params.get("name", ""), "")
                cur = params.get("cursor", "")
                def num(c):
                    try:
                        return int(str(c).split("_", 1)[1])
                    except Exception:
                        return -1
                if seen and num(cur) <= num(seen):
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
            match = re.search(r"[Rr]equest id ([0-9a-f]{16,})", text)
            if match:
                record_route(routes_path(args), match.group(1), session,
                             str(arguments.get("to", "")))
                result["route"] = {"request_id": match.group(1),
                                   "chat_id": session}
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
    s.add_argument("--timeout", type=int, default=0)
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
