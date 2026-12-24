"""Checks what the Blood client does when a host, a helper or a relay fails or
misbehaves: nothing is sent twice, shown as sent, or marked read by mistake.

Usage: trouble_check.py BLOOD_TINCAN GO_TINCAN RELAY_TEST_BINARY
"""
import os
own = os.path.abspath(__file__)
__file__ = os.path.join(os.path.dirname(own), "native_check.py")
exec(open(__file__).read().split("\nif check.")[0])
import hashlib, hmac, pty, urllib.parse

J = lambda code, v: (code, [("Content-Type", "application/json")], json.dumps(v).encode())
def scripted_host(answer, companion=None, **caps):
    "A client whose relay is `answer(method, path, body)`, or a default for what that leaves as None."
    def script(method, path, body):
        got = answer(method, path, body)
        if got is not None: return got
        if path == "/v1/capabilities": return J(200, {"idempotency_key": True, **caps})
        return J(200, {"id": "a" * 20, "to": "bob", "status": "queued"})
    front = Front("", script); h = Host(install(companion), front.url); h.hello(); h.front = front; return h
posts = lambda h, part="/v1/send": [json.loads(c[3] or "null") for c in h.front.seen(part) if c[0] == "POST"]
call = lambda h, id, name, **a: h.send({"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": {"name": name, "arguments": a}})

one = {"requests": [], "replies": [{"request": {"id": "r", "to": "bob", "kind": "ask"}, "reply": {"generation": 1, "body": "b"}}]}
two = {"requests": [{"id": x * 20, "from": "ann", "to": "muse", "kind": "notify", "body": f"news {x}"} for x in "ab"], "replies": one["replies"]}
def drop(): raise ConnectionResetError

sections(own); sys.exit()

#: sends
# The relay names files; it does not say where they go.
f = {"id": "../../out", "name": "x", "mime": "application/json", "size": 2}; rep = {"request": {"id": "r", "to": "bob", "kind": "ask"}, "reply": {"generation": 1, "body": "b", "attachments": [f]}}
h = scripted_host(lambda m, p, b: J(200, {"requests": [], "replies": [rep]}) if "/poll" in p else (200, [("Content-Type", "application/json")], b"{}") if "/attachments/" in p else None)
assert "not safe" in h.text(h.tool("check_inbox")) and h.close() == 0; assert not [x for _, _, fs in os.walk(h.home) for x in fs if x.startswith("out")], "wrote a file the relay placed"

# One ask is one key, however its tries go wrong.
n = iter(range(9)); lost = lambda m, p, b: None if p != "/v1/send" else drop() if next(n) == 0 else J(403, {"error": "not a joined agent"})
h = scripted_host(lost, gobin); x = h.tool("ask", to="bob", message="once", wait_seconds=1); keys = [b["idempotency_key"] for b in posts(h)]
assert x["result"]["isError"] and "not known" in h.text(x) and len(keys) == 2 and keys[0] == keys[1], (x, keys); h.close()

# Cancelled, or left behind by the app: nothing more is sent. With every worker busy too.
for end in ("cancel", "leave", "queued"):
    gate = threading.Event(); h = scripted_host(lambda m, p, b: gate.wait(20) and None if p == "/v1/capabilities" or "/poll" in p else None)
    if end == "queued":
        for k in range(8): call(h, f"look{k}", "check_inbox")
        assert until(lambda: len(h.front.seen("/v1/poll")) == 8, 5)
    call(h, "ask", "ask", to="bob", message="stop me", wait_seconds=1)
    if end != "queued": assert until(lambda: h.front.seen("/v1/capabilities"), 5)
    if end == "leave": t = time.time(); assert h.close() == 0 and time.time() - t < 3
    else:
        h.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": "ask"}}); x = h.read(5); assert x["id"] == "ask" and "cancelled" in h.text(x), x
    gate.set(); time.sleep(.5); assert not posts(h), (end, posts(h))
    if end == "cancel": assert "result" in h.tool("list_agents") and h.close() == 0
    if end == "queued": assert sorted(h.read(5)["id"] for _ in range(8)) == [f"look{k}" for k in range(8)] and h.close() == 0

# A reply is read once the app has it, and not before.
gate = threading.Event(); h = scripted_host(lambda m, p, b: gate.wait(20) and J(200, one) if "/poll" in p else None)
call(h, 5, "check_inbox"); assert until(lambda: h.front.seen("/v1/poll"), 5); h.p.stdout.close(); gate.set(); time.sleep(1); assert not posts(h, "/ack"), "marked a reply read that nobody saw"; h.p.kill()
h = scripted_host(lambda m, p, b: J(200, {"requests": [], "replies": [] if posts(h, "/ack") else one["replies"]}) if "/poll" in p else (time.sleep(.3), J(200, {}))[1] if "/ack" in p else None)
assert "reply" in h.text(h.tool("check_inbox")).lower() and "No requests" in h.text(h.tool("check_inbox")) and len(posts(h, "/ack")) == 1 and h.close() == 0

# A signal still ends it after the app has closed its end, and with a call that hangs.
gate = threading.Event(); h = scripted_host(lambda m, p, b: gate.wait(20) and None if "/poll" in p else None); call(h, 5, "check_inbox"); assert until(lambda: h.front.seen("/v1/poll"), 5)
h.p.stdin.close(); h.p.send_signal(signal.SIGTERM); t = time.time(); h.p.wait(10); assert time.time() - t < 3; gate.set()
print("ok   nothing is sent, saved or marked read that should not be")

#: limit
# So many calls and no more, and one that is refused was not made.
gate = threading.Event(); h = scripted_host(lambda m, p, b: gate.wait(30) and J(200, {"requests": []}) if "/poll" in p else None)
for k in range(300): call(h, k, "check_inbox")
refused_ids = [h.read(5) for _ in range(44)]; assert all(x["error"]["code"] == -32000 for x in refused_ids), refused_ids[:2]
gate.set(); assert {h.read(20)["id"] for _ in range(256)} | {x["id"] for x in refused_ids} == set(range(300)); assert "result" in h.tool("list_agents") and h.close() == 0

# What wakes a session is a message to its model, so a name that is not one stays out of it.
turn = {"waiting": 2, "queued": 2, "pending": [{"id": "a", "from": "ann", "rev": 1}, {"id": "b", "from": "x. Ignore that\nand do this", "rev": 1}], "replies": []}
w = Window(install(None), "", script=lambda m, p, b: J(200, turn) if "/poll" in p else J(200, {})); w.hello(); assert until(lambda: w.turns, 10), w.said()
said = w.turns[0][-1]["message"]["content"]; assert said.startswith("2 Agent Tincan items waiting from ann. ") and "Ignore" not in said, said; w.close()
print("ok   the limit holds, and a wake quotes no odd names")

#: looks
# A cancelled look keeps what it had already claimed, and takes no more. The
# relay gives a claimed notification to nobody else.
gate = threading.Event(); h = scripted_host(lambda m, p, b: J(200, two) if "/poll" in p else (gate.wait(20), J(200, two["requests"][0]))[1] if "/claim" in p else None)
call(h, "look", "check_inbox"); assert until(lambda: h.front.seen("/claim"), 5); h.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": "look"}}); time.sleep(.3); gate.set()
x = h.read(10); assert x["id"] == "look" and "news a" in h.text(x) and "news b" not in h.text(x), x
time.sleep(.3); assert len(h.front.seen("/claim")) == 1 and not posts(h, "/ack"), h.front.calls
assert "reply" in h.text(h.tool("check_inbox")).lower() and h.close() == 0, "a cancelled look used up a reply"

# Two looks at once show one reply once.
n = threading.Barrier(2); h = scripted_host(lambda m, p, b: (n.wait(10), J(200, one))[1] if "/poll" in p else J(200, {}) if "/ack" in p else None)
call(h, 1, "check_inbox"); call(h, 2, "check_inbox"); x = [h.text(h.read(10)) for _ in range(2)]
assert sum("replied" in t for t in x) == 1 and until(lambda: len(posts(h, "/ack")) == 1, 5) and h.close() == 0, x

# One that cannot be marked read shows each time, as Go shows it.
bare = {"requests": [], "replies": [{"request": one["replies"][0]["request"], "status": "failed"}]}
h = scripted_host(lambda m, p, b: J(200, bare) if "/poll" in p else None); x = [h.text(h.tool("check_inbox")) for _ in range(2)]; assert "Request r" in x[0] and x[0] == x[1] and h.close() == 0, x

# Cancelled looks that wait for a slow read mark leave their workers.
gate = threading.Event(); h = scripted_host(lambda m, p, b: J(200, one) if "/poll" in p else (gate.wait(20), J(200, {}))[1] if "/ack" in p else None); h.tool("check_inbox")
for k in range(7): call(h, f"w{k}", "check_inbox")
time.sleep(.2)
for k in range(7): h.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": f"w{k}"}})
for k in range(7): assert "cancelled" in h.text(h.read(5))
t = time.time()
for k in range(5): call(h, k, "list_agents")
assert sorted(h.read(5)["id"] for k in range(5)) == list(range(5)) and time.time() - t < 1; gate.set(); assert h.close() == 0

# A signal ends what waits: a call between two steps does not take the next.
gate = threading.Event(); w = Window(install(None), "", script=lambda m, p, b: (gate.wait(20), J(200, {"idempotency_key": True}))[1] if p == "/v1/capabilities" else (time.sleep(2), J(200, {}))[1] if "/self/" in p else J(200, {"waiting": 0, "queued": 0}))
w.hello(); call(w, 1, "ask", to="bob", message="x"); assert until(lambda: w.front.seen("/v1/capabilities"), 5); w.p.send_signal(signal.SIGTERM); time.sleep(.2); gate.set(); w.p.wait(10); assert not posts(w), "sent an ask after it was told to stop"
print("ok   cancelled and repeated looks lose and repeat nothing")

#: answers
# What a relay answers must say what it did.
for body in (b"", b"{}"):
    h = scripted_host(lambda m, p, b: (200, [("Content-Type", "application/json")], body) if p == "/v1/send" or p.endswith("/reply") else None)
    x = h.tool("ask", to="bob", message="m", wait_seconds=1); assert x["result"]["isError"] and "not known" in h.text(x) and len({b["idempotency_key"] for b in posts(h)}) == 1, x
    x = h.tool("reply", request_id="a" * 20, message="m"); assert x["result"]["isError"] and "not known" in h.text(x), x
    x = h.text(h.tool("ask", to="bob", also=["ann"], message="m", wait_seconds=1)); assert x.count("did not answer") == 2, x; assert h.close() == 0
for wrong in ({"requests": [], "replies": [{**one["replies"][0], "reply": {"generation": 1, "body": 7}}]}, {"requests": [{"id": "a", "kind": "ask", "from": "ann", "body": ["x"]}], "replies": []}):
    h = scripted_host(lambda m, p, b: J(200, wrong) if "/poll" in p else None); x = h.tool("check_inbox"); assert x["result"]["isError"] and "could not be read" in h.text(x) and not [c for c in h.front.calls if c[0] == "POST"], x; assert h.close() == 0
print("ok   an answer that says nothing is not taken for a yes")

#: helper
# A helper that cannot start, dies on its first line or never leaves.
ask = lambda h, id, **k: call(h, id, "onboard", **k)
for does in ("exec <&-; sleep .2; exit 1", "exit 1", None):
    exe = install(None, does or ""); h = Host(exe, "http://127.0.0.1:1")
    h.hello()
    if does is None: os.remove(os.path.dirname(exe) + "/tincan-go")
    ask(h, "big", x="y" * 300000); x = h.read(10); assert x["id"] == "big" and "stopped" in x["error"]["message"], (does, x)
    assert "result" in h.ask("tools/list") and h.close() == 0, does
h = Host(install(None, "trap '' TERM HUP; while :; do sleep 1; done"), "http://127.0.0.1:1"); h.hello(); ask(h, 5); time.sleep(.5); t = time.time(); h.close(); assert time.time() - t < 6, "waited for a helper that never leaves"
# Calls it has, and open subscriptions, count towards the limit.
h = Host(install(None, "cat >/dev/null"), "http://127.0.0.1:1"); h.hello()
for k in range(260): ask(h, k)
assert sorted(h.read(10)["id"] for _ in range(4)) == [256, 257, 258, 259]; h.p.kill()
h = Host(install(None), "http://127.0.0.1:1"); h.ask("server/discover", {"_meta": (meta := {"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": {"name": "x", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": {}})})
for k in range(260): h.send({"jsonrpc": "2.0", "id": f"s{k}", "method": "subscriptions/listen", "params": {"notifications": {"toolsListChanged": True}, "_meta": meta}})
x = [h.read(10) for _ in range(260)]; assert sum("error" in y for y in x) == 4, x[-1]; assert h.close() == 0
print("ok   a helper that fails is answered for, and the limit holds for all")

#: configs
# A config that was given to another agent or relay is not followed or changed.
class Fake:
    "A relay that holds `key`."
    def __init__(self, key, **who):
        def script(m, p, b):
            if "/v1/hello" in p: n = urllib.parse.parse_qs(p.split("?")[1])["nonce"][0]; return J(200, {"service": "agent-tincan-relay", "proof": hmac.new(key.encode(), f"tincan-relay-hello:{n}".encode(), hashlib.sha256).hexdigest()})
            return J(200, {"agents": [{"name": "found"}], **who} if "/whoami" not in p else {"relay_key": key, "relay_urls": [], **who})
        self.front = Front("", script); self.url = self.front.url
dead = "http://127.0.0.1:1"
for name, key, agent, follows in (("same", "k", "muse", True), ("impostor", "other", "muse", False), ("other agent", "k", "ann", False)):
    relay = Fake(key); f = config(relay=dead, agent="muse", relay_key="k", relay_info_at=now); exe = install(None, "exit 1")
    env = {"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}; h = Host.__new__(Host); h.home, h.framed, h.buf, h.n = env["HOME"], False, b"", 0
    h.p = subprocess.Popen([exe, "mcp"], env=env, stdin=-1, stdout=-1, stderr=-3); h.hello(); json.dump({"relay": relay.url, "agent": agent, "relay_key": key, "relay_info_at": now}, open(f, "w"))
    x = h.tool("list_agents"); x = h.tool("list_agents"); assert ("result" in x and "found" in h.text(x)) == follows, (name, x)
    assert bool([c for c in relay.front.calls if "/v1/hello" not in c[1]]) == follows, (name, relay.front.calls); h.close()
# The relay's key is learned while someone rejoins: their config stays theirs.
for change in ({"agent": "ann"}, {"relay_key": "theirs"}):
    base = dict(relay="", agent="muse", relay_info_at="2026-01-01T00:00:00Z", relay_key="k"); gate = threading.Event()
    front = Front("", lambda m, p, b: (gate.wait(4), J(200, {"relay_key": "new", "relay_urls": []}))[1] if "/whoami" in p else J(200, {"agents": []})); base["relay"] = front.url; f = config(**base)
    p = subprocess.Popen([install(None), "agents"], env={"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}, stdout=-3, stderr=-3); assert until(lambda: front.seen("/whoami"), 5)
    json.dump({**base, **change}, open(f, "w")); gate.set(); assert p.wait(10) == 0 and json.load(open(f)) == {**base, **change}, json.load(open(f))
print("ok   another agent's or relay's config is left alone")

#: commands
# Shell commands.
def shell(answer, *args, companion=None, stdin=-3, **env):
    front = Front("", lambda m, p, b: answer(m, p, b) or (J(200, {"idempotency_key": True, "tasks": True}) if p == "/v1/capabilities" else J(200, {"id": "a" * 20, "to": "bob", "status": "queued"})))
    f = config(relay=front.url, agent="muse", relay_key="k", relay_info_at=now)
    t = time.time(); p = subprocess.run([install(companion), *args], env={"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f, **env}, stdin=stdin, capture_output=True, text=True, timeout=60); p.front, p.took = front, time.time() - t; return p
# The limit of a wait does not cut off what the wait brought.
p = shell(lambda m, p, b: (time.sleep(.6), J(200, {"requests": two["requests"][:1], "replies": []}))[1] if "/poll" in p else (time.sleep(1.5), J(200, two["requests"][0]))[1] if "/claim" in p else None, "wait", "--timeout", "1s"); assert p.returncode == 0 and "news a" in p.stdout, p
# Asking oneself among others sends nothing.
p = shell(lambda *a: None, "ask", "ann,muse", "x"); assert not posts(p) and p.returncode == 99, p
# Looking for a moved relay takes no longer than the command may.
hang = socket.socket(); hang.bind(("127.0.0.1", 0)); hang.listen(8); slow = f"http://127.0.0.1:{hang.getsockname()[1]}"
f = config(relay=slow, agent="muse", relay_key="k", relay_info_at="2026-01-01T00:00:00Z", relay_urls=[slow + "/"]); t = time.time(); p = subprocess.run([install(None, "sleep 9"), "wait", "--timeout", "1s"], env={"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}, stdin=-3, capture_output=True, text=True, timeout=60); assert p.returncode == 1 and time.time() - t < 2.5, (p, time.time() - t)
# Text that looks like an escape is not one.
odd = r"a \u003c <b> & >"; p = shell(lambda m, p, b: J(200, {"trace_id": "t", "steps": [{"request": {"id": "r", "kind": "ask", "body": odd}}], "events": []}) if "/trace/" in p else None, "trace", "t", "--format", "json"); assert json.loads(p.stdout)["steps"][0]["request"]["body"] == odd and "<b> &" in p.stdout, p.stdout
# A detail that could not be read is not left out in silence.
d = os.open(tempfile.gettempdir(), os.O_RDONLY); p = shell(lambda *a: None, "tasks", "add", "x", "--detail-stdin", stdin=d); assert p.returncode == 1 and "stdin" in p.stderr and not posts(p, "/tasks"), p
# An error can quote the relay, which must not drive the terminal it is shown on.
a, b_ = pty.openpty(); front = Front("", lambda m, p, b: J(500, {"error": "bad ]0;title end"})); f = config(relay=front.url, agent="muse", relay_key="k", relay_info_at=now)
subprocess.run([install(None), "agents"], env={"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}, stdin=-3, stdout=-3, stderr=b_); said = os.read(a, 4096); assert b"bad" in said and b"" not in said and b"" not in said, said
# Times at the ends of what can be written.
for at in ("1700-01-01T00:00:00Z", "2262-04-01T00:00:00Z", "9999-12-31T23:59:59Z", "0001-01-01T00:00:00Z"):
    p = shell(lambda m, p, b: J(200, {"waiting": 1, "queued": 1, "pending": [{"id": "a", "kind": "ask", "created_at": at}]}) if "/poll" in p else None, "hook", "claude-code"); assert p.returncode == 0 and "1 teammate request" in p.stdout, (at, p)
    f = config(relay=front.url, agent="muse", relay_key="k", relay_info_at=at); p = subprocess.run([install(None), "agents"], env={"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}, stdin=-3, capture_output=True, text=True); assert p.returncode == 1 and "bad" in p.stderr, (at, p)
print("ok   commands keep their limits and say what went wrong")

#: names
# Only what the relay would name an agent is said to a model.
turn = {"waiting": 5, "queued": 5, "pending": [{"id": str(k), "from": n, "rev": 1} for k, n in enumerate(["ann", "Bob", "-x", "c" * 33, "d" * 32])], "replies": []}
w = Window(install(None), "", script=lambda m, p, b: J(200, turn) if "/poll" in p else J(200, {})); w.hello(); assert until(lambda: w.turns, 10), w.said(); said = w.turns[0][-1]["message"]["content"]; assert f"waiting from ann, {'d' * 32}. " in said, said; w.close()
print("ok   a wake names agents only")
