"""Runs `mcp` in two tincan binaries inside a make-believe Claude Code session
and compares what each writes to the session's socket and tells the relay.

Usage: claude_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
This process plays Claude Code: every window gets a session registry and a
socket of its own under a temporary directory, never the ones in ~/.claude.
The scenarios spend most of their time waiting, so they run side by side.
LONG=1 runs only the one that takes six minutes. ONLY=busy,pings picks some.
"""
import concurrent.futures, fcntl, http.client, http.server, os, signal, socket, sys, threading
import datetime as dt

exec(open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "mcp_contract.py")).read().split("bad = 0\n")[0])
TOKEN = "secret-<&>-token"
RECHECK = 15  # how often a window with something waiting looks again


class Front:
    "Stands between a window and its relay and writes down every call."
    def __init__(self, relay, script=None):
        self.calls, self.lock, front = [], threading.Lock(), self
        class H(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *a): pass
            def serve(self):
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                with front.lock: front.calls.append((self.command, self.path, self.headers.get("X-Tincan-Features"), body.decode(), self.headers.get("X-Tincan-Session")))
                try:
                    if script: code, headers, out = script(self.command, self.path, body)
                    else:
                        c = http.client.HTTPConnection(relay.split("//")[1], timeout=90)
                        c.request(self.command, self.path, body or None, {k: v for k, v in self.headers.items() if k.lower() not in ("host", "connection")})
                        r = c.getresponse(); code, headers, out = r.status, r.getheaders(), r.read()
                    self.send_response(code)
                    for k, v in headers:
                        if k.lower().startswith("x-tincan") or k.lower() == "content-type": self.send_header(k, v)
                    if code != 204: self.send_header("Content-Length", str(len(out)))
                    self.end_headers(); self.wfile.write(out if code != 204 else b"")
                except OSError: self.close_connection = True
            do_GET = do_POST = do_PUT = do_DELETE = serve
        class S(http.server.ThreadingHTTPServer):
            daemon_threads, request_queue_size = True, 64
            def handle_error(self, *a): pass
        self.s = S(("127.0.0.1", 0), H); self.url = f"http://127.0.0.1:{self.s.server_port}"
        threading.Thread(target=self.s.serve_forever, daemon=True).start()
    def seen(self, part, since=0):
        with self.lock: return [c for c in self.calls[since:] if part in c[1]]
    def polls(self, since=0):
        "The distinct looks at the inbox in order, with the features each names."
        out = []
        for m, p, f, b, s in self.seen("/v1/poll", since):
            if not out or out[-1] != [m, p, f]: out.append([m, p, f])
        return out
    def busy(self): return [[c[0], json.loads(c[3])["busy"]] for c in self.seen("/self/status")]
    # Go also asks whoami as it starts, to learn the relay's key. Blood leaves
    # that to Go, and only when the config says it is due.
    def others(self): return sorted({(c[0], re.sub(r"[0-9a-f]{20}", "<id>", c[1]), c[2]) for c in self.calls if not re.search("/v1/poll|/self/|/whoami", c[1])})


serial = iter(range(10**6))
class Window(Host):
    """One Claude Code window. `home` is shared by the windows of one agent.
    `sock` is what is at the socket path: listen, refuse or missing."""
    def __init__(self, binary, relay, home=None, status="idle", args=(), shell=False, sock="listen", script=None, entry=None, env=None, conf=None):
        self.framed, self.buf, self.n, self.turns, self.at = False, b"", 0, [], []
        self.home = home or tempfile.mkdtemp(); self.conf = conf or tempfile.mkdtemp(); self.front = Front(relay, script)
        self.path = f"{tempfile.tempdir}/s{next(serial)}"; self.err = open(tempfile.mktemp(), "w+")
        if sock != "missing":
            l = socket.socket(socket.AF_UNIX); l.bind(self.path)
            if sock == "refuse": l.close()
            else: l.listen(8); threading.Thread(target=self.hear, args=(l,), daemon=True).start()
        self.reg = {"pid": os.getpid(), "sessionId": "11111111-2222-3333-4444-555555555555", "status": status, "procStart": "Thu Dec 24 03:00:00 2026", "messagingSocketPath": self.path, "version": "2.1", **(entry or {})}
        os.mkdir(self.conf + "/sessions"); self.save()
        e = {"HOME": self.home, "PATH": os.environ["PATH"], "TINCAN_RELAY": self.front.url, "CLAUDECODE": "1", "CLAUDE_CODE_ENTRYPOINT": "cli",
             "CLAUDE_CONFIG_DIR": self.conf, "CLAUDE_CODE_MESSAGING_SOCKET": self.path, "CLAUDE_CODE_MESSAGING_TOKEN": TOKEN, **(env or {})}
        cmd = [binary, "mcp", *args]
        if shell: cmd = ["/bin/sh", "-c", '"$@"; exit $?', "sh", *cmd]
        self.p = subprocess.Popen(cmd, env={k: v for k, v in e.items() if v is not None}, stdin=-1, stdout=-1, stderr=self.err, cwd=self.home)
    def save(self, **new):
        self.reg.update(new); f = f"{self.conf}/sessions/{os.getpid()}.json"
        with open(f + ".new", "w") as o: json.dump(self.reg, o)
        os.replace(f + ".new", f)
    def hear(self, l):
        while True:
            c, _ = l.accept(); got = b""
            while d := c.recv(65536): got += d
            self.at.append(time.time()); self.turns.append([json.loads(l) for l in got.decode().split("\n")[:-1]] if got.endswith(b"\n") else got.decode())
    def said(self): return open(self.err.name).read()


def until(what, seconds=30):
    end = time.time() + seconds
    while time.time() < end:
        if what(): return True
        time.sleep(.05)
    return False
def ready(*ws):
    for w in ws: assert until(lambda: w.front.seen("socket-wake") or any("socket-wake" in (c[2] or "") for c in w.front.calls), 10), "never looked for waiting work: " + w.said()
def record(home):
    d = next((os.path.join(d, "socket-wake") for d, sub, _ in os.walk(home) if "socket-wake" in sub), None)
    if not d: return None
    at = lambda s: dt.datetime.fromisoformat(re.sub(r"(\.\d{6})\d*|(?<=:\d\d)(?=[Z+-])", lambda m: (m.group(1) or ".000000"), re.sub(r"\.(\d+)", lambda m: "." + m.group(1).ljust(6, "0"), s)).replace("Z", "+00:00"))
    files = sorted([f, oct(os.stat(f"{d}/{f}").st_mode & 0o777)] for f in os.listdir(d))
    keys = json.load(open(d + "/agent.json")) if os.path.isfile(d + "/agent.json") else {}
    return [oct(os.stat(d).st_mode & 0o777), files, sorted([k, "new" if time.time() - at(v).timestamp() < 60 else "old"] for k, v in keys.items())]
def hidden(x):
    "Request ids and queue revisions differ on every run."
    return re.sub(r"@\d+", "@<rev>", re.sub(r"[0-9a-f]{20}", "<id>", json.dumps(x)))


def three_windows(b, r):
    "One request with three windows open, two of `b` and one of Go, starts one turn. So does the next one."
    home = tempfile.mkdtemp(); ws = [Window(x, r.muse, home) for x in (b, go, b)]; [w.hello() for w in ws]; ready(*ws)
    i = Host(go, r.instinct); i.hello(); turns = lambda: [t for _, t in sorted((x for w in ws for x in zip(w.at, w.turns)), key=lambda x: x[0])]
    i.tool("ask", to="muse", message="one", wait_seconds=1); assert until(turns, 5), "no turn started"
    time.sleep(RECHECK + 3); first = turns(); assert len(first) == 1, first
    i.tool("ask", to="muse", message="two", urgent=True, wait_seconds=1); assert until(lambda: len(turns()) > 1, RECHECK + 5)
    time.sleep(3); assert len(turns()) == 2, turns()
    return [turns(), hidden(record(home)), [w.front.polls() for w in ws], [w.front.others() for w in ws], [w.close() for w in ws]]
def own_reply(b, r):
    "A reply goes to the window that asked, whichever program each window runs."
    out = []
    for asks, waits in ((b, go), (go, b), (b, b)):
        home = tempfile.mkdtemp(); a, w = Window(asks, r.muse, home), Window(waits, r.muse, home); a.hello(); w.hello(); ready(a, w)
        i = Host(go, r.instinct); i.hello()
        id = ident(a.text(a.tool("ask", to="instinct", message="green?", wait_seconds=1))); i.tool("check_inbox"); i.tool("reply", request_id=id, message="green")
        assert until(lambda: a.turns, 5), "the asking window was not told"
        time.sleep(1); assert not w.turns and len(a.turns) == 1, (a.turns, w.turns)
        got = a.tool("check_inbox"); assert "green" in a.text(got), got
        assert until(lambda: a.front.seen("/replies/ack"), 5), "the reply was never marked read"
        out += [a.turns, hidden(record(home)), a.front.polls(), a.front.others(), w.front.polls(), a.close(), w.close(), i.close()]
    return out
def helper_reply(b, r):
    "The same for an ask that only Go can send."
    home = tempfile.mkdtemp(); a, w = Window(b, r.muse, home), Window(b, r.muse, home); a.hello(); w.hello(); ready(a, w); i, g = Host(go, r.instinct), Host(go, r.grokbot); i.hello(); g.hello()
    # Go decides what a name given twice within an argument means.
    a.raw(b'{"jsonrpc":"2.0","id":"twice","method":"tools/call","params":{"name":"ask","arguments":{"to":"instinct","message":"both?","wait_seconds":1,"then":{"to":"grokbot","message":"no","message":"and then"}}}}\n'); x = a.read(); assert x["id"] == "twice" and not x["result"].get("isError"), x
    assert b == go or subprocess.run(["pgrep", "-P", str(a.p.pid)], capture_output=True).stdout, "no helper made the call"
    id = ident(i.text(i.tool("check_inbox"))); i.tool("reply", request_id=id, message="yes")
    assert until(lambda: a.turns, 5); time.sleep(1); assert not w.turns, w.turns
    return [a.turns, a.close(), w.close()]
def busy(b, r):
    "A busy session is left alone and told once it is idle."
    w = Window(b, r.muse, status="busy"); w.hello(); ready(w); i = Host(go, r.instinct); i.hello()
    i.tool("ask", to="muse", message="when free", wait_seconds=1); time.sleep(3); assert not w.turns, w.turns
    roster = re.search(r"muse.*?status=\w+", i.text(i.tool("list_agents"))).group()
    w.save(status="idle"); assert until(lambda: w.turns, RECHECK + 5), "not told once idle"; time.sleep(6)
    return [w.turns, roster, w.front.busy(), w.front.polls(), w.close()]
def refused(b, r):
    "Only a process whose parent is the registered session may push into it."
    out = []; i = Host(go, r.instinct); i.hello()
    cases = [dict(shell=True), dict(entry={"pid": 1}), dict(entry={"messagingSocketPath": "/tmp/other"}), dict(env={"CLAUDE_CODE_MESSAGING_SOCKET": None}), dict(args=["--wake-socket=false"])]
    ws = [Window(b, r.muse, **c) for c in cases]; [w.hello() for w in ws]
    i.tool("ask", to="muse", message="anyone?", wait_seconds=1); time.sleep(3)
    for c, w in zip(cases, ws):
        assert not w.turns, (c, w.turns); w.tool("list_agents")
        out += [json.dumps(c), w.front.polls(), w.front.others(), w.front.busy(), record(w.home), "socket wake off" in w.said(), TOKEN in w.said(), w.close()]
    return out
def reused_pid(b, r):
    "A later process with the session's id is not the session."
    w = Window(b, r.muse); w.hello(); ready(w); w.save(procStart="Thu Dec 24 09:00:00 2026"); i = Host(go, r.instinct); i.hello()
    i.tool("ask", to="muse", message="hello?", wait_seconds=1); time.sleep(RECHECK + 3); assert not w.turns, w.turns
    return [w.front.polls(), w.front.busy(), w.close()]
def moved_socket(b, r):
    "A session that now listens elsewhere gets nothing at the old path, and is told once it is back."
    w = Window(b, r.muse); w.hello(); ready(w); w.save(messagingSocketPath=w.path + "-new"); i = Host(go, r.instinct); i.hello()
    i.tool("ask", to="muse", message="hello?", wait_seconds=1); time.sleep(3); assert not w.turns, w.turns
    w.save(messagingSocketPath=w.path); assert until(lambda: w.turns, RECHECK + 5), "not told once back"
    return [w.turns, w.front.busy(), w.close()]
def bad_socket(kind):
    def run(b, r):
        w = Window(b, r.muse, sock=kind); w.hello(); ready(w); i = Host(go, r.instinct); i.hello(); i.tool("ask", to="muse", message="hello?", wait_seconds=1)
        assert until(lambda: w.said().count("push:") > 2, 2 * RECHECK + 10), w.said(); time.sleep(1); n = len(w.front.calls); time.sleep(RECHECK + 2)
        w.tool("list_agents"); assert not w.front.polls(n), "still looks for work it cannot announce"
        return [w.said().count("push:"), TOKEN in w.said(), w.front.polls(), w.front.others(), hidden(record(w.home)), w.close()]
    run.__name__ = kind + "_socket"; return run
def recovery(b, r):
    "A session whose socket failed is woken again once the socket works, which is looked at every five minutes."
    w = Window(b, r.muse, sock="missing"); w.hello(); ready(w); i = Host(go, r.instinct); i.hello(); i.tool("ask", to="muse", message="hello?", wait_seconds=1)
    assert until(lambda: w.said().count("push:") > 2, 2 * RECHECK + 10), w.said(); n = len(w.front.calls)
    l = socket.socket(socket.AF_UNIX); l.bind(w.path); l.listen(8); threading.Thread(target=w.hear, args=(l,), daemon=True).start()
    time.sleep(270); assert not w.turns, "tried the socket too soon"
    assert until(lambda: w.turns, 60), "never tried the socket again"
    return [w.turns, w.front.polls(n), len(w.front.seen("/whoami", n)), w.close()]
def ending(b, r):
    "A window that ends while busy says it is not, however it ends."
    out = []
    for end in ("close", signal.SIGTERM, signal.SIGINT):
        w = Window(b, r.muse); w.hello(); assert until(lambda: len(w.front.busy()) == 1, 5); w.save(status="busy"); assert until(lambda: len(w.front.busy()) == 2, 8), "busy was not reported"
        # A report counts once its answer is in.
        time.sleep(.5); t = time.time(); code = w.close() if end == "close" else (w.p.send_signal(end), w.p.wait(15))[1]
        out += [w.front.busy(), code, time.time() - t < 3, [bool(l.get("ended")) for l in w.launches()]]
    w = Window(b, r.muse); w.hello(); time.sleep(1); return out + [w.close(), w.front.busy()]
def pings(b, r):
    "A ping is answered without a turn."
    w = Window(b, r.muse); w.hello(); ready(w); time.sleep(.5); c = http.client.HTTPConnection(r.instinct.split("//")[1])
    c.request("POST", "/v1/send", json.dumps({"to": "muse", "body": "", "kind": "ping"}), {"Content-Type": "application/json", "X-Tincan-Features": "ping"}); id = json.load(c.getresponse())["id"]
    assert until(lambda: w.front.seen(id + "/reply"), 10), "no pong"; time.sleep(1); assert not w.turns, w.turns
    return [w.front.seen(id + "/reply")[0][3], w.front.others(), w.close()]
def title(b, r):
    "--share-title shows the session's title and takes it down at the end."
    out = []
    for lines in ([{"type": "ai-title", "aiTitle": "first"}, {"type": "ai-title", "aiTitle": "Fix  the\tbuild ‮é世 " + "x" * 150}], [{"type": "custom-title", "customTitle": "Mine"}, {"type": "ai-title", "aiTitle": "not this"}], [{"type": "user", "note": 'not a "x-title" record'}], None):
        conf = tempfile.mkdtemp()
        if lines is not None:
            os.makedirs(conf + "/projects/-tmp-x"); big = [{"type": "user", "text": "x" * 200000 + '-title"'}]
            with open(conf + "/projects/-tmp-x/11111111-2222-3333-4444-555555555555.jsonl", "w") as f: f.write("".join(json.dumps(l) + "\n" for l in big + lines + big) + "not json -title\"\n")
        w = Window(b, r.muse, args=["--share-title"], conf=conf); w.hello(); time.sleep(1.5)
        out += [[c[0], c[3]] for c in w.front.seen("/self/working-on")] + [w.close()] + [[c[0], c[3]] for c in w.front.seen("/self/working-on")]
    return out


# What a relay may say, one look after another. A relay of its own answers each
# look at once, so rare states need no waiting: `waiting` is 0 although things
# are listed, because a window rests between looks while that is above 0.
AGO = lambda **k: (dt.datetime.now(dt.timezone.utc) - dt.timedelta(**k)).isoformat()
def W(pending=(), replies=(), **k): return {"waiting": 0, "queued": len(pending), "pending": list(pending), "replies": list(replies), **k}
def Q(id, sender="ann", rev=1, **k): return {"id": id, "from": sender, "kind": "ask", "rev": rev, **k}
def A(id, generation=1, to="bob"): return {"request": {"id": id, "to": to, "from": "muse", "kind": "ask", "body": "x"}, "status": "answered", **({"reply": {"generation": generation, "body": "y"}} if generation is not None else {})}
def scripted(b, looks, **window):
    "Gives one window `looks` and returns, for each, the turns it started and the record after it."
    out, last, over = [], [0], threading.Event(); end = threading.Event(); todo = iter(looks); w = None; met = threading.Event()
    def note():
        time.sleep(.08); n = len(w.turns); out.append([w.turns[last[0]:n], record(w.home)]); last[0] = n
    def script(method, path, body):
        J = lambda code, v: (code, [("Content-Type", "application/json")], json.dumps(v).encode())
        if "/v1/poll" in path:
            if end.is_set(): over.wait(60); return J(200, W())
            # Only one thread may read the window's answers, and hello does first.
            met.wait(60); note(); look = next(todo, None)
            if look is None: end.set(); over.wait(60); return J(200, W())
            if callable(look): look = look(w)
            return look if isinstance(look, tuple) else J(200, look)
        if "/claim" in path and "lost" in path: return J(500, {"error": "no"})
        if "/claim" in path and "taken" in path: return J(409, {"error": "taken"})
        if path == "/v1/send": return J(200, {"id": "aaaaaaaaaaaaaaaaaaaa", "to": "bob", "from": "muse", "kind": "ask"})
        if path == "/v1/capabilities": return J(200, {})
        return J(200, {"request": {"id": "x"}, "status": "queued"} if "wait=" in path else {})
    w = Window(b, "", script=script, **window); w.hello(); met.set(); done = end.wait(60)
    calls = [[c[0], c[1], c[2]] for c in w.front.calls if not re.search("/self/|/whoami", c[1])]; polls = len(w.front.seen("/v1/poll"))
    if done: time.sleep(.3)
    extra = [len(w.front.seen("/v1/poll")) - polls]; w.p.stdin.close(); code = w.p.wait(15); over.set()
    return out + [calls, done, code] + extra
def seed(look, **keys):
    "Puts `keys` in the record as another window would, then gives `look`."
    def do(w):
        d = next(os.path.join(d, "socket-wake") for d, sub, _ in os.walk(w.home) if "socket-wake" in sub)
        json.dump(keys["keys"], open(d + "/agent.json", "w")) if not isinstance(keys["keys"], str) else open(d + "/agent.json", "w").write(keys["keys"]); return look
    return do
def state(look, **reg):
    def do(w): w.save(**reg); return look
    return do
def deliveries(b, r):
    "Which items are new to this machine, against queues, revisions, generations and the shared record."
    a, z = Q("a"), Q("z", "zed", urgent=True)
    return scripted(b, [
        W(), W([a, z]), W([a, z]), W([Q("a", rev=2), z]), W([z]), W([Q("a", rev=2), z]), W([z], queued=5), W([Q("a", rev=2), z]), W([z], hidden=1, hidden_ids=["a"]), W([Q("a", rev=2), z]), W([z], hidden=2, hidden_ids=["q"]), W([Q("a", rev=2), z]), W(), W([Q("n", rev=0)]), W([Q("n", rev=0)]),
        W(queued=3), W(queued=3), W(queued=4), W(), W(queued=3, urgent=2), W(),
        W(replies=[A("m")]), W(replies=[A("m")]), W(replies=[A("m", 2)]), W(replies=[A("m", None), A("k", 1, "cat")]), W([a], [A("k", 7, "cat"), A("j", 1, "ann")], urgent=3), W([Q("b", ""), Q("c", "ann"), Q("d", "ann", urgent=True)], urgent=1),
        W(), seed(W([Q("s", rev=5)]), keys={"q:s": AGO(seconds=1)}), seed(W([Q("s", rev=5)]), keys={"q:s": AGO(seconds=1), "v:s@4": AGO(seconds=1)}), seed(W([Q("s", rev=5)]), keys="{broken"), seed(W([Q("s", rev=5)]), keys={"q:s": 7}),
        seed(W([Q("s")], [A("m")]), keys={"q:s": AGO(minutes=6), "v:s@1": AGO(minutes=6), "r:m#1": AGO(minutes=20), "r:gone#1": AGO(minutes=9), "r:old#1": AGO(minutes=11), "q:far": AGO(minutes=3), "other": AGO(minutes=1)}), seed(W(queued=2), keys={"q#2": AGO(minutes=11)}),
        seed(W(), keys={"q:later": (dt.datetime.now(dt.timezone.utc) + dt.timedelta(minutes=2)).isoformat()}), W([a], hidden=0),
        state(W([Q("busy1")], [A("busy2")]), status="busy"), state(W([Q("busy1")]), status="idle"), state(W([Q("p")]), pid=1), state(W([Q("p")]), pid=os.getpid(), procStart="other"), state(W([Q("p")]), procStart="Thu Dec 24 03:00:00 2026"),
        W([{"id": "ping1", "from": "ann", "kind": "ping"}, Q("beside")], pings=1), W([{"id": "taken1", "from": "ann", "kind": "ping"}], pings=1), W([{"id": "lost1", "from": "ann", "kind": "ping"}], pings=1),
        (500, [], b'{"error":"boom"}'), W([Q("after")]), (200, [], b"not json"), W([Q("after2")]), W([Q("upgrade")], upgrade_available="v99.0.0"),
    ])
def own_and_shared(b, r):
    "This window's own reply goes first, and the rest waits for the next look."
    def asked(w):
        w.tool("ask", to="bob", message="q", wait_seconds=1); return W([Q("t")], [A("aaaaaaaaaaaaaaaaaaaa"), A("else")])
    own = "aaaaaaaaaaaaaaaaaaaa"
    return scripted(b, [asked, W([Q("t")], [A(own), A("else")]), W([Q("t")], [A(own), A("else")]), state(W([], [A(own, 2)]), status="busy"), state(W([], [A(own, 2)]), status="idle"), W(), seed(W([], [A(own, 3)]), keys={"r:%s#3" % own: AGO(seconds=1)}), W([], [A(own, 3)])])
def lock(b, r):
    "Another window's lock is waited out. A lock or record that cannot be made ends the wake after three tries."
    held = []
    def take(w):
        d = next(os.path.join(d, "socket-wake") for d, sub, _ in os.walk(w.home) if "socket-wake" in sub); f = open(d + "/agent.lock", "a"); fcntl.flock(f, fcntl.LOCK_EX); held.append((d, f)); return W([Q("a")])
    def give(w): held[0][1].close(); return W([Q("a")])
    def block(name):
        def do(w):
            d = held[0][0]; os.path.isfile(d + name) and os.remove(d + name); os.mkdir(d + name); return W([Q("new" + name)])
        return do
    def clear(name, look):
        def do(w): os.rmdir(held[0][0] + name); return look
        return do
    out = scripted(b, [W([Q("first")]), take, W([Q("a")]), give, block("/agent.json.tmp"), W([Q("y")]), clear("/agent.json.tmp", W([Q("y")])), block("/agent.lock"), W([Q("y1")])])
    return [json.loads(json.dumps(out).replace(tempfile.tempdir, "<tmp>"))]


bad = 0
tests = [three_windows, own_reply, helper_reply, busy, refused, reused_pid, moved_socket, bad_socket("missing"), bad_socket("refuse"), ending, pings, title, deliveries, own_and_shared, lock]
if os.environ.get("LONG"): tests = [recovery]
if os.environ.get("ONLY"): tests = [t for t in tests if t.__name__ in os.environ["ONLY"].split(",")]
def attempt(t, b):
    with Relay() as r:
        try: return [scrub(json.dumps(x, sort_keys=True)).replace(tempfile.tempdir, "<tmp>") for x in t(b, r)]
        except Exception as e: return [f"broken by {b}: {type(e).__name__}: {e}"]
with concurrent.futures.ThreadPoolExecutor(2 * len(tests)) as pool:
    runs = [(t, pool.submit(attempt, t, go), pool.submit(attempt, t, other)) for t in tests]
    for t, *got in runs:
        got = [g.result() for g in got]; ok = got[0] == got[1] and not got[0][0].startswith("broken by"); bad += not ok
        print(("ok   " if ok else "FAIL ") + t.__name__, flush=True)
        if os.environ.get("SHOW"): print("\n".join("       " + x[:1500] for x in got[0]))
        if ok: continue
        for g in got:
            if g[0].startswith("broken by"): print("      ", g[0][:900])
        for n, (x, y) in enumerate(zip(*got)):
            if x != y:
                k = next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y)))
                print("       part", n); print("       go:   ", x[max(0, k - 160):k + 340]); print("       other:", y[max(0, k - 160):k + 340])
        if len(got[0]) != len(got[1]): print("       lengths", len(got[0]), len(got[1]))
sys.exit(bool(bad))
