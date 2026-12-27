"""Drives `mcp` in two tincan binaries through the same sessions and compares them.

Usage: mcp_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Each binary gets a fresh loopback relay, so state cannot leak between them.
"""
import atexit, concurrent.futures, http.server, itertools, json, os, re, select, shutil, subprocess, sys, tempfile, threading, time

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other, relaybin = map(os.path.abspath, sys.argv[1:4])
def scrub(s):
    "Hide values that differ on every run: ids, times, ports, sessions."
    s = re.sub(r"\b[0-9a-f]{20}\b", "<id>", s)
    s = re.sub(r"\bgroup-[A-Z2-7]{26}\b", "<group>", s)
    s = re.sub(r"\b(REPLY|TASK) [A-Z2-7]{16}\b", r"\1 <mark>", s)
    s = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)", "<time>", s)
    s = re.sub(r"127\.0\.0\.1:\d+", "<addr>", s)
    s = re.sub(r"(?<!\d)\d{1,2}:\d\d(:\d\d)?\b( [AP]M)?", "<clock>", s)
    return re.sub(r"\b(just now|\d+s( ago)?)", "<age>", s)
class Relay:
    def __init__(self, **env): self.env = env
    def __enter__(self):
        out = tempfile.mktemp()
        self.p = subprocess.Popen([relaybin, "-test.run", "TestServe", "-test.timeout", "0"], env={**os.environ, "TINCAN_TESTRELAY_OUT": out, **self.env}, stdout=-3, stderr=-3)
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
def tree(h):
    "Every file and folder this server keeps attachments in, with its mode and content."
    top = next(d for d, ds, _ in os.walk(h.home) if "attachments" in ds) + "/attachments"; out = []
    for d, _, fs in os.walk(top): out += [[re.sub(r"[\w-]{16,}", "<file>", os.path.relpath(p, top)), oct(os.stat(p).st_mode), open(p, "rb").read().hex() if os.path.isfile(p) else ""] for p in [d] + [os.path.join(d, f) for f in sorted(fs, key=lambda f: open(os.path.join(d, f), "rb").read())]]
    return out
def attachments(b, r):
    "Attachments sent from here, on an ask, a group and a reply, and fetched again by id."
    m, i, k = Host(b, r.muse), Host(go, r.instinct), Host(go, r.grokbot); m.hello(); i.hello(); k.hello(); out = []
    png = bytes.fromhex("89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c4890000000d49444154789c6360000002000001e221bc330000000049454e44ae426082")
    names = {"a b.png": png, "notes.txt": b"hello", "é&+.md": b"# hi", "data.JSON": b"{}", "none": b"\0\1", "x.tar.gz": b"zz", "fake.png": b"not one", "p.sh": b"echo", ".hidden": b"h", "e.zzz": b"e", "empty.txt": b"", "w.csv": b"a,b", "s.svg": b"<svg/>", "t.ts": b"let x"}
    for h in (m, i):
        for n, data in names.items(): open(os.path.join(h.home, n), "wb").write(data)
    at = lambda h, *ns: [os.path.join(h.home, n) for n in ns]; hide = lambda h, x: json.loads(re.sub(r"\b[A-Za-z0-9_-]{16,}\b(?= |\.|\\\\\"|:)", "<file>", json.dumps(x).replace(h.home, "<home>")))
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(hide(h, x)); assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    every = list(names); seen = []
    for few in (every[:8], every[8:]):
        id = ident(step(m, "ask", to="instinct", message="files", wait_seconds=1, attach=at(m, *few))); step(i, "check_inbox")
        step(i, "reply", request_id=id, message="back", attach=at(i, *few)); step(m, "check_inbox"); x = step(m, "get_reply", request_id=id)
        seen += re.findall(r"Attachment (\S+) \"", x)
    assert len(seen) == len(names), seen
    for id in seen: step(m, "get_attachment", id=id)
    id = ident(step(i, "ask", to="muse", message="yours", wait_seconds=1)); step(m, "check_inbox"); step(m, "reply", request_id=id, message="mine", attach=at(m, "a b.png")); step(i, "check_inbox")
    step(m, "ask", to="instinct", also=["grokbot"], message="both", wait_seconds=1, attach=at(m, "notes.txt")); step(i, "check_inbox"); step(k, "check_inbox")
    step(m, "ask", to="instinct", message="fyi", notify=True, attach=at(m, "w.csv")); step(i, "check_inbox")
    big = os.path.join(m.home, "big.bin"); open(big, "wb").write(b"0" * (10 << 20)); more = os.path.join(m.home, "more.bin"); open(more, "wb").write(b"0" * (10 << 20) + b"1"); step(m, "ask", to="instinct", message="big", wait_seconds=1, attach=[big]); step(i, "check_inbox")
    for bad in (["/nope"], [m.home], at(m, *["notes.txt"] * 9), [more]): step(m, "ask", ok=False, to="instinct", message="x", attach=bad)
    step(m, "ask", ok=False, to="nobody", message="x", attach=at(m, "notes.txt")); step(m, "reply", ok=False, request_id="0" * 20, message="x", status="needs_input", attach=at(m, "notes.txt"))
    for id in ("nope", "../x", "", "a" * 65): step(m, "get_attachment", ok=False, id=id)
    return out + [tree(m), m.close(), i.close(), k.close()]
def groups(b, r):
    "One ask to several teammates, one of whom the relay may refuse."
    m, i, k = Host(b, r.muse), Host(go, r.instinct), Host(go, r.grokbot); m.hello(); i.hello(); k.hello(); out = []
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(x); assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    def answer(h, body, **a): step(h, "reply", request_id=ident(h.text(h.tool("check_inbox"))), message=body, **a)
    g = re.search(r"group-\w+", step(m, "ask", to="instinct", also=["grokbot", " instinct "], message="who?", wait_seconds=1)).group()
    step(m, "get_reply", request_id=g); answer(i, "me"); step(m, "get_reply", request_id=g); answer(k, "no", status="failed"); step(m, "get_reply", request_id=g, wait_seconds=2); step(m, "check_inbox")
    g = re.search(r"group-\w+", step(m, "ask", to="instinct", also=["nobody"], message="partly", wait_seconds=1)).group(); step(m, "get_reply", request_id=g); answer(i, "ok"); step(m, "get_reply", request_id=g)
    g = re.search(r"group-\w+", step(m, "ask", to="nobody", also=["noone"], message="none", wait_seconds=1)).group(); step(m, "get_reply", ok=False, request_id="group-" + "A" * 26)
    step(m, "ask", to="instinct", also=["grokbot"], message="fyi", notify=True); step(m, "ask", ok=False, to="instinct", also=["nobody"], message="fyi", notify=True)
    step(m, "ask", to="instinct", also=["grokbot"], message="quiet", quiet=True, urgent=True, project="x", wait_seconds=-1)
    step(m, "ask", to="instinct", also=["muse"], message="x", wait_seconds=1)
    for bad in (["a/b"], [""], list("abcdefgh")): step(m, "ask", ok=False, to="instinct", also=bad, message="x")
    # A session that did not send the group asks the relay, which lists asks of one moment in any order.
    n = Host(b, r.muse); n.hello(); out.append(sorted(n.text(n.tool("get_reply", request_id=re.search(r"group-\w+", m.text(m.tool("ask", to="instinct", also=["grokbot"], message="other session", wait_seconds=1))).group())).split("\n")))
    return out + [m.close(), i.close(), k.close(), n.close()]
def follow_on(b, r):
    m, i, k = Host(b, r.muse), Host(go, r.instinct), Host(go, r.grokbot); m.hello(); i.hello(); k.hello(); out = []
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(x); assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    then = {"to": "grokbot", "message": "file it"}; step(m, "ask", to="instinct", message="nulls", then=None, also=None, attach=None, wait_seconds=1); step(i, "check_inbox")
    id = ident(step(m, "ask", to="instinct", message="first", then=then, wait_seconds=1)); step(i, "check_inbox"); step(i, "reply", request_id=id, message="receipt"); step(k, "check_inbox"); step(m, "check_inbox")
    for a in (dict(also=["grokbot"]), dict(notify=True), dict(attach=["/etc/hosts"]), dict(then={"to": "nobody", "message": "x"}), dict(then={"to": "grokbot"}), dict(then={"to": "", "message": "x"}), dict(then=3), dict(then={}), dict(at="2h")): step(m, "ask", ok=False, **{"to": "instinct", "message": "x", "then": then, **a})
    return out + [m.close(), i.close(), k.close()]
def team(b, r):
    "Schedules, rooms, leases, search and trace."
    m, i = Host(b, r.muse), Host(go, r.instinct); m.hello(); i.hello(); out = []
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(x); assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    step(m, "list_schedules")
    for a in (dict(at="2h"), dict(at="50h30m"), dict(every="15m"), dict(at="1.5h", every="24h", urgent=True), dict(at="2099-03-04T05:06:07Z"), dict(at="2099-03-04T05:06:07.5-08:00"), dict(every="1h1m1s"), dict(at="", every="1h")): step(m, "ask", to="instinct", message="later\n  \u202e " + "é<b>" * 40, **a)
    for a in (dict(at="soon"), dict(at=""), dict(every="1"), dict(every="1ms"), dict(every="1m"), dict(at="-2h"), dict(every=""), dict(at="2h", also=["grokbot"]), dict(at="2h", source="mail"), dict(at="2h", about="1"), dict(at="2h", project="x"), dict(at=3)): step(m, "ask", ok=a in (dict(at=""),) and False, to="instinct", message="x", **a)
    step(m, "list_schedules"); step(m, "cancel_schedule", schedule_id=1); step(m, "cancel_schedule", ok=False, schedule_id=1); step(m, "cancel_schedule", ok=False, schedule_id=99); step(m, "cancel_schedule", ok=False); step(m, "cancel_schedule", ok=False, schedule_id="1"); step(m, "list_schedules")
    step(m, "list_rooms"); step(m, "room_read", room="launch"); step(m, "room_post", room="launch", message="hello @instinct can you?"); id = ident(step(i, "check_inbox")); step(m, "room_read", room="launch"); step(i, "reply", request_id=id, message="which?", status="needs_input")
    step(m, "room_read", room="launch"); step(m, "answer", request_id=id, message="this"); step(i, "check_inbox"); step(i, "reply", request_id=id, message="no", status="declined"); step(m, "room_read", room="launch", after=1); step(m, "room_read", room="launch", after=99); step(m, "room_read", room="launch", limit=1)
    step(m, "room_post", room="launch", message="plain é <b>"); step(m, "room_post", room="launch", message="hey @grokbot @nobody"); step(m, "list_rooms"); step(m, "room_read", ok=False, room="no pe/x"); step(m, "room_post", ok=False, room="nope", message="x"); step(m, "room_post", ok=False, room="launch", message=""); step(m, "room_read", ok=False)
    step(m, "list_leases"); step(m, "lease", action="acquire", resource='repo:a "b"/*', note="on it", ttl_seconds=600); step(m, "lease", action="acquire", resource='repo:a "b"/*'); step(i, "lease", ok=False, action="acquire", resource='repo:a "b"/c'); step(i, "lease", action="acquire", resource="other", ttl_seconds=86400)
    step(m, "lease", ok=False, action="acquire", resource="other"); step(m, "list_leases"); step(m, "lease", action="release", resource='repo:a "b"/*'); step(m, "lease", ok=False, action="release", resource="other"); step(m, "lease", ok=False, action="release", resource="none"); step(m, "lease", ok=False, action="steal", resource="x"); step(m, "lease", ok=False, action="acquire", resource=""); step(m, "lease", ok=False, action="acquire", resource="x", ttl_seconds=10 ** 9); step(m, "lease", ok=False, resource="x")
    id = ident(step(m, "ask", to="instinct", message="find <this> & \u2028 'that' 100% é", wait_seconds=1)); step(i, "check_inbox"); step(i, "progress", request_id=id, note="on it")
    trace = json.loads(step(m, "search", query="<this> & "))[0]["trace_id"]; step(m, "trace", trace_id=trace); step(i, "reply", request_id=id, message="found\nit"); step(m, "trace", trace_id=trace); step(m, "search", query="é", limit=1); step(m, "search", query="nothing like it"); step(m, "search", ok=False, query=""); step(m, "search", ok=False, query="x", limit=99); step(m, "search", ok=False); step(m, "trace", ok=False, trace_id="no/pe"); step(m, "trace", ok=False)
    return out + [m.close(), i.close()]
def tasks(b, r):
    "The shared task list, as an agent and as the owner's task host."
    m, i, k = Host(b, r.muse), Host(go, r.instinct), Host(b, r.grokbot); m.hello(); i.hello(); k.hello(); out = []
    def step(h, tool, ok=True, **a):
        x = h.tool(tool, **a); out.append(x); assert bool(x["result"].get("isError")) != ok, (tool, a, x); return h.text(x)
    def look():
        for h in (m, k): step(h, "list_tasks"); step(h, "list_tasks", closed=True, include_quiet=True)
    look(); step(m, "add_task", title="plain  \u202e task", detail="more\nlines"); step(m, "add_task", title="handed", to="instinct"); id = ident(step(i, "check_inbox")); step(m, "add_task", title="owner's", for_owner=True); step(m, "add_task", title="keyed", key="k 1"); step(m, "add_task", title="keyed", key="k 1")
    step(m, "add_task", title="from outside", source="mail", to="instinct"); step(m, "add_task", title="again", to="instinct", every="24h"); step(m, "add_task", ok=False, title="not taken", to="nobody"); step(m, "add_task", title="not taken", to="muse"); step(k, "add_task", title="as owner", mine=True, to="instinct", due="tomorrow 3pm"); step(m, "add_task", ok=False, title="as owner", mine=True)
    look(); step(i, "reply", request_id=id, message="result\nhere")
    for n in range(1, 9): step(m, "get_task", ok=n != 8, task_id=n); step(k, "get_task", task_id=n)
    step(k, "decide_task", task_id=2, decision="done", reason="it answers the ask"); step(k, "decide_task", task_id=2, decision="reopen", owner_words="open 2 again"); step(k, "decide_task", task_id=2, decision="assign", to="instinct", owner_words="give it to instinct"); step(k, "decide_task", task_id=1, decision="due", when="2030-01-02 3:04pm", owner_words="by then"); step(k, "decide_task", task_id=1, decision="due", when="clear", owner_words="no date")
    step(k, "decide_task", task_id=1, decision="drop", owner_words="never mind"); step(k, "decide_task", task_id=3, decision="done", owner_words="did it"); step(k, "decide_task", task_id=4, decision="complete", result="done by hand"); step(k, "decide_task", ok=False, task_id=4, decision="retry", to="instinct", reason="another way")
    for a in (dict(decision="done"), dict(decision="approve", owner_words="x"), dict(decision="complete", owner_words="x", result="y"), dict(decision="retry", owner_words="x"), dict(decision="done", owner_words="x", reason="y"), dict(decision="due", when="someday", owner_words="x"), dict(decision="assign", owner_words="x"), {}): step(k, "decide_task", ok=False, task_id=7, **a)
    step(m, "decide_task", ok=False, task_id=1, decision="reopen", owner_words="x"); look()
    step(m, "update_task", task_id=7, action="comment", message="note"); step(m, "update_task", task_id=6, action="comment", message="note"); step(m, "update_task", task_id=7, action="assign", to="instinct"); step(m, "update_task", ok=False, task_id=7, action="assign"); step(m, "update_task", ok=False, task_id=7, action="assign", to="nobody"); step(m, "update_task", ok=False, task_id=7, action="nope"); step(m, "update_task", ok=False, task_id=99, action="drop"); step(m, "update_task", ok=False, task_id=7, action="comment")
    step(m, "add_task", title="dated"); last = int(re.search(r"#(\d+)", m.text(out[-1])).group(1))
    for when in ("today", "Tomorrow", " friday ", "fri 3pm", "mon 12am", "Sunday 12pm", "wed 9:05 PM", "thu 15:04", "2027-03-14", "2027-03-14 1:59am", "2027-03-14 3am", "2027-11-07 1:30am", "2027-11-07 2am", "2045-07-01 3pm", "2045-12-01 3pm", "2036-02-29 0:00", "2500-01-01 9am", "2300-07-01", "in 2h", "in 1h30m", "2027-06-01T10:00:00Z", "2027-01-01T03:00:00+09:00", "2020-01-01 5pm", "today 0:01", "clear"):
        step(m, "update_task", task_id=last, action="due", when=when); step(m, "list_tasks")
    for when in ("", "someday", "2027-02-30", "2027-03-14 2:30am", "fri 25:00", "fri 13pm", "fri 3", "in -2h", "in a bit", "today 3:4pm", "2027-1-2", "2027-06-01T10:00Z", "fri 3 pm x"): step(m, "update_task", ok=False, task_id=last, action="due", when=when)
    step(m, "update_task", task_id=last, action="drop", message="why"); step(m, "get_task", task_id=last); step(m, "ask", to="instinct", message="small", quiet=True, wait_seconds=1); look(); step(k, "check_inbox")
    for a in ({}, dict(title=""), dict(title=1), dict(title="x", every="1h"), dict(title="x", for_owner=True, to="instinct"), dict(title="x", for_owner=True, every="1h"), dict(title="x", every="1", to="instinct"), dict(title="x", every="1m", to="instinct"), dict(title="x", due="never"), dict(title="x", source="Bad Name")): step(m, "add_task", ok=False, **a)
    step(m, "get_task", ok=False, task_id=99); step(m, "get_task", ok=False); step(k, "tell_task_notices", ok=False, notice_ids=[]); step(k, "tell_task_notices", ok=False, notice_ids=["0" * 20]); step(m, "tell_task_notices", ok=False, notice_ids=[1]); step(m, "tell_task_notices", ok=False)
    return out + [m.close(), i.close(), k.close()]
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
class Replies(http.server.BaseHTTPRequestHandler):
    "A stand-in relay that has a new reply at every look."
    protocol_version = "HTTP/1.1"; n = itertools.count()
    def log_message(self, *a): pass
    def go(self):
        self.rfile.read(int(self.headers.get("Content-Length") or 0)); o = {}
        if self.path.startswith("/v1/poll"): o = {"requests": [], "replies": [{"status": "answered", "request": {"id": f"r{next(self.n)}", "to": "b", "kind": "ask"}, "reply": {"from": "b", "status": "answered", "body": "x", "generation": 1}}]}
        d = json.dumps(o).encode(); self.close_connection = True
        try: self.send_response(200); self.send_header("Content-Length", str(len(d))); self.send_header("Connection", "close"); self.end_headers(); self.wfile.write(d)
        except OSError: pass
    do_GET = do_POST = do_PUT = do_DELETE = go
class Server(http.server.ThreadingHTTPServer): request_queue_size = 256; daemon_threads = True
def crowd(b, r):
    # Calls that end together must not end the session, also while replies are
    # shown. A race here shows in most runs, not in all.
    s = Server(("127.0.0.1", 0), Replies); threading.Thread(target=s.serve_forever, daemon=True).start()
    def session(_):
        h = Host(b, f"http://127.0.0.1:{s.server_port}"); h.hello(); n = 1
        try:
            for _ in range(150):
                calls = [("check_inbox", {}) if i % 3 == 0 else ("lease", {"action": "none", "resource": "x"}) for i in range(24)]
                h.raw("".join(json.dumps({"jsonrpc": "2.0", "id": (n := n + 1), "method": "tools/call", "params": {"name": t, "arguments": a}}) + "\n" for t, a in calls).encode())
                for _ in calls:
                    if isinstance(got := h.read(), str): return got
            return "lived"
        except BrokenPipeError: return "<eof>"
        finally: h.p.kill(); h.p.wait()
    with concurrent.futures.ThreadPoolExecutor(4) as pool: got = list(pool.map(session, range(4)))
    s.shutdown()
    # Two programs that lose a session alike are not a match.
    if got != ["lived"] * 4: raise Exception(f"sessions ended {got}")
    return got
def record(b, r):
    h = Host(b, r.instinct); h.hello(); h.ask("tools/list"); h.tool("list_agents"); h.close(); time.sleep(.2)
    ls = h.launches()
    return [len(ls), [{k: v if k in ("version", "framing", "client", "tool_calls") else bool(v) for k, v in l.items() if k != "parent"} for l in ls]]
def no_relay(b, r):
    e = {"HOME": tempfile.mkdtemp(), "PATH": os.environ["PATH"]}
    p = subprocess.run([b, "mcp"], env=e, input="", capture_output=True, text=True, timeout=30); return [p.returncode, p.stdout, p.stderr]
only = sys.argv[4:]
bad = 0
for t in [handshake, versions, discover, modern, framed, errors, conversation, everyday, files, attachments, groups, follow_on, team, tasks, parallel, burst, crowd, record, no_relay]:
    if only and t.__name__ not in only: continue
    got = []
    for b in (go, other):
        with Relay(**({"TINCAN_TESTRELAY_TEAM": "1"} if t in (team, tasks) else {})) as r:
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
