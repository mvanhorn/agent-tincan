"""Drives `mcp` in two tincan binaries through the same sessions and compares them.

Usage: mcp_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Each binary gets a fresh loopback relay, so state cannot leak between them.
"""
import atexit, json, os, re, select, shutil, subprocess, sys, tempfile, time

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other, relaybin = map(os.path.abspath, sys.argv[1:4])
def scrub(s):
    "Hide values that differ on every run: ids, times, ports, sessions."
    s = re.sub(r"\b[0-9a-f]{20}\b", "<id>", s)
    s = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)", "<time>", s)
    s = re.sub(r"127\.0\.0\.1:\d+", "<addr>", s)
    s = re.sub(r"\b\d{1,2}:\d\d(:\d\d)?\b( [AP]M)?", "<clock>", s)
    return re.sub(r"\b(just now|\d+s( ago)?)", "<age>", s)
class Relay:
    def __enter__(self):
        out = tempfile.mktemp()
        self.p = subprocess.Popen([relaybin, "-test.run", "TestServe", "-test.timeout", "0"], env={**os.environ, "TINCAN_TESTRELAY_OUT": out}, stdout=-3, stderr=-3)
        end = time.time() + 60
        while not (os.path.exists(out) and open(out).read().count("\n") == 3):
            if self.p.poll() is not None or time.time() > end: raise SystemExit("the test relay did not start")
            time.sleep(.02)
        self.muse, self.instinct, self.grokbot = open(out).read().split(); return self
    def __exit__(self, *a): self.p.kill(); self.p.wait()
class Host:
    def __init__(self, binary, relay, framed=False, **env):
        self.home = tempfile.mkdtemp(); self.framed = framed; self.buf = b""; self.n = 0
        self.p = subprocess.Popen([binary, "mcp"], env={"HOME": self.home, "PATH": os.environ["PATH"], "TINCAN_RELAY": relay, **env}, stdin=-1, stdout=-1, stderr=-3, cwd=self.home)
    def raw(self, b): self.p.stdin.write(b); self.p.stdin.flush()
    def send(self, m):
        b = json.dumps(m).encode()
        self.raw(b"Content-Length: %d\r\n\r\n%s" % (len(b), b) if self.framed else b + b"\n")
    def read(self, timeout=60):
        end = time.time() + timeout
        while True:
            if self.framed:
                h, sep, rest = self.buf.partition(b"\r\n\r\n")
                if sep:
                    n = int(h.split(b":")[1])
                    if len(rest) >= n: self.buf = rest[n:]; return json.loads(rest[:n])
            else:
                l, sep, rest = self.buf.partition(b"\n")
                if sep: self.buf = rest; return json.loads(l)
            if not select.select([self.p.stdout], [], [], max(0, end - time.time()))[0]: return "<timeout>"
            d = os.read(self.p.stdout.fileno(), 65536)
            if not d: return "<eof>"
            self.buf += d
    def ask(self, method, params=None, id=None):
        self.n += 1
        self.send({"jsonrpc": "2.0", "id": id or self.n, "method": method, **({"params": params} if params is not None else {})}); return self.read()
    def hello(self, version="2025-06-18"):
        r = self.ask("initialize", {"protocolVersion": version, "capabilities": {}, "clientInfo": {"name": "codex", "version": "1.2"}})
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"}); return r
    def tool(self, name, **a): return self.ask("tools/call", {"name": name, "arguments": a})
    def text(self, r): return "\n".join(c.get("text", "") for c in r["result"]["content"])
    def close(self):
        self.p.stdin.close()
        try: return self.p.wait(15)
        except subprocess.TimeoutExpired: self.p.kill(); return "<hung>"
    def launches(self):
        for d, _, f in os.walk(self.home):
            if d.endswith("mcp-launches"): return [json.load(open(os.path.join(d, x))) for x in sorted(f)]
        return []
def handshake(b, r):
    h = Host(b, r.instinct)
    return [h.hello(), h.ask("ping"), h.ask("tools/list"), h.ask("ping", id="text-id"), h.close()]
def versions(b, r):
    out = []
    for v in ["2024-11-05", "2025-03-26", "2025-11-25", "1999-01-01", "2026-07-28"]:
        h = Host(b, r.instinct); out += [h.hello(v), h.ask("tools/list"), h.tool("list_agents"), h.close()]
    return out
def discover(b, r):
    h = Host(b, r.instinct)
    return [h.ask("server/discover", {}), h.close()]
def modern(b, r):
    "MCP 2026-07-28, which Claude Code speaks: no initialize, and every request carries its own version."
    M = "io.modelcontextprotocol/"; meta = {M + "protocolVersion": "2026-07-28", M + "clientInfo": {"name": "claude-code", "version": "2.1"}, M + "clientCapabilities": {}}; out = []
    def with_meta(h, method, meta=meta, **p): x = h.ask(method, {**p, "_meta": meta}); out.append(x); return x
    call = lambda h, name, meta=meta, **a: with_meta(h, "tools/call", meta, name=name, arguments=a)
    note = lambda h, id: h.send({"jsonrpc": "2.0", "method": "notifications/cancelled", "params": {"requestId": id}})
    h = Host(b, r.muse); with_meta(h, "server/discover"); with_meta(h, "tools/list"); call(h, "list_agents"); id = ident(h.text(call(h, "ask", to="instinct", message="hi", wait_seconds=1)))
    call(h, "get_reply", request_id=id); call(h, "claim", request_id="0" * 20); call(h, "list_rooms"); call(h, "nope"); call(h, "ask", to=1)
    for m in ("ping", "nope", "resources/list", "prompts/list", "events/list", "events/poll", "server/discover"): with_meta(h, m)
    with_meta(h, "tools/list", cursor="x"); out += [h.ask("tools/list", {}), h.tool("list_agents"), h.tool("list_rooms"), h.ask("ping"), h.ask("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "x", "version": "1"}})]
    for bad in ({**meta, M + "protocolVersion": "2025-06-18"}, {**meta, M + "protocolVersion": "2027-01-01"}, {M + "protocolVersion": "2026-07-28"}, {**meta, M + "clientInfo": 3}): with_meta(h, "tools/list", bad); call(h, "list_agents", bad)
    for id, wants in (("a", {"toolsListChanged": True, "promptsListChanged": True, "resourceSubscriptions": ["a://b"]}), (77, {}), ("c", {"toolsListChanged": True})): h.send({"jsonrpc": "2.0", "id": id, "method": "subscriptions/listen", "params": {"notifications": wants, "_meta": meta}}); out.append(h.read()); wants or out.append(h.read())
    with_meta(h, "subscriptions/listen"); note(h, 77); note(h, "none"); call(h, "list_agents"); call(h, "list_rooms"); note(h, "a"); out.append(h.read())
    out += [h.close(), h.read(5), [{k: v if k in ("client", "tool_calls") else bool(v) for k, v in l.items() if k != "parent"} for l in h.launches()]]
    for opening in ({}, {"_meta": {M + "clientCapabilities": 3}}, {"_meta": {M + "clientInfo": 3}}, {"_meta": {M + "protocolVersion": "2025-11-25"}}, {"_meta": {M + "protocolVersion": "2027-01-01"}}, [1]):
        h = Host(b, r.muse); out += [h.ask("server/discover", opening), h.ask("tools/list", {}), h.tool("list_agents")]; with_meta(h, "tools/list"); out.append(h.close())
    h = Host(b, r.muse); out.append(h.hello()); with_meta(h, "tools/list"); call(h, "list_agents"); with_meta(h, "ping"); return out + [h.ask("ping"), h.hello(), h.close()]
def framed(b, r):
    h = Host(b, r.instinct, framed=True)
    return [h.hello(), h.ask("tools/list"), h.tool("list_agents"), h.close()]
def errors(b, r):
    h = Host(b, r.instinct); out = [h.hello(), h.ask("nope"), h.tool("nope"), h.tool("ask"), h.tool("get_reply", request_id="missing"), h.ask("resources/list"), h.ask("prompts/list")]
    return out + [h.close()]
def conversation(b, r):
    "A full ask, claim, progress, reply and read between two servers of the same build."
    m, i = Host(b, r.muse), Host(b, r.instinct); m.hello(); i.hello()
    a = m.tool("ask", to="instinct", message='q "x" é‮世 $HOME \\n', wait_seconds=1)
    inbox = i.tool("check_inbox"); id = re.search(r"\b[0-9a-f]{20}\b", i.text(inbox)).group()
    out = [a, inbox, i.tool("progress", request_id=id, note="working"), i.tool("reply", request_id=id, message="done")]
    out += [m.tool("get_reply", request_id=id), m.tool("check_inbox"), m.tool("check_inbox"), i.tool("list_agents")]
    for x in out: assert not x["result"].get("isError"), x
    assert "done" in m.text(out[4]), out[4]
    return out + [m.close(), i.close()]
def ident(text): return re.search(r"\b[0-9a-f]{20}\b", text).group()
def everyday(b, r):
    "Every everyday tool, in the states an agent meets, beside a Go agent."
    m, i, k = Host(b, r.muse), Host(go, r.instinct), Host(go, r.grokbot); m.hello(); i.hello(); k.hello(); out = []
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(x)
        assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    step(m, "list_agents"); step(m, "check_inbox")
    for body in ["plain", "two\nlines", 'q "x" \\ é\u202e世 \t end', "x" * 5000, "cc do it"]:
        id = ident(step(m, "ask", to="instinct", message=body, wait_seconds=1))
        step(m, "get_reply", request_id=id); step(i, "check_inbox"); step(m, "get_reply", request_id=id)
        step(i, "progress", request_id=id, note="on\nit \u202e now"); step(m, "get_reply", request_id=id); step(m, "list_agents")
        step(i, "reply", request_id=id, message="done: " + body); step(m, "get_reply", request_id=id); step(m, "check_inbox"); step(m, "check_inbox")
    id = ident(step(i, "ask", to="muse", message="from go", wait_seconds=1, urgent=True))
    step(m, "check_inbox"); step(m, "list_agents"); step(m, "claim", request_id=id); step(m, "progress", request_id=id, note="started")
    child = ident(step(m, "ask", to="grokbot", message="child", parent_id=id, wait_seconds=1).split("Request id")[-1])
    step(m, "ask", ok=False, to="instinct", message="loop", parent_id=id)
    step(k, "check_inbox"); step(k, "reply", request_id=child, message="child done"); step(m, "check_inbox")
    step(m, "reply", request_id=id, message="which one?", status="needs_input"); step(i, "check_inbox"); step(i, "answer", request_id=id, message="the first")
    step(m, "check_inbox"); step(m, "reply", request_id=id, message="ok, on it"); step(m, "reply", request_id=id, message="ok", final=True); step(i, "get_reply", request_id=id)
    id = ident(step(m, "ask", to="instinct", message="needs more", wait_seconds=1)); step(i, "check_inbox")
    step(i, "reply", request_id=id, message="what?", status="needs_input"); step(m, "get_reply", request_id=id); step(m, "check_inbox")
    step(m, "answer", request_id=id, message="this"); step(i, "check_inbox"); step(i, "reply", request_id=id, message="no", status="declined"); step(m, "check_inbox")
    id = ident(step(m, "ask", to="instinct", message="cancel me", wait_seconds=1, project="other", source="mail")); step(m, "cancel", request_id=id); step(m, "cancel", ok=False, request_id=id); step(m, "get_reply", request_id=id)
    step(m, "ask", to="instinct", message="fyi", notify=True); step(i, "check_inbox")
    step(m, "ask", to="instinct", message="quiet", quiet=True, wait_seconds=1); step(m, "watch", agent="instinct")
    step(m, "ask", to="instinct", message="follow-up", about="nope", wait_seconds=1); step(i, "check_inbox"); step(m, "list_agents")
    for tool, a in [("ask", dict(to="nobody", message="x")), ("ask", dict(to="muse", message="self")), ("ask", dict(to="instinct", message="")), ("ask", dict(to="instinct")), ("ask", dict(to=1, message="x")),
                    ("ask", dict(to="instinct", message="x", project="Bad Name")), ("get_reply", dict(request_id="missing/../x")), ("claim", dict(request_id="0" * 20)),
                    ("reply", dict(request_id="0" * 20, message="x")), ("reply", dict(request_id="0" * 20, message="x", status="bogus")), ("progress", dict(request_id="0" * 20, note="x")), ("answer", dict(request_id="0" * 20, message=" ")), ("watch", dict(agent="nobody")), ("cancel", {}), ("list_agents", dict(x=1))]:
        step(m, tool, ok=False, **a)
    return out + [m.close(), i.close(), k.close()]
def files(b, r):
    "Attachments: an image is shown, another file is saved."
    m, i = Host(b, r.muse), Host(go, r.instinct); m.hello(); i.hello()
    png = bytes.fromhex("89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d49444154789c6360000002000001e221bc330000000049454e44ae426082")
    for name, data in (("a b.png", png), ("notes.txt", b"hello")): open(os.path.join(i.home, name), "wb").write(data)
    i.tool("ask", to="muse", message="see files", wait_seconds=1, attach=[os.path.join(i.home, "a b.png"), os.path.join(i.home, "notes.txt")])
    x = m.tool("check_inbox"); saved = re.search(r"saved to (\S.*)", m.text(x)).group(1)
    assert open(saved, "rb").read() == b"hello"
    return [json.loads(re.sub(r"\b[A-Za-z0-9_-]{16,}\b(?= |\.txt)", "<file>", json.dumps(x).replace(m.home, "<home>"))), m.close(), i.close()]
def parallel(b, r):
    "Two calls at once: a slow wait must not hold up a quick one."
    h = Host(b, r.instinct); h.hello(); h.tool("list_agents")
    h.send({"jsonrpc": "2.0", "id": "slow", "method": "tools/call", "params": {"name": "check_inbox", "arguments": {"wait_seconds": 3}}})
    time.sleep(.3); h.send({"jsonrpc": "2.0", "id": "fast", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
    return [h.read(), h.read(), h.close()]
def burst(b, r):
    "Everything in one write, split at an awkward place, then end of input."
    h = Host(b, r.instinct)
    lines = [{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "é", "version": "1"}}}, {"jsonrpc": "2.0", "method": "notifications/initialized"}, {"jsonrpc": "2.0", "id": 2, "method": "tools/list"}, {"jsonrpc": "2.0", "id": 3, "method": "ping"}]
    b = "".join(json.dumps(l, ensure_ascii=False) + "\n" for l in lines).encode(); cut = b.index("é".encode()) + 1
    h.raw(b[:cut]); time.sleep(.2); h.raw(b[cut:])
    return sorted((json.dumps(h.read(), sort_keys=True) for _ in range(3))) + [h.close()]
def record(b, r):
    h = Host(b, r.instinct); h.hello(); h.ask("tools/list"); h.tool("list_agents"); h.close(); time.sleep(.2)
    ls = h.launches()
    return [len(ls), [{k: v if k in ("version", "framing", "client", "tool_calls") else bool(v) for k, v in l.items() if k != "parent"} for l in ls]]
def no_relay(b, r):
    e = {"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"]}
    p = subprocess.run([b, "mcp"], env=e, input="", capture_output=True, text=True, timeout=30); return [p.returncode, p.stdout, p.stderr]
bad = 0
for t in [handshake, versions, discover, modern, framed, errors, conversation, everyday, files, parallel, burst, record, no_relay]:
    got = []
    for b in (go, other):
        with Relay() as r:
            try: got.append([scrub(json.dumps(x, sort_keys=True)) for x in t(b, r)])
            except Exception as e: got.append([f"broken by {b}: {type(e).__name__}: {e}"])
    ok = got[0] == got[1] and not got[0][0].startswith("broken by"); bad += not ok
    print(("ok   " if ok else "FAIL ") + t.__name__, flush=True)
    if not ok:
        for g in got:
            if g[0].startswith("broken by"): print("      ", g[0][:600])
        for x, y in zip(*got):
            if x != y:
                k = next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y)))
                print("       go:   ", x[max(0, k - 60):k + 240]); print("       other:", y[max(0, k - 60):k + 240])
        if len(got[0]) != len(got[1]): print("       lengths", len(got[0]), len(got[1]), got[0][-1][:200], got[1][-1][:200])
sys.exit(bool(bad))
