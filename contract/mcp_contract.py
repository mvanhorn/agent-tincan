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
        while not (os.path.exists(out) and open(out).read().count("\n") == 2):
            if self.p.poll() is not None or time.time() > end: raise SystemExit("the test relay did not start")
            time.sleep(.02)
        self.muse, self.instinct = open(out).read().split(); return self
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
for t in [handshake, versions, discover, framed, errors, conversation, parallel, burst, record, no_relay]:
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
