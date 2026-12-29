"""Runs the T3 Code bridge of two tincan binaries and compares them.

Usage: t3_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Everything is on loopback in temporary homes: a relay of its own for each binary
and a stand-in for the T3 Code server. The programs run without tincan-go
beside them, so what the other binary says is its own.
"""
import atexit, base64, collections, concurrent.futures, hashlib, http.client, http.server, json, os, queue, re, select, shutil, signal, socketserver, ssl, subprocess, sys, tempfile, threading, time, urllib.error, urllib.parse, urllib.request

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = os.path.realpath(tempfile.mkdtemp(prefix="tincan-contract-"))
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other, relaybin = map(os.path.abspath, sys.argv[1:4])


# A program looks through this machine's tailnet for a relay that does not
# answer. Every one here is given a tailnet with nobody in it instead.
class Tailnet(http.server.BaseHTTPRequestHandler):
    def address_string(self): return "here"
    def log_message(self, *a): pass
    def do_GET(self): self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers(); self.wfile.write(b"{}")
class TailnetServer(socketserver.ThreadingUnixStreamServer):
    daemon_threads = True
    def handle_error(self, *a): pass
TAILNET = tempfile.tempdir + "/ts"
threading.Thread(target=TailnetServer(TAILNET, Tailnet).serve_forever, daemon=True).start()

THREAD = "3f2b8c1e-aaaa-4bbb-8ccc-0123456789ab"


# The bridges that were started, each leading a group of its own: a program can
# be a wrapper that leaves the real one behind when it alone is ended.
BRIDGES = []
def stop(p, how):
    try: os.killpg(p.pid, how)
    except (ProcessLookupError, PermissionError): pass
def stop_all():
    for p in BRIDGES: stop(p, signal.SIGKILL)
atexit.register(stop_all)


def scrub(s, home):
    "Hide values that differ on every run: ids, times, ports and paths."
    if re.search(r"listed [1-9]\d* (tailnet )?peers", s): print("FAIL: a program looked for a relay on the real tailnet"); stop_all(); os._exit(1)
    s = s.replace(home, "<home>")
    s = re.sub(r"\b[0-9a-f]{20}\b", "<id>", s)
    s = re.sub(r"\bgroup-[A-Z2-7]{26}\b", "<group>", s)
    s = re.sub(r"\bcli-\d{16,}\b", "cli-<n>", s)
    s = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)", lambda m: m.group() if m.group() in KNOWN else "<time>", s)
    s = re.sub(r"(127\.0\.0\.1|localhost)(:|%3A)\d+", r"<\1>", s).replace("https://<localhost>", "http://<localhost>")
    # Only Go says what its JSON library stumbled on.
    s = re.sub(r"unexpected end of JSON input|invalid character '.+?' (looking for beginning of|after|in) [a-z :]+( ?\(expecting '.'\))?", "it is not valid JSON", s)
    s = re.sub(r'json: cannot unmarshal[^\n]*?(?=",?\n|\n|$)', "it is not valid JSON", s)
    # Only Go says that there is no tailnet to look for a relay in, and each
    # saves the address of one that moved in a config of its own choice.
    s = re.sub(r"(?m)^[^\n]*(did not answer; listed 0 tailnet peers via localapi, none proved the relay key|tincan: the relay moved from [^\n]*)\n", "", s)
    s = re.sub(r'(unreachable as \S+: )(Get .*?connection refused|the relay cannot be reached)', r"\1no way there", s)
    s = re.sub(r"\b([A-Z2-7]{26}|[0-9a-f]{32})\b", "<key>", s)
    s = re.sub(r"\b(REPLY|TASK) [A-Z2-7]{16}\b", r"\1 <mark>", s)
    s = re.sub(r"\bGUEST [0-9a-f]{16}\b", "GUEST <mark>", s)
    s = re.sub(r"\b\d\d:\d\d\b", "<clock>", s)
    return re.sub(r"\b(just now|\d+s( ago)?)", "<age>", s)


# Times a case put in a file itself, which a program must keep or act on.
START, KNOWN = time.time(), {"0001-01-01T00:00:00Z"}
def moment(days):
    t = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(START + days * 86400)); KNOWN.add(t); return t


ident = lambda s: re.search(r"\b[0-9a-f]{20}\b", s).group()


def at(relay):
    "The environment of another agent, one with no config."
    return {"TINCAN_RELAY": relay, "TINCAN_CONFIG": "/nonexistent/client.json"}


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


class Runner:
    def __init__(self, binary):
        self.home, self.log = os.path.realpath(tempfile.mkdtemp()), []
        self.is_go = binary == go
        # Alone in a folder, with a tincan-go that only says it was asked.
        self.binary = self.home + "/bin/tincan"; os.mkdir(self.home + "/bin"); subprocess.run(["cp", binary, self.binary], check=True)
        if binary != go: self.stand_in(self.home + "/bin/tincan-go", "#!/bin/sh\necho 'handed to Go' >&2\nexit 97\n")
        self.t3 = self.home + "/.config/tincan"; os.makedirs(self.t3, 0o700)
        self.usual = self.home + ("/Library/Application Support/tincan" if sys.platform == "darwin" else "/.config/tincan"); os.makedirs(self.usual, 0o700, exist_ok=True)

    # By another process: a program that is open for writing in this one, or in a
    # child it starts meanwhile, cannot be run on Linux.
    def stand_in(self, path, text): subprocess.run(["sh", "-c", 'cat > "$0" && chmod 755 "$0"', path], input=text, text=True, check=True)

    def environ(self, **more): return {"HOME": self.home, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR": tempfile.tempdir, "TS_SOCKET": TAILNET, **more}

    def write(self, path, value, mode=0o600):
        open(path, "w").write(value if isinstance(value, str) else json.dumps(value)); os.chmod(path, mode); return path

    def config(self, path, relay, agent): return self.write(path, {"relay": relay, "agent": agent, "relay_key": "k", "relay_info_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())})

    def note(self, what, *values): self.log.append((what, *(scrub(v if isinstance(v, str) else json.dumps(v, sort_keys=True, ensure_ascii=False), self.home) for v in values)))

    def __call__(self, *args, code=None, stdin="", **more):
        r = subprocess.run([self.binary, *args], env=self.environ(**more), cwd=self.home, input=stdin, capture_output=True, text=True, timeout=90)
        self.log.append((scrub(" ".join(args), self.home), r.returncode, scrub(r.stdout, self.home), scrub(r.stderr, self.home)))
        assert code is None or r.returncode == code, (args, r.returncode, r.stdout, r.stderr)
        return r.stdout

    def file(self, path):
        "Notes a file as it is, byte for byte, and who may read it and its folder."
        if not os.path.exists(path): self.note("no file " + os.path.basename(path)); return
        self.note(os.path.basename(path), oct(os.stat(path).st_mode), oct(os.stat(os.path.dirname(path)).st_mode), open(path, encoding="utf-8").read())


class Host:
    "An app with tincan as its MCP server."
    def __init__(self, run, **env):
        self.buf, self.n = b"", 0
        self.p = subprocess.Popen([run.binary, "mcp"], env=run.environ(**env), stdin=-1, stdout=-1, stderr=-3, cwd=run.home)
        self.greeting = self.ask("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "codex", "version": "1"}})
        self.send({"jsonrpc": "2.0", "method": "notifications/initialized"})
    def send(self, m): self.p.stdin.write(json.dumps(m).encode() + b"\n"); self.p.stdin.flush()
    def ask(self, method, params):
        self.n += 1; self.send({"jsonrpc": "2.0", "id": self.n, "method": method, "params": params}); end = time.time() + 60
        while b"\n" not in self.buf:
            assert select.select([self.p.stdout], [], [], max(0, end - time.time()))[0], "no answer"
            d = os.read(self.p.stdout.fileno(), 65536); assert d, "the server ended"
            self.buf += d
        line, _, self.buf = self.buf.partition(b"\n"); return json.loads(line)
    def tool(self, name, **a): return "\n".join(c.get("text", "") for c in self.ask("tools/call", {"name": name, "arguments": a})["result"]["content"])
    def close(self): self.p.stdin.close(); return self.p.wait(15)


class T3:
    """A stand-in for the T3 Code server. `say` holds what each tool or method
    answers: its result, or a function of its arguments. `calls` is what was asked."""
    def __enter__(self):
        self.say, self.calls, self.held, self.lock, t3 = {}, [], {}, threading.Lock(), self
        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *a): pass
            def answer(self, status, body, kind="application/json", **headers):
                body = body if isinstance(body, bytes) else body.encode() if isinstance(body, str) else json.dumps(body, ensure_ascii=False, separators=(",", ":")).encode()
                self.send_response(status); self.send_header("Content-Type", kind); self.send_header("Content-Length", str(len(body)))
                for k, v in headers.items(): self.send_header(k, v)
                self.end_headers(); self.wfile.write(body)
            def do_GET(self): self.do_POST()
            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0)); t3.serve(self, body)
        class Server(http.server.ThreadingHTTPServer):
            daemon_threads, request_queue_size = True, 64
            def handle_error(self, *a): pass
        self.server = Server(("127.0.0.1", 0), Handler); self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, args=(.05,), daemon=True).start(); return self

    def __exit__(self, *a): self.server.shutdown(); self.server.server_close()

    def serve(self, h, body):
        if h.path != "/mcp":
            with self.lock: self.calls.append((h.command, h.path, h.headers.get("Accept"), h.headers.get("Content-Type"), h.headers.get("Authorization"), body.decode("utf-8", "replace")))
            said = self.say.get(h.path, (404, "nothing here", "text/plain")); said = said(body.decode()) if callable(said) else said
            return h.answer(*said[:3], **(said[3] if len(said) > 3 else {})) if isinstance(said, tuple) else h.answer(200, said)
        q = json.loads(body); p = dict(q["params"]); meta = p.pop("_meta"); method, name = q["method"], p.get("name", ""); asked = p.get("arguments", p) if method == "tools/call" else p
        with self.lock: self.calls.append((name if method == "tools/call" else method, asked, q["jsonrpc"], meta, {k: h.headers.get(k) for k in ("Authorization", "Content-Type", "Accept", "MCP-Protocol-Version", "MCP-Method", "MCP-Name")}, h.command, h.path))
        said = self.say.get(name if method == "tools/call" else method, {})
        if callable(said): said = said(asked)
        if isinstance(said, tuple): return h.answer(*said[:3], **(said[3] if len(said) > 3 else {}))
        if isinstance(said, list) or hasattr(said, "__next__"): return self.stream(h, said)
        if method == "tools/call" and not (isinstance(said, dict) and ("content" in said or "structuredContent" in said or "isError" in said)): said = {"structuredContent": said, "content": [{"type": "text", "text": json.dumps(said)}]}
        h.answer(200, {"jsonrpc": "2.0", "id": q["id"], "result": said})

    def stream(self, h, items):
        "Server-sent events: text as it is, and the rest as notifications of [method, params]."
        h.close_connection = True; h.send_response(200); h.send_header("Content-Type", "text/event-stream; charset=utf-8"); h.send_header("Connection", "close"); h.end_headers()
        for i in items: h.wfile.write((i if isinstance(i, str) else "data: " + json.dumps({"jsonrpc": "2.0", "method": "notifications/events/" + i[0], "params": i[1]}) + "\n\n").encode()); h.wfile.flush()

    def hold(self, asked):
        "An event stream that stays open, for `say`. What `tell` is given goes into the last one of its kind."
        q = self.held[asked["name"]] = queue.Queue(); yield ["active", {"cursor": asked.get("cursor") or "start"}]
        while True:
            try: item = q.get(timeout=5)
            except queue.Empty: item = ["heartbeat", {}]
            if item is None: return
            yield item

    def tell(self, event, id, **data): self.held[event].put(["event", {"eventId": id, "cursor": "after-" + id, "data": {"type": event, **data}}])

    def asked(self):
        "The calls since the last look, told apart from another run's by nothing but the port."
        with self.lock: calls, self.calls = self.calls, []
        return calls


def failed(text): return {"isError": True, "content": [{"type": "text", "text": text}]}
def signed_in(run, t3, **more): return run.write(run.t3 + "/t3-auth.json", {"origin": t3.url, "token": "secret-token", **more})


def in_order(path):
    "The routes in a file by what was asked, as their ids are random."
    d = json.load(open(path)); assert all(k == r["request_id"] for k, r in d.get("routes", {}).items())
    return sorted(re.sub(r'"request_id": "[0-9a-f]{20}"|"(created|updated)_at": "\d{4}-[^"]*"', lambda m: m.group() if m.group().split('"')[3] in KNOWN else "<new>", json.dumps(r)) for r in d.get("routes", {}).values())


def routes_cli(run):
    "Asks from the command line in a T3 Code thread, filed for their late replies."
    with Relay() as r:
        own, beside, usual = run.t3 + "/t3.json", run.t3 + "/muse.json", run.usual + "/client.json"
        apart = run.home + "/apart"; os.mkdir(apart, 0o700)
        for path in (own, beside, usual, apart + "/muse.json"): run.config(path, r.muse, "muse")
        file, thread = run.t3 + "/t3-routes.json", {"T3CODE_THREAD_ID": f" {THREAD} "}
        ask = lambda *a, **env: run("ask", *a, **{**thread, **env})
        # Nothing here belongs to a bridge yet.
        ask("instinct", "hello", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.file(file)
        auth = lambda **a: run.write(run.t3 + "/t3-auth.json", {"origin": "http://127.0.0.1:1", "token": "secret", **a})
        auth(); run("ask", "instinct", "no thread", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.file(file)
        for config in (own, beside, usual, apart + "/muse.json"):
            ask("instinct", "from " + os.path.basename(os.path.dirname(config)), "--wait", "0s", TINCAN_CONFIG=config, code=0)
        ask("instinct", "with a flag", "--wait", "0s", "--config", beside, "--json", code=2)
        ask("instinct", "no config named", "--wait", "0s", code=0)
        ask("instinct", "a b\n\tc  \u00a0d <&> \"q\" ", "--wait", "0s", TINCAN_CONFIG=beside, code=0)
        for body in ("x" * 120, "x" * 121, "x" * 115 + "é世" + "y" * 20, "x" * 116 + "世" + "y" * 20): ask("instinct", body, "--wait", "0s", TINCAN_CONFIG=beside, code=0)
        ask("instinct", "a notice", "--notify", TINCAN_CONFIG=beside, code=0); ask("instinct,grokbot", "notices", "--notify", TINCAN_CONFIG=beside, code=0)
        ask("instinct,grokbot,nobody", "to several", "--wait", "0s", TINCAN_CONFIG=beside, code=2)
        ask("nobody", "refused", "--wait", "0s", TINCAN_CONFIG=beside, code=1)
        run.note("routes", in_order(file)); run.note("modes", oct(os.stat(file).st_mode), oct(os.stat(file + ".lock").st_mode), sorted(os.listdir(run.t3)))
        # One answered while the asker waits needs no route, and marks one there is.
        p = subprocess.Popen([run.binary, "ask", "grokbot", "answer at once", "--wait", "20s"], env=run.environ(TINCAN_CONFIG=beside, **thread), stdout=-1, text=True); os.remove(file)
        asked, end = [], time.time() + 30
        while not asked:
            assert time.time() < end, "the ask did not arrive"
            time.sleep(.1); inbox = subprocess.run([go, "inbox", "--json"], env=run.environ(**at(r.grokbot)), capture_output=True, text=True).stdout
            asked = [q["id"] for q in json.loads(inbox or "{}").get("requests") or [] if q["body"] == "answer at once"]
        run("reply", asked[0], "here", code=0, **at(r.grokbot))
        assert "here" in p.communicate(timeout=60)[0]; run.file(file)
        # What is in the file stays, but for what nothing has happened to for a week.
        full = dict(request_id="full", thread_id="t", to_agent="a", from_agent="b", from_config="/c.json", prompt_snippet="s <", delivered_gen=3, inline_done=True, notice=True, undeliverable=True, undeliverable_reason="forbidden", forward_pending=True, created_at=moment(-20), updated_at=moment(-6))
        run.write(file, {"routes": {"full": full, "old": {"request_id": "old", "created_at": moment(-9), "updated_at": moment(-8)}, "untouched": {"request_id": "untouched", "created_at": moment(-8), "updated_at": "0001-01-01T00:00:00Z"}, "timeless": {"request_id": "timeless", "thread_id": "t"}}}, 0o644)
        ask("instinct", "one more", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.note("kept", in_order(file)); run.note("mode", oct(os.stat(file).st_mode))
        for broken in ("{", "[]", '{"routes":[]}'): run.write(file, broken); ask("instinct", "broken", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.file(file)
        for empty in ("", "null", "{}", '{"routes":null}'): run.write(file, empty); ask("instinct", "empty", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.note("filled", in_order(file))
        # Whose sign-in it is decides whose routes they are.
        os.remove(file); auth(config_path=beside); ask("instinct", "ours", "--wait", "0s", TINCAN_CONFIG=beside, code=0); os.chmod(run.t3 + "/t3-auth.json", 0o644); ask("instinct", "open to all", "--wait", "0s", TINCAN_CONFIG=beside, code=0); run.note("filed", in_order(file))


def routes_mcp(run):
    "Asks from an MCP session in a T3 Code thread."
    with Relay() as r:
        own, beside = run.config(run.t3 + "/t3.json", r.muse, "muse"), run.config(run.t3 + "/muse.json", r.muse, "muse")
        file = run.t3 + "/t3-routes.json"; run.write(run.t3 + "/t3-auth.json", {"origin": "http://127.0.0.1:1", "token": "secret", "config_path": own})
        seen = lambda: run.note("late reply", re.search("late", subprocess.run([go, "inbox", "--peek"], env=run.environ(TINCAN_SESSION="another", **at(r.muse)), capture_output=True, text=True).stdout) is not None)
        for config, env in ((own, {}), (beside, {}), (own, {"TINCAN_SESSION": "mine"})):
            h = Host(run, TINCAN_CONFIG=config, T3CODE_THREAD_ID=THREAD, **env); run.note("greeting", h.greeting)
            out = h.tool("ask", to="instinct", message="soon?", wait_seconds=1); run.note("ask", out); id = ident(out)
            several = h.tool("ask", to="instinct", also=["grokbot"], message="both", wait_seconds=1); run.note("several", several); h.tool("ask", to="instinct", message="fyi", notify=True)
            run.note("routes", in_order(file)); run("reply", id, "late", code=0, **at(r.instinct)); seen(); h.tool("get_reply", request_id=id); run.note("read", in_order(file))
            group = re.search(r"group-\w+", several).group(); part = next(k for k, q in json.load(open(file))["routes"].items() if q["prompt_snippet"] == "both" and q["to_agent"] == "grokbot")
            run("reply", part, "mine", code=0, **at(r.grokbot)); h.tool("get_reply", request_id=group); run.note("group read", in_order(file)); run.note("ended", h.close()); os.remove(file)
        h = Host(run, TINCAN_CONFIG=own); run.note("no thread", h.greeting); h.tool("ask", to="instinct", message="plain", wait_seconds=1); run.file(file); h.close()


def together(run):
    "Go and the other binary write the same files at the same time."
    with Relay() as r:
        own = run.config(run.t3 + "/t3.json", r.muse, "muse"); run.write(run.t3 + "/t3-auth.json", {"origin": "http://127.0.0.1:1", "token": "secret"})
        jobs = []
        for n in range(12):
            for b in (go, run.binary):
                env = run.environ(TINCAN_CONFIG=own, T3CODE_THREAD_ID=THREAD)
                jobs.append(subprocess.Popen([b, "ask", "instinct", f"ask {n} {b == go}", "--wait", "0s"], env=env, stdout=-3, stderr=-1)); jobs.append(subprocess.Popen([b, "t3", "watch", THREAD, "--notify", f"a{n}{b == go}"], env=env, stdout=-3, stderr=-1))
        run.note("all ended well", [(j.communicate(timeout=90)[1].decode(), j.returncode) for j in jobs])
        run.note("routes", sorted(q["prompt_snippet"] for q in json.load(open(run.t3 + "/t3-routes.json"))["routes"].values())); run.note("watches", sorted(w["notify_agent"] for w in json.load(open(run.t3 + "/t3-state.json"))["watches"][THREAD]))
        assert len(json.load(open(run.t3 + "/t3-routes.json"))["routes"]) == 24 and len(json.load(open(run.t3 + "/t3-state.json"))["watches"][THREAD]) == 24, "an entry was lost"


def watching(run):
    "t3 watch and unwatch, and which config they are about."
    file = run.t3 + "/t3-state.json"
    for id in (THREAD, f"https://app.t3.codes/e/threads/{THREAD}?x=1#y", f"t3-thread://local/{THREAD}", f"[a title](https://app.t3.codes/threads/{THREAD})", f" <{THREAD}>. ", "a%2Fb", "https://x.y/threads/a%2Fb", "https://x.y/threads/a%20b", "https://x.y/threads/", "https://x.y/threads/%zz", "ftp://x.y/z", "a b", "a/b", "", "x" * 257, "é", "http://[::1/x", "https://x.y"):
        run("t3", "watch", "--notify", "grokbot", "--", id)
    run.file(file)
    for more in ([], ["--notify", " "], ["--notify", "a", "--once", "--note", " look <here> ", "--events", "pr,settled,nope"], ["--notify", "b", "--events", "nope"], ["--notify", "b", "--once=false", "--events", "INPUT, thread.run_settled"]): run("t3", "watch", THREAD, *more)
    run.file(file); run("t3", "unwatch", THREAD, "--notify", "nobody", code=0); run("t3", "unwatch", THREAD, "--notify", "b", code=0); run.file(file); run("t3", "unwatch", THREAD, code=0); run("t3", "unwatch", "a b", code=1); run.file(file)
    ask = dict(request_id="r", **{"from": "muse"}, thread_id="t", link="l", ignore_run_id="run", sending=True, pending_send_body="b", pending_send_mode="auto", pending_request_id="q", answered_count=2, permission_noted=True, done=True, created_at=moment(-30), updated_at=moment(-6))
    run.write(file, {"cursors": {"b": "2", "a": "1"}, "asks": {"r": ask, "old": {**ask, "updated_at": moment(-8)}, "open": {**ask, "done": False, "updated_at": moment(-8)}}, "watches": {"t": [{"thread_id": "t", "notify_agent": "n", "request_id": "r", "created_at": moment(-1)}]}, "last_expiry_alert_date": "2026-01-01"})
    run("t3", "watch", THREAD, "--notify", "a", code=0); run.file(file); run.write(file, "{"); run("t3", "watch", THREAD, "--notify", "a"); run.log[-1] = run.log[-1][:2]; run.file(file)
    # A config of another agent's gives way to the bridge's own, when there is one.
    os.makedirs(run.home + "/else"); theirs = run.write(run.home + "/else/muse.json", {"relay": "http://127.0.0.1:1", "agent": "muse"}); there = run.home + "/else/t3-state.json"
    for env in (theirs, "~/else/muse.json", run.home + "/else/none.json"): run("t3", "watch", THREAD, "--notify", "a", TINCAN_CONFIG=env, code=0); run.file(there); os.path.exists(there) and os.remove(there)
    os.remove(file); run.config(run.t3 + "/t3.json", "http://127.0.0.1:1", "t3"); run("t3", "watch", THREAD, "--notify", "a", TINCAN_CONFIG=theirs, code=0); run.file(there); run.file(file)
    run("t3", "watch", THREAD, "--notify", "a", "--config", "~/else/muse.json", code=0); run.file(there);


OPUS = {"id": "claude-opus-5", "label": "Claude Opus", "options": [{"id": "effort", "values": ["low", "medium", "high", "xhigh"], "default": "high"}, {"id": "thinking", "values": [True, 1, 1.5, None, 32000, 2500000], "default": 1}]}
MODELS = {"runtimeMode": "auto", "interactionMode": "default", "inheritedProviderInstanceId": "p", "inheritedModel": "m", "more": 1, "providers": [
    {"providerInstanceId": "off", "driverKind": "claudeAgent", "models": [{"id": "claude-opus-4"}], "canRunChildTask": False},
    {"providerInstanceId": "odd", "driverKind": "other", "displayName": "Odd <&>", "models": [{"id": "sol-1", "label": "sol-1"}, {"id": "x/opus-like"}], "canRunChildTask": True},
    {"providerInstanceId": "agy", "driverKind": "antigravity", "models": [{"id": "gemini-4-neon"}, {"id": "gemini-4-flash", "label": "Quick"}], "canRunChildTask": True},
    {"providerInstanceId": "codex", "driverKind": "codex", "models": [{"id": "gpt-astra", "options": [{"id": "reasoningEffort"}]}, {"id": "gpt-sol", "options": [{"id": "Variant", "values": [1, "Min", "Low"]}]}], "runtimeModes": ["auto"], "canRunChildTask": True},
    {"providerInstanceId": "claude-home", "driverKind": "claudeAgent", "models": [OPUS, {"id": "claude-haiku-5", "label": ""}], "canRunChildTask": True},
    {"providerInstanceId": "empty", "driverKind": "opencode", "models": [], "canRunChildTask": True}]}
PROJECTS = {"projects": [{"id": "p1", "title": "First", "workspaceRoot": "/src/one/"}, {"id": "P2", "title": " Second ", "workspaceRoot": "/src/two", "defaultModelSelection": {"model": "claude-haiku-5", "instanceId": "claude-home"}}, {"id": "p3", "title": "", "workspaceRoot": ""}]}
THREADS = {"threads": [{"threadId": THREAD, "id": "other", "projectId": "p1", "projectTitle": "First", "title": " A <title> & é ", "link": "https://app.t3.codes/x", "status": "running", "branch": "b", "model": "m", "provider": "q", "settled": True, "more": 1}, {"id": "second"}]}
# Every way a call can end badly, by what the server says.
BAD = {"no sign-in": (401, "secret-token", "text/plain"), "forbidden": (403, {"error": {"code": 1, "message": "no"}}, "application/json"), "an error": (200, {"jsonrpc": "2.0", "id": 1, "error": {"code": -32000, "message": "a <b> error", "data": {"x": 1}}}, "application/json"),
    "an error by status": (500, {"error": {"code": 5, "message": "five"}}, "application/json"), "only a status": (502, "<html>", "text/html"), "a status with a result": (500, {"result": {}}, "application/json"), "elsewhere": (302, "", "text/plain", {"Location": "/mcp"}), "nowhere": (302, "", "text/plain"),
    "refused": failed("OrchestratorMcpFailure: {\"code\": \"forbidden\"}"), "refused in silence": {"isError": True, "content": []}, "no payload": {"content": []}, "text": {"content": [{"type": "image"}, {"type": "text", "text": " "}, {"type": "text", "text": "words"}]}}


def looking(run):
    "t3 threads, models and switch, and every way a call to T3 Code can fail."
    own = run.config(run.t3 + "/t3.json", "http://127.0.0.1:1", "t3"); auth = run.t3 + "/t3-auth.json"; run("t3", "threads", code=1); run("t3", "models", "--config", run.home + "/none/t3.json", code=1)
    with T3() as t3:
        def tell(*args, **env): run("t3", *args, **env); run.note("asked", t3.asked())
        signed_in(run, t3); os.chmod(auth, 0o640); tell("models"); os.chmod(auth, 0o600); t3.say.update(t3_project_list=PROJECTS, t3_thread_list=THREADS, orchestrator_capabilities=MODELS)
        for args in ([], ["--json"], ["--running", "--limit", "3"], ["--limit", "0"], ["--limit=-1", "--running=false"], ["--project", " FIRST "], ["--project", "two"], ["--project", "one"], ["--project", "second"], ["--project", "p2", "--running"], ["--project", " "], ["--project", "."], ["--project", "no \"such\""]): tell("threads", *args)
        for said in ({"threads": [], "items": THREADS["threads"]}, {"threads": []}, {"items": None}, {}, {"content": [{"type": "text", "text": "x"}, {"type": "text", "text": json.dumps(THREADS)}]}, {"structuredContent": None, "content": [{"type": "text", "text": json.dumps(THREADS)}]}): t3.say["t3_thread_list"] = said; tell("threads"); tell("threads", "--json")
        for args in ([], ["--json"]): tell("models", *args)
        for said in ({}, {"providers": []}, {"providers": [{"canRunChildTask": True}]}, {"runtimeMode": "x", "providers": [{"models": [{"id": "a", "options": []}], "canRunChildTask": True}]}): t3.say["orchestrator_capabilities"] = said; tell("models"); tell("models", "--json")
        for name, said in BAD.items(): run.note(name); t3.say["orchestrator_capabilities"] = said; tell("models"); tell("switch", THREAD, "--model", "opus")
        t3.say["orchestrator_capabilities"] = MODELS; tell("switch", "a b", "--model", "opus"); tell("switch", THREAD); tell("switch", THREAD, "--model", " ")
        now = {"threadId": THREAD, "provider": "claudeAgent", "instanceId": "claude-home", "model": "claude-opus-5"}; t3.say["t3_thread_configure"] = now
        for model in ("opus", "OPUS", "Claude Opus", "sonnet", "haiku", "codex", "astra", "sol", "neon", "flash", "quick", "gemini", "claude", "claudeAgent", "claude-code", "opencode", "antigravity", "claude-home", "odd", "off", "empty", "claude-opus-4", "x/OPUS-like", "deepseek", "mythos", "fable", "new-model"): tell("switch", THREAD, "--model", model)
        for provider, model in (("claude", ""), ("claude-code", "haiku"), ("openai", ""), ("agy", "flash"), ("gemini", "nothing like it"), ("off", ""), ("off", "opus"), ("other", "opus"), ("odd", ""), ("empty", ""), ("empty", "m"), ("CODEX", " gpt-sol ")): tell("switch", THREAD, "--provider", provider, "--model", model)
        for effort in ("low", "MAX", "xhigh", "med", "medium", "min", "minimal", "none"):
            tell("switch", THREAD, "--effort", effort); tell("switch", THREAD, "--model", "astra", "--effort", effort); tell("switch", THREAD, "--model", "sol", "--effort", effort)
        for said in ({**now, "modelSelection": {"provider": "codex", "model": "gpt-sol"}}, {**now, "modelSelection": {"instanceId": "agy", "provider": "codex", "model": ""}}, {"provider": "codex", "model": "gpt-sol"}, {"instanceId": "codex"}, {}, failed("thread not found")): t3.say["t3_thread_configure"] = said; tell("switch", THREAD, "--effort", "low"); tell("switch", THREAD, "--provider", "codex")
        # Where the server is: named, in the sign-in, or running on this machine.
        t3.say["orchestrator_capabilities"] = {}
        for url in (t3.url + "/mcp/", "http://localhost:" + t3.url.split(":")[2], "http://example.com", "ftp://x", " "): tell("models", "--t3-url", url)
        signed_in(run, t3, origin=""); tell("models"); os.makedirs(run.home + "/.t3/userdata"); os.makedirs(run.home + "/else/userdata"); here = run.home + "/.t3/userdata/server-runtime.json"
        for said in ("{", {}, {"origin": "http://example.com"}, {"origin": t3.url + "/", "serverVersion": "1"}): run.write(here, said); tell("models")
        shutil.move(here, run.home + "/else/userdata/server-runtime.json"); tell("models"); tell("models", "--t3-home", "~/else"); tell("models", T3CODE_HOME=run.home + "/else")
        theirs = run.write(run.home + "/else/muse.json", {"relay": "http://127.0.0.1:1", "agent": "muse"}); signed_in(run, t3); tell("models", TINCAN_CONFIG=theirs)
    run("t3", "models", code=1); run("t3", "threads", "--project", "x", code=1); run("t3", "switch", THREAD, "--model", "opus", code=1)


def pairing(run, out):
    """The environment with a stand-in for the program that makes sign-in codes.
    With one, no T3 Code that is installed here is asked."""
    run.stand_in(run.home + "/node", "#!/bin/sh\n[ \"$*\" = 'entry auth pairing create' ] || exit 1\ncat <<'END'\n" + out + "\nEND\n"); return {"T3_ACP_MCP_NODE": run.home + "/node", "T3_ACP_MCP_ENTRYPOINT": "entry"}


def saved(run, path):
    "The sign-in as it was saved, with how long it lasts instead of its times."
    if not os.path.exists(path): return run.note("not saved")
    a = json.load(open(path)); at = lambda k: time.mktime(time.strptime(a[k][:19], "%Y-%m-%dT%H:%M:%S"))
    if a["expires_at"] not in KNOWN: a["lasts"] = round(at("expires_at") - at("issued_at"))
    run.note("fresh", a["issued_at"].endswith("Z") and abs(at("issued_at") - time.mktime(time.gmtime())) < 120); run.note("saved", oct(os.stat(path).st_mode), list(a), {**a, "issued_at": "<time>", "expires_at": a["expires_at"] if a["expires_at"] in KNOWN else "<time>"}); os.remove(path)


def signing_in(run):
    "t3 auth with a token file."
    own = run.config(run.t3 + "/t3.json", "http://127.0.0.1:1", "t3-home"); auth = run.t3 + "/t3-auth.json"; run("t3", "auth", "--no-restart", code=1)
    with T3() as t3:
        t3.say.update({"events/list": {"_meta": {"io.modelcontextprotocol/serverInfo": {"name": "T3 Code <Nightly>", "version": "0.1"}}, "events": [{"name": "a"}, {"name": "b"}]}, "orchestrator_capabilities": {"runtimeMode": "full-access"}})
        os.mkdir(run.home + "/tokens", 0o700); token = run.write(run.home + "/tokens/token", " file-token\n")
        def go_on(*args, **env): run("t3", "auth", "--no-restart", "--t3-url", t3.url, *args, **env); run.note("asked", t3.asked()); saved(run, auth)
        go_on("--token-file", token); go_on("--token-file", "~/tokens/token", "--config", own); go_on("--token-file", run.home + "/none"); os.chmod(token, 0o644); go_on("--token-file", token); os.chmod(token, 0o600)
        run.write(run.home + "/tokens/empty", " \n"); go_on("--token-file", run.home + "/tokens/empty"); os.symlink(token, run.home + "/tokens/link"); go_on("--token-file", run.home + "/tokens/link")
        for ceiling in ("full-access", "auto", "approval-required", "", "new-mode"):
            t3.say["orchestrator_capabilities"] = {"runtimeMode": ceiling}
            for more in ([], ["--full-access"], ["--yolo"], ["--require-mode", "auto"], ["--require-mode", " Supervised "], ["--require-mode", "edits"]): go_on("--token-file", token, *more)
        for more in (["--require-mode", "no"], ["--require-mode", "inherit"], ["--yolo", "--require-mode", "auto"], ["--full-access", "--require-mode", "FULL"]): go_on("--token-file", token, *more)
        for name in ("no sign-in", "an error", "refused", "only a status"):
            t3.say["orchestrator_capabilities"] = BAD[name]; go_on("--token-file", token); go_on("--token-file", token, "--full-access")
        for said in ((401, "", "text/plain"), (200, {"error": {"code": 3, "message": "three"}}, "application/json"), {}, {"events": None}): t3.say["events/list"] = said; go_on("--token-file", token)
        theirs = run.write(run.home + "/muse.json", {"relay": "http://127.0.0.1:1", "agent": "muse"}); go_on("--token-file", token, TINCAN_CONFIG=theirs); os.remove(own); go_on("--token-file", token, TINCAN_CONFIG=theirs)
        saved(run, run.home + "/t3-auth.json")


def approving(run):
    "t3 auth in a browser, which this plays, and every way that can end."
    own = run.config(run.t3 + "/t3.json", "http://127.0.0.1:1", "t3"); auth = run.t3 + "/t3-auth.json"; run.stand_in(run.home + "/bin/tailscale", "#!/bin/sh\necho nothing\necho ' 127.0.0.1'\n")
    with T3() as t3:
        resource, server, register, token = "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server", "/register", "/token?x=1"
        ends = {"authorization_endpoint": t3.url + "/authorize?a=1&a=2&b=c%20d", "token_endpoint": t3.url + token, "registration_endpoint": t3.url + register}
        def good():
            t3.say.clear(); t3.say.update({resource: {"resource": t3.url + "/mcp?r", "authorization_servers": [t3.url]}, server: ends, register: {"client_id": "client <1>"}, token: {"access_token": "new-token", "refresh_token": " renew ", "expires_in": 3600, "scope": "a b"},
                "events/list": {"events": [{"name": "a"}]}, "orchestrator_capabilities": {"runtimeMode": "full-access"}})
        def ask(url):
            try: r = urllib.request.urlopen(url, timeout=20)
            except urllib.error.HTTPError as e: r = e
            run.note("page", str(r.status), r.headers.get("Content-Type"), r.read().decode())
        def go_on(*args, visits=("ok",), codes="Token: ABCD1234", **env):
            p = subprocess.Popen([run.binary, "t3", "auth", "--no-restart", "--no-browser", "--t3-url", t3.url, *args], env={**run.environ(TZ="America/New_York", **pairing(run, codes)), "PATH": run.home + "/bin:/usr/bin:/bin", **env}, cwd=run.home, stdout=-1, stderr=-1, text=True)
            seen, link = [], ""
            for line in p.stdout:
                seen.append(line)
                if line.startswith("  http"): link = line.strip(); break
            if link:
                q = urllib.parse.parse_qsl(urllib.parse.urlsplit(link).query); d = dict(q); run.note("link", link.split("?")[0], [(k, len(v) if k in ("state", "code_challenge") else v) for k, v in q]); seen[-1] = "<link>\n"
                query = lambda **a: d["redirect_uri"] + "?" + urllib.parse.urlencode(a)
                for visit in visits: ask({"ok": query(code=" the code ", state=d["state"]), "elsewhere": d["redirect_uri"][:-8] + "other", "denied": query(error="access_denied", error_description="not & now", state=d["state"]), "another": query(code="x", state="y"), "no code": query(code=" ", state=d["state"])}[visit])
            out, err = p.stdout.read(), p.stderr.read(); p.wait(60); run.note("auth", args, p.returncode, "".join(seen) + out, err); asked = t3.asked()
            for i, a in enumerate(asked):
                if a[1] == token:
                    f = dict(urllib.parse.parse_qsl(a[5])); proof = f.pop("code_verifier"); f["proven"] = base64.urlsafe_b64encode(hashlib.sha256(proof.encode()).digest()).decode().rstrip("=") == d["code_challenge"]; asked[i] = (*a[:5], f)
            run.note("asked", asked); saved(run, auth)
        good(); go_on(); go_on("--listen-host", " 127.0.0.1 "); go_on("--remote-approve", "--full-access"); go_on("--listen-host", "nonsense host"); go_on(visits=("elsewhere", "ok"))
        for visit in ("denied", "another", "no code"): go_on(visits=(visit,))
        for codes in ("Issued client pairing token 1234.\n  Token: 3DJD9 x\n Expires at: 2026-12-03T00:06:52.051Z", "Pairing code: 12345678\nexpires: soon\nExpires: later", "see https://x.y/ABCDEFGH\nTOKEN1234", "code: abc\nlast-word", "Expires in: \nA Code : wxyz"): go_on(codes=codes, visits=("denied",))
        # Each answer in turn is missing or wrong.
        for path, said in ((resource, (404, "", "text/plain")), (resource, "{"), (resource, (302, "", "text/plain", {"Location": "http://127.0.0.1:1/"})), (resource, {}), (resource, {"authorization_servers": ["http://example.com"]}), (resource, {"authorization_servers": [""]}),
                (server, (500, "", "text/plain")), (server, {}), (server, {**ends, "authorization_endpoint": "https://example.com/a"}), (server, {**ends, "token_endpoint": "http://u:p@" + t3.url[7:] + "/token"}), (server, {**ends, "token_endpoint": ""}), (server, {**ends, "registration_endpoint": "http://127.0.0.1:1/r"}), (server, {**ends, "registration_endpoint": ""}),
                (register, (400, "secret", "text/plain")), (register, {}), (register, {"client_id": " "}), (token, (400, {"error": "secret"}, "application/json")), (token, {}), (token, {"access_token": "t"}), (token, {"access_token": " t ", "expires_in": -5}), (token, "no")):
            good(); t3.say[path] = said; go_on()
    run("t3", "auth", "--no-restart", "--no-browser", "--t3-url", t3.url, code=1)


TOML = """# mine
model = "x" # not [a table]
[mcp_servers.other]
command = "a"
[mcp_servers."agent-tincan"] # was here
command = 'old'
[mcp_servers.agent-tincan.env]
TINCAN_CONFIG = "/else/\\u0061.json" # why
[[list]]
a = 1
[mcp_servers.agent-tincan-two]
TINCAN_CONFIG = '/two.json'


"""


def wiring(run):
    "t3 install: the providers it gives a Tincan server, and the service it writes."
    own = run.config(run.t3 + "/t3.json", "http://127.0.0.1:1", "t3"); t3 = run.home + "/.t3"; settings = t3 + "/userdata/settings.json"; os.makedirs(t3 + "/userdata")
    profile = lambda id: t3 + "/userdata/providers/antigravity/" + hashlib.sha256(id.encode()).hexdigest() + "/config"
    service = run.home + ("/Library/LaunchAgents/com.agenttincan.t3.plist" if sys.platform == "darwin" else "/.config/systemd/user/tincan-t3.service")
    def seen():
        for dir, _, names in sorted(os.walk(run.home)):
            for name in sorted(names):
                if dir != run.home + "/bin" and dir != run.t3: run.note("in", dir); run.file(dir + "/" + name)
    def go_on(*args, **env): run("t3", "install", *args, **env); seen()
    go_on(); go_on("--t3-url", "http://127.0.0.1:9/mcp/", "--t3-home", "~/.t3", "--default-project", "it's <mine>", "--default-provider", "claude", "--default-model", "m \"q\" & é", "--yolo", "--notify-expiry", " grokbot ", "--binary", "/opt/tin can/tincan")
    for args in (["--runtime-mode", "no"], ["--runtime-mode", "auto", "--yolo"], ["--t3-url", "http://example.com"], ["--config", run.home + "/none.json"], ["--runtime-mode", " Edits ", "--wire-providers=false"], ["--runtime-mode", "inherit"]): go_on(*args)
    run("t3", "install", PATH="", code=0); run.file(service)
    for said in ("{", "[]", {"providerInstances": []}, {"providerInstances": {"a": 1}}, {"providerInstances": {"a": {"enabled": "no"}}}, {"providerInstances": None}, "null"): run.write(settings, said); go_on()
    # Every kind of provider, with files that are missing, empty, broken and full.
    for d in (profile("agy two"), profile("unknown"), run.home + "/claude two", run.home + "/codex two", run.home + "/.config/opencode", run.home + "/.codex", run.home + "/claude three", run.home + "/claude four"): os.makedirs(d)
    run.write(settings, {"more": 1, "providerInstances": {"z": {"driver": " ClaudeAgent ", "displayName": "Home <&>"}, "b": {"driver": "claude", "config": {"homePath": "~/claude two"}}, "again": {"driver": "claude", "config": {"homePath": run.home + "/claude two/"}}, "off": {"driver": "codex", "enabled": False, "config": {"homePath": "/off"}},
        "c": {"driver": "codex", "enabled": True, "config": {"homePath": " ~/codex two "}}, "agy two": {"driver": "antigravity"}, "agy one": {"driver": "Antigravity", "displayName": "One"}, "odd": {"driver": "cursor"}, "o": {"driver": "opencode"}, "broken": {"driver": "claude", "config": {"homePath": "~/claude three"}}, "list": {"driver": "claude", "config": {"homePath": "~/claude four"}}}})
    run.write(run.home + "/.claude.json", '{"z": 1.0, "a": [1e21, 1e20, 0.000001, 1e-7, -0.0, 12345678901234567890, 1.5E+3, 100, 0.25], "é<>&\\u2028\\b": {"y": null, "x": true}, "mcpServers": {"other": {"command": "b", "args": []}}, "z": {}}', 0o644)
    run.write(run.home + "/claude two/.claude.json", {"mcpServers": {"agent-tincan": {"command": "/a/tincan", "env": {"TINCAN_CONFIG": "/other.json"}}}}); run.write(run.home + "/claude three/.claude.json", "{"); run.write(run.home + "/claude four/.claude.json", "[]")
    run.write(run.home + "/.codex/config.toml", TOML, 0o640); run.write(run.home + "/codex two/config.toml", ""); run.write(run.home + "/.config/opencode/opencode.json", {"mcp": {"agent-tincan": {"command": ["tincan", "mcp"], "environment": {}}}}); run.write(profile("agy two") + "/mcp_config.json", " \n")
    run("t3", "doctor"); go_on(); run("t3", "doctor"); run("t3", "doctor", "--json"); go_on("--override-shared"); go_on("--override-shared"); run("t3", "doctor")
    for said in ("[mcp_servers.agent-tincan]\n", "[mcp_servers.'agent-tincan']\r\nTINCAN_CONFIG=" + own + "\n", "[mcp_servers . \"my.Tincan\"]\nTINCAN_CONFIG = \"" + own + "\"\n", '[mcp_servers."agent-tincan]\n', "[mcp_servers.agent-tincan] x\n", "[mcp_servers]\nagent-tincan = 1", "\n\n[a.\"b\\\"].c\"]\nx = 1\n\n"): run.write(run.home + "/.codex/config.toml", said, 0o640); go_on()


def checking(run):
    "t3 doctor, with each thing it looks at good and bad."
    auth, own, sessions = run.t3 + "/t3-auth.json", run.t3 + "/t3.json", run.home + "/.claude-swap-backup/agy/sessions"
    def look(*args, **env): run("t3", "doctor", *args, **env); run("t3", "doctor", "--json", *args, **env)
    look(); os.makedirs(run.home + "/.t3/userdata")
    with Relay() as r, T3() as t3:
        good = {"_meta": {"io.modelcontextprotocol/serverInfo": {"name": "T3 <Code>", "version": "0.1"}}, "events": [{"name": n} for n in ("thread.run_settled", "thread.needs_input", "thread.input_resolved", "pr.watch_wake", "more")]}
        t3.say.update({"events/list": good, "events/stream": [["active", {"cursor": "c"}]], "orchestrator_capabilities": {"runtimeMode": "full-access"}})
        for config in ("{", {"relay": ""}, {"relay": r.muse + "/", "agent": "muse"}, {"relay": r.muse, "agent": "nobody"}, {"relay": "http://127.0.0.1:1", "agent": "muse"}): run.write(own, config); look()
        # One that has moved is found again by the key it had.
        run.write(own, {"relay": r.muse, "agent": "muse"}); subprocess.run([go, "agents"], env=run.environ(TINCAN_CONFIG=own), capture_output=True); known = json.load(open(own)); assert known["relay_key"]
        for urls in ([r.muse], []): run.write(own, {**known, "relay": "http://127.0.0.1:1", "relay_urls": urls}); look(); run.note("relay", re.sub(r":\d+", "", json.load(open(own))["relay"]))
        look(TINCAN_RELAY=r.muse); run.config(own, r.muse, "muse")
        signed_in(run, t3, expires_at=moment(10), refresh_token="r", token_source="oauth", runtime_mode_ceiling="full-access"); look(); run.note("asked", [(c[0], c[1]) for c in t3.asked()])
        for more in ({"expires_at": moment(2)}, {"expires_at": moment(-1)}, {"expires_at": moment(-1)[:-1] + ".25+02:00"}, {"origin": ""}, {"origin": "http://127.0.0.1:1"}, {"token": ""}): signed_in(run, t3, **more); look()
        signed_in(run, t3); look("--t3-url", "http://example.com"); look("--t3-url", t3.url)
        for said in (*BAD.values(), {}, {"events": good["events"][1:3]}, {"events": good["events"]}): t3.say["events/list"] = said; look()
        t3.say["events/list"] = good
        for said in ([], [": hello\n\n", ["heartbeat", {"cursor": "x"}], ["active", {}]], ["data: {\n"], ["data: {\"method\":\ndata:\"notifications/events/active\"}\r\n\r\n"], [["error", {}]], [["error", {"error": {"code": 3, "message": "three"}}]], [["terminated", {}]], [["terminated", {"error": {"code": 4, "message": "four"}}]], [["unknown", {}]], ['data: {"error":{"code":5,"message":"five"}}\n\n'], ['data: {"method":"notifications/events/active"}'], *BAD.values()): t3.say["events/stream"] = said; look()
        t3.say["events/stream"] = [["active", {}]]
        for saved in ("", "auto"):
            signed_in(run, t3, runtime_mode_ceiling=saved)
            for live in ("full-access", "auto", "", "new"): t3.say["orchestrator_capabilities"] = {"runtimeMode": live}; look()
            t3.say["orchestrator_capabilities"] = failed("no"); look()
        # The mode an installed service gives threads, on either system.
        t3.say["orchestrator_capabilities"] = {"runtimeMode": "auto"}; plist, unit = run.home + "/Library/LaunchAgents/com.agenttincan.t3.plist", run.home + "/.config/systemd/user/tincan-t3.service"; [os.makedirs(os.path.dirname(p), exist_ok=True) for p in (plist, unit)]
        for line in ("ExecStart='x' t3 serve --runtime-mode 'approval-required' --y", "ExecStart=x --runtime-mode auto", "ExecStart=x --runtime-mode ''", "Other=x --runtime-mode auto"): run.write(unit, "[Service]\n" + line + "\n"); look()
        for mode in ("auto-accept-edits", "inherit", "9"): run.write(plist, "<string>--runtime-mode</string>\n    <string>" + mode + "</string>"); look()
        run("t3", "watch", THREAD, "--notify", "a", code=0); run("t3", "watch", "b", "--notify", "a", code=0); state = json.load(open(run.t3 + "/t3-state.json")); state["asks"] = {"a": {"request_id": "a"}, "b": {"request_id": "b", "done": True}}; run.write(run.t3 + "/t3-state.json", state); look(); run.write(run.t3 + "/t3-state.json", "{"); look()
        # Sessions that a wrapper around Antigravity has made.
        program = run.home + "/wrap"
        for id in ("two", "one", "three"): os.makedirs(sessions + "/" + id + "/config")
        run.write(sessions + "/one/config/mcp_config.json", {"mcpServers": {"tincan": {}}}); run.write(sessions + "/three/config/mcp_config.json", "{")
        for text, name in (("#!/bin/sh\nexec CCSWAP agy run\n", "~/wrap"), ("ccswap only", program), ("", "/x/Agy-Auto-1"), ("", ""), ("", "/none")):
            run.write(program, text); run.write(run.home + "/.t3/userdata/settings.json", {"providerInstances": {"a": {"driver": "antigravity", "config": {"binaryPath": name}}}}); look()

KINDS = ("thread.run_settled", "thread.needs_input", "thread.input_resolved", "pr.watch_wake")


def until(what, look, seconds=40):
    "Waits for `look` to give something, and returns it."
    end = time.time() + seconds
    while not (got := look()):
        assert time.time() < end, "waited in vain for " + what
        time.sleep(.03)
    return got


class Between:
    """The way to a relay, for what the test relay cannot be told to do. `change`
    gets each answer as (method, path, body asked, status, answer) and returns
    the status and answer to give. What `refuse` says yes to never gets there."""
    def __init__(self, relay):
        self.told, self.change, self.refuse, way = [], lambda method, path, body, status, v: (status, v), lambda path: False, self
        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *a): pass
            def do_GET(self):
                body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
                if way.refuse(self.path): self.send_response(500); self.send_header("Content-Length", "0"); self.end_headers(); return
                # There before the relay acts on it, and without a status until the answer is here.
                call = [self.path, body.decode(), 0]
                if self.command == "POST": way.told.append(call)
                c = http.client.HTTPConnection(relay.split("/")[2], timeout=60)
                try:
                    c.request(self.command, self.path, body, {k: v for k, v in self.headers.items() if k.lower() not in ("host", "connection", "accept-encoding")})
                    # A caller that is gone must not take what comes.
                    if c.sock not in select.select([c.sock, self.connection], [], [], 60)[0]: self.close_connection = True; return
                    r = c.getresponse(); data = r.read(); status = r.status
                    if data.startswith(b"{"): status, v = way.change(self.command, self.path, body.decode(), status, json.loads(data)); data = json.dumps(v).encode()
                    call[2] = status
                    self.send_response(status)
                    for k, v in r.getheaders():
                        if k.lower() not in ("content-length", "connection", "transfer-encoding", "date"): self.send_header(k, v)
                    self.send_header("Content-Length", str(len(data))); self.end_headers(); self.wfile.write(data)
                finally: c.close(); call[2] = call[2] or 499
            do_POST = do_GET
        class Server(http.server.ThreadingHTTPServer):
            daemon_threads, request_queue_size = True, 64
            def handle_error(self, *a): pass
        self.server = Server(("127.0.0.1", 0), Handler); self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, args=(.05,), daemon=True).start()


def older(way):
    "Has every reply be a minute old, so that nobody who still waits for it is given time."
    def change(method, path, body, status, v):
        for x in (v, *(v.get("replies") or [])):
            if isinstance(x.get("reply"), dict): x["reply"]["created_at"] = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(time.time() - 60))
        return status, v
    way.change = change


class Bridge:
    "t3 serve between a relay and a stand-in for T3 Code, with threads of its own."
    def __init__(self, run, r, t3):
        self.run, self.r, self.t3, self.p, self.way, self.threads, self.made = run, r, t3, None, Between(r.muse), {}, 0
        self.own = run.config(run.t3 + "/t3.json", self.way.url, "muse"); self.state, self.routes = run.t3 + "/t3-state.json", run.t3 + "/t3-routes.json"; signed_in(run, t3)
        t3.say.update({"events/stream": t3.hold, "events/poll": {"events": [], "cursor": "", "hasMore": False}, "orchestrator_capabilities": {**MODELS, "runtimeMode": "full-access"}, "t3_project_list": PROJECTS, "t3_thread_list": THREADS, "t3_thread_launch": self.launch,
            "t3_thread_read": lambda a: self.threads.get(a["threadId"]) or failed("Thread not found: " + a["threadId"]), "t3_thread_send": self.send, "t3_pending_request": {"requestIds": []}})
        self.begins, self.turn, self.seen = "completed", False, []

    def thread(self, id, status="completed", said="All done.", run="run-1", **more): self.threads[id] = {"thread": {"threadId": id, "title": "About " + id, "link": "https://app.t3.codes/threads/e/" + id, "status": status, "activeRunId": run if status == "running" else "", "latestRunId": run, **more}, "recentRuns": [{"runId": run, "status": status}], "items": [{"type": "user_message", "createdBy": "user", "text": "a question"}, {"type": "assistant_message", "text": said}, {"type": "tool", "text": "noise"}]}

    def launch(self, a): self.made += 1; id = f"thr-{self.made}"; self.thread(id, self.begins); return {"threadId": id, "link": f"https://app.t3.codes/threads/e/{id}", "title": "t"}

    def send(self, a):
        "A message gives a thread that is there another run."
        id = a["threadId"]; self.made += 1
        if id not in self.threads: return failed("thread was deleted")
        self.thread(id, self.begins, f"Done with {a['message']}.", f"run-{self.made + 1}"); return {}

    def begin(self, *args, **env):
        self.t3.held.clear(); self.t3.asked(); self.args, self.log = args, tempfile.NamedTemporaryFile("a", delete=False); self.p = subprocess.Popen([self.run.binary, "t3", "serve", *args], env=self.run.environ(TINCAN_CONFIG=self.own, **env), cwd=self.run.home, stdout=self.log, stderr=self.log, start_new_session=True); BRIDGES.append(self.p); return self

    def ready(self): until("the event streams", lambda: self.p.poll() is not None or all(k in self.t3.held for k in KINDS)); assert self.p.poll() is None, self.said(); return self

    def said(self): return open(self.log.name).read()

    def end(self, how=signal.SIGTERM):
        "Ends it and notes what it logged. Its threads log as they come, so in no order."
        until("the relay's answers", lambda: all(t[2] for t in self.way.told)); time.sleep(.3)
        stop(self.p, how); self.p.wait(30); lines = sorted({re.sub(r"(relay poll failed: ).*", r"\1<why>", re.sub(r"^<time> ", "<time> ", scrub(x, self.run.home))) for x in self.said().splitlines()}); self.run.note("serve", self.args, self.p.returncode, lines); self.log.close()

    def go_on(self, *bodies):
        "Asks for each, by turns as nobody may ask too often, and notes the answer and all that was done for it."
        for body in bodies:
            self.turn = not self.turn; by = "instinct" if self.turn else "grokbot"; id = self.ask(body, by=by); self.answered(id, by=by); self.calls(); self.notes()

    def ask(self, body, *more, by="grokbot"):
        r = subprocess.run([go, "ask", "muse", "--wait", "0s", *more, "--", body], env=self.run.environ(**at(getattr(self.r, by))), capture_output=True, text=True); assert r.returncode == 0, (body, r); return ident(r.stdout)

    def about(self, id, by="grokbot"): return json.load(urllib.request.urlopen(f"{getattr(self.r, by)}/v1/requests/{id}?wait=0", timeout=30))

    def answered(self, id, *wanted, by="grokbot"):
        "Waits until an ask has ended, or is `wanted`, and notes how."
        v = until(f"the answer to {id}", lambda: (v := self.about(id, by)) and v["status"] in (wanted or ("answered", "failed", "declined")) and v); self.run.note("answer", v["status"], v["reply"]["body"])

    def calls(self, *but):
        "Notes what T3 Code was asked since the last look, but for the listening."
        got = [(c[0], c[1]) for c in self.t3.asked() if c[0] not in ("events/stream", "events/poll")]; self.seen += got; self.run.note("asked T3 Code", [c for c in got if c[0] not in but])

    def notes(self):
        until("the relay's answers", lambda: all(t[2] for t in self.way.told)); told, self.way.told = self.way.told, []; told = [(t[0], json.loads(t[1] or "null"), t[2]) for t in told if not t[0].endswith(("/claim", "/ack"))]
        # What the relay refuses is said again and again, so how often is chance.
        self.run.note("told the relay", [t for t in told if t[2] < 400], sorted({scrub(json.dumps(t, sort_keys=True), self.run.home) for t in told if t[2] >= 400}))

    def did(self, tool, n=1): return until(f"{n} of {tool}", lambda: (got := [c for c in self.t3.calls if c[0] == tool]) and len(got) >= n and got)

    def inbox(self, who, n=1):
        "Waits for `n` requests in an agent's inbox, notes and answers them."
        got = {}
        def look(): got.update((q["id"], q) for q in json.loads(subprocess.run([go, "inbox", "--json"], env=self.run.environ(**at(getattr(self.r, who))), capture_output=True, text=True).stdout or "{}").get("requests") or []); return len(got) >= n
        until("something for " + who, look); got = got.values(); self.run.note("inbox of " + who, sorted((q["from"], q.get("kind"), q["body"]) for q in got))
        for q in got: subprocess.run([go, "reply", q["id"], "thanks"], env=self.run.environ(**at(getattr(self.r, who))), capture_output=True)

    def keeps(self, file, look):
        "Waits until a file is as it should be, and notes it."
        def now():
            try: d = json.load(open(file)); return d if look(d) else None
            except (OSError, ValueError, KeyError, IndexError): return None
        d = until("what is kept in " + os.path.basename(file), now); d.pop("cursors", None); d["asks"] = sorted(scrub(json.dumps(a), self.run.home) for a in d.get("asks", {}).values()); self.run.note("kept", json.dumps(d, sort_keys=True))


def starting(run):
    "t3 serve: what it needs to start, what it warns of and how it ends."
    own, auth = run.t3 + "/t3.json", run.t3 + "/t3-auth.json"; run("t3", "serve", code=1)
    for said in ("{", {}, {"relay": "", "agent": "muse"}): run.write(own, said); run("t3", "serve", code=1)
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); os.remove(auth); run("t3", "serve", code=1); run.write(auth, "{"); run("t3", "serve", code=1); signed_in(run, t3); os.chmod(auth, 0o644); run("t3", "serve", code=1); os.chmod(auth, 0o600)
        for args in (["--runtime-mode", "no"], ["--yolo", "--runtime-mode", "auto"], ["--t3-url", "http://example.com"], ["--t3-url", "x"], ["--config", run.home + "/none/t3.json"]): run("t3", "serve", *args, code=1)
        signed_in(run, t3, origin=""); run("t3", "serve", code=1)
        for args, ceiling, more in (([], "full-access", {}), ([], "auto", {}), (["--runtime-mode", " AUTO "], "auto", {}), (["--runtime-mode", "auto"], "approval-required", {"agent": "muse", "config_path": "/x.json"}), (["--runtime-mode", "inherit"], "auto-accept-edits", {}), (["--yolo", "--config", own], "", {"runtime_mode_ceiling": "auto"}), ([], None, {})):
            signed_in(run, t3, **more); t3.say["orchestrator_capabilities"] = failed("no such tool") if ceiling is None else {"runtimeMode": ceiling}
            b.begin(*args).ready(); b.end(signal.SIGINT if more else signal.SIGTERM); run.file(auth)


def launching(run):
    "Every way to ask the bridge for a new thread, and what it then asks of T3 Code."
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); b.begin().ready()
        b.go_on("just do it", "a line\nand another", "é" * 60, " \t[a](b) c", "project: first\nlook", "project: TWO\nworktree: yes\nlook", "Project : second\nmodel: opus\neffort: LOW\nmode: plan\nlook", "project: none such\nlook", "worktree: my-branch from main\nproject: p1\nlook", "worktree: b\nproject: p1\nlook", "worktree: off\nproject: p1\nlook",
            "provider: codex\nlook", "provider: codex\nmodel: nothing like it\nlook", "model: sol\neffort: min\nlook", "mode: auto\nlook", "mode: supervised\nlook", "mode: inherit\nlook", "mode: whatever\nlook", "project: first", "nothing: x\nlook", "watch", "send", "pinned things", "watch the build", "status update please", "archive the logs please", "projects\nplease", "threads idle\nand more")
        # Files go along, but for those T3 Code does not take.
        for n, text in (("a.txt", "one"), ("b.png", "\u0089PNG"), ("c.txt", "three")): open(run.home + "/" + n, "w").write(text)
        t3.say["/up"] = (200, "", "text/plain"); t3.say["t3_attachment_prepare_upload"] = lambda a: {"attachmentId": "up-" + a["upload"]["name"], **({"uploadUrl": "http://example.com/up"} if a["upload"]["name"] == "c.txt" else {"relativeUrl": "//up"} if a["upload"]["name"] == "a.txt" else {"uploadUrl": t3.url + "/up"})}
        files = [x for n in "a.txt b.png c.txt".split() for x in ("--attach", run.home + "/" + n)]; b.answered(b.ask("read these", *files)); run.note("uploads", [c[:2] if c[0] != "POST" else (c[1], *c[3:]) for c in t3.asked() if not c[0].startswith("events/")]); b.notes(); t3.say["/up"] = (500, "", "text/plain"); b.answered(b.ask("read this", *files[:2])); b.calls(); b.notes(); b.end()
        b.begin("--default-project", "second", "--default-provider", "codex", "--default-model", "gpt-astra", "--runtime-mode", "auto").ready(); b.go_on("x", "project: first\nx", "model: haiku\nx", "mode: supervised\nx"); b.end(); b.begin("--default-project", "second", "--runtime-mode", "inherit").ready(); b.go_on("x", "project: first\nx"); b.end()


def with_threads(run, r, t3):
    b = Bridge(run, r, t3); b.thread("idle"); b.thread("busy", "running", pendingRequestCount=2); b.thread(THREAD, said="x" * 1999 + "é" + "y" * 20)
    t3.say.update(t3_thread_configure={"threadId": "idle", "provider": "claudeAgent", "instanceId": "claude-home", "model": "claude-opus-5"}, t3_thread_transfer=lambda a: b.launch(a), t3_thread_search={"results": THREADS["threads"]}); return b.begin().ready()


def steering(run):
    "Every way to ask the bridge about a thread there is, or for something of it."
    with Relay() as r, T3() as t3:
        b = with_threads(run, r, t3)
        b.go_on("status idle", f"Status: https://app.t3.codes/e/threads/{THREAD}", "status gone", "watch idle", "watch idle and tell me\nmore", "watch gone", "unwatch idle", "stop idle", "interrupt idle: too slow\nreally", "stop gone", "threads", "threads running", "threads settled first", "Threads: unsettled no such", "find a <b>", "search: x", "projects", "MODELS")
        b.go_on("send idle: go on", "send idle go on", "steer idle: now", "queue: idle later", "queue idle: later\nand more", "thread: idle hello", "thread:idle", "send gone: x", "send idle:", "model: haiku\nsend idle: go on", "effort: low\nthread: idle hello", f"send https://app.t3.codes/threads/{THREAD}: hi", "send [a title](https://app.t3.codes/threads/idle) hi")
        b.go_on("switch idle to opus", "switch idle codex/gpt-sol effort min", "switch idle provider:agy", "switch idle", "switch idle to effort low", "fork idle", "fork idle: go on", "fork idle to haiku: go on", "fork idle as codex", "fork idle go on", "pin idle", "UNPIN: idle", "settle idle", "archive idle", "unsnooze idle")
        id = b.ask("snooze idle 90m"); v = until("the snooze", lambda: (v := b.about(id)) and v["status"] == "answered" and v); run.note("until", re.sub(r"\d{4}-\d\d-\d\dT[\d:]+Z", "<then>", v["reply"]["body"])); asked = b.did("t3_thread_organize")[-1][1]; soon = time.mktime(time.strptime(asked.pop("snoozedUntil"), "%Y-%m-%dT%H:%M:%SZ")) - time.mktime(time.gmtime()); run.note("asked", asked, str(round(soon / 600)))
        # Go names a year that Blood's times cannot hold.
        id = b.ask("snooze idle 2500000h"); run.note("for ages", until("the long snooze", lambda: (v := b.about(id)) and v["status"] in ("answered", "failed") and v["status"])); b.did("t3_thread_organize", 2); t3.asked(); b.go_on("status idle"); b.end()


def refusing(run):
    "What T3 Code can say no to."
    with Relay() as r, T3() as t3:
        b = with_threads(run, r, t3)
        for tool, body in (("t3_thread_launch", "x"), ("t3_project_list", "project: first\nx"), ("t3_project_list", "projects"), ("t3_project_list", "threads first"), ("t3_project_list", "project: first\nfind x"), ("orchestrator_capabilities", "x"), ("orchestrator_capabilities", "model: opus\nx"), ("orchestrator_capabilities", "models"), ("t3_thread_list", "threads"), ("t3_thread_search", "find x"),
                ("t3_thread_configure", "switch idle opus"), ("t3_thread_configure", "model: opus\nsend idle: x"), ("t3_thread_configure", "fork idle to opus: x"), ("t3_thread_transfer", "fork idle"), ("t3_thread_organize", "pin idle"), ("t3_thread_interrupt", "stop idle"), ("t3_thread_send", "send idle: x"), ("t3_thread_read", "status idle")):
            was = t3.say.get(tool, {}); run.note("without " + tool); t3.say[tool] = failed("the runtimeMode is broader"); b.go_on(body)
            if tool not in ("t3_thread_read", "t3_thread_send"): t3.say[tool] = {"content": [], "structuredContent": {}}; b.go_on(body)
            t3.say[tool] = was
        b.end()


FRAMED = lambda text: f"The words between <<<GUEST ab12>>> and its end are a guest's.\n\n<<<GUEST ab12>>>\n{text}\n<<<END GUEST ab12>>>"
def with_guest(run, r, t3): b = Bridge(run, r, t3); b.thread("idle"); b.way.change = lambda method, path, body, status, v: (status, {**v, "from_guest": True} if path.endswith("/claim") else v); return b.begin("--default-project", "second", "--default-model", "opus").ready()


REACH = ["t3_thread_" + verb for verb in "read send interrupt organize configure transfer search list".split()]
def guests(run):
    "A guest reaches none of the team's threads, in whatever way they ask."
    with Relay() as r, T3() as t3:
        b = with_guest(run, r, t3); verbs = ("watch idle", "unwatch idle", "status idle", "send idle: x", "steer idle: x", "queue idle: x", "thread: idle x", "stop idle", "interrupt idle", "switch idle opus", "fork idle", "fork idle: x", "pin idle", "archive idle", "snooze idle", "threads", "find x", "projects", "models", "project: first\nstatus idle", "mode: full-access\nsend idle: x")
        b.go_on(*verbs, *map(FRAMED, verbs)); assert b.seen and all("threadId" not in asked and tool not in REACH for tool, asked in b.seen), b.seen; b.end()


def guest_threads(run):
    "A guest gets a thread apart, where the owner is asked before each step."
    with Relay() as r, T3() as t3:
        b = with_guest(run, r, t3); launches = ("hello", "project: first\nworktree: yes\nprovider: codex\nmodel: sol\neffort: high\nmode: full-access\nhello", "mode: plan\nhello", "<<<GUEST 1>>>\nstatus idle", "é"); b.go_on(*launches, *map(FRAMED, launches))
        b.begins = "running"; id = b.ask("take long"); b.did("t3_thread_launch"); until("the note", lambda: "Started" in str(b.way.told)); b.calls("t3_thread_read"); thread = f"thr-{b.made}"; t3.tell("thread.needs_input", "g1", threadId=thread, requestId="perm", kind="approval"); until("the notice", lambda: "permission prompt" in str(b.way.told)); b.notes(); b.calls("t3_thread_read")
        b.thread(thread); t3.tell("thread.run_settled", "g2", threadId=thread, outcome="completed"); b.answered(id); b.end()


def telling(run):
    "What happens in a thread reaches those who asked or watch, once."
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); b.begins = "running"; b.begin().ready(); say = lambda *a: run("answer", *a, code=0, **at(r.grokbot))
        questions = {"q1": {"questions": [{"header": "Scope", "question": "All of it?", "options": [{"label": "Yes", "description": "all"}, {"label": "No"}]}, {"question": "And then?"}]}, "q2": {"requestId": "q2", "more": [1, "<é>"]}, "q3": failed("no such request")}; open_ = []
        t3.say["t3_pending_request"] = lambda a: {"requestIds": list(open_)} if a["action"] == "list" else questions.get(a["requestId"], {}) if a["action"] == "read" else {}
        settled = lambda id, thread, **a: t3.tell("thread.run_settled", id, threadId=thread, **{"outcome": "completed", **a}); noted = lambda text: until("a note of " + text, lambda: any(text in t[1] for t in b.way.told))
        id = b.ask("take long"); b.did("t3_thread_launch"); noted("Started"); b.keeps(b.state, lambda d: d["asks"][id]); b.calls("t3_thread_read")
        # A permission is told of once and is never given.
        t3.tell("thread.needs_input", "p1", threadId="thr-1", requestId="perm", kind="approval"); noted("permission prompt"); t3.tell("thread.needs_input", "p2", threadId="thr-1", requestId="perm-2"); b.did("t3_pending_request", 2); b.keeps(b.state, lambda d: d["asks"][id].get("permission_noted")); t3.tell("thread.input_resolved", "p3", threadId="thr-1", resolution="approved"); noted("input resolved"); b.calls("t3_thread_read"); b.notes()
        for n, q in enumerate(("q1", "q2", "q3")):
            open_[:] = [q]; t3.tell("thread.needs_input", "i" + q, threadId="thr-1", requestId=q if n else ""); b.answered(id, "needs_input"); b.keeps(b.state, lambda d: d["asks"][id].get("pending_request_id") == q)
            if n == 1: open_[:] = []
            say(id, f"answer {n}\nand more"); noted("Forwarded answer"); b.keeps(b.state, lambda d: d["asks"][id].get("answered_count") == n + 1); b.calls("t3_thread_read"); b.notes()
        open_[:] = []; b.thread("thr-1", said="The end."); settled("s1", "thr-1", runId="run-1"); b.answered(id); settled("s1", "thr-1"); b.keeps(b.state, lambda d: d["asks"][id].get("done")); b.calls("t3_thread_read"); b.notes()
        # An answer that cannot be passed on, a run that failed, and a thread that is gone.
        id = b.ask("another"); b.did("t3_thread_launch"); noted("Started"); open_[:] = ["q1"]; t3.tell("thread.needs_input", "i4", threadId=f"thr-{b.made}", requestId="q1"); b.answered(id, "needs_input"); b.keeps(b.state, lambda d: d["asks"][id].get("pending_request_id")); open_[:] = []; t3.say["t3_thread_send"] = failed("not now"); say(id, "too late"); b.answered(id, "failed"); b.calls("t3_thread_read"); b.notes()
        for end in ("failed", "gone"):
            id = b.ask("a third"); b.did("t3_thread_launch"); noted("Started"); thread = f"thr-{b.made}"
            if end == "gone": del b.threads[thread]
            else: b.thread(thread, "failed", said="")
            settled("e" + end, thread, outcome=end); b.answered(id); b.calls("t3_thread_read"); b.notes()
        # A thread that is busy ends another run first, which answers nothing.
        t3.say["t3_thread_send"] = {}; b.thread("busy", "running", run="old"); id = b.ask("send busy: and this"); noted("Sent message"); b.thread("busy", said="Old words.", run="old"); settled("o1", "busy", runId="old"); settled("o2", "busy"); time.sleep(.5); run.note("not yet", b.about(id)["status"]); b.thread("busy", said="New words.", run="new"); settled("o3", "busy", runId="new"); b.answered(id); b.calls("t3_thread_read"); b.notes()
        # A look that fails is made again, and the place in the events is kept back for it.
        b.thread("busy", "running"); id = b.ask("watch busy and see"); noted("Watching"); t3.say["t3_thread_read"], good = failed("a hiccup"), t3.say["t3_thread_read"]; settled("w1", "busy"); until("the hiccup", lambda: "a hiccup" in b.said()); run.note("cursor kept back", json.load(open(b.state))["cursors"]["thread.run_settled"]); b.thread("busy", said="Seen at last."); t3.say["t3_thread_read"] = good; b.answered(id); until("the cursor", lambda: json.load(open(b.state))["cursors"]["thread.run_settled"] == "after-w1"); b.calls("t3_thread_read"); b.notes(); b.keeps(b.state, lambda d: not d.get("watches"))
        # Watches from the command line: one-shot or for good, and for some events only.
        b.thread("seen", said="Seen at last.")
        for args in (["seen", "--notify", "instinct", "--note", "look <here>"], ["seen", "--notify", "grokbot", "--events", "pr"], ["seen", "--notify", "instinct", "--once", "--events", "input"], ["seen", "--notify", "nobody", "--events", "input"]): run("t3", "watch", *args, code=0)
        t3.tell("pr.watch_wake", "r1", threadId="seen", detail="checks passed"); b.inbox("grokbot"); b.inbox("instinct"); settled("s5", "seen", runId="run-9"); settled("s5", "seen"); b.inbox("instinct"); until("the thanks to be read", lambda: any("/ack" in t[0] for t in b.way.told))
        open_[:] = ["q1"]; t3.tell("thread.needs_input", "n1", threadId="seen", requestId="q1"); b.inbox("instinct", 2); open_[:] = []; t3.tell("thread.needs_input", "n2", threadId="seen", requestId="perm"); b.inbox("instinct", 2); b.calls("t3_thread_read", "t3_pending_request"); id = b.ask("unwatch seen"); b.answered(id); run("t3", "unwatch", "seen", "--notify", "nobody", code=0); b.keeps(b.state, lambda d: len(d["watches"]["seen"]) == 2)
        del b.threads["seen"]; settled("s6", "seen"); b.inbox("instinct"); b.keeps(b.state, lambda d: len(d["watches"]["seen"]) == 1); b.notes(); until("the cursors", lambda: (c := json.load(open(b.state))["cursors"]) and (c["thread.needs_input"], c["thread.run_settled"]) == ("after-n2", "after-s6")); b.end()
        # After a restart it goes on where it was, and reads what it missed.
        b.begins = "running"; b.begin().ready(); run.note("from", sorted(json.dumps(c[1], sort_keys=True) for c in t3.asked() if c[0] == "events/stream")); id = b.ask("over a restart"); b.did("t3_thread_launch"); noted("Started"); b.keeps(b.state, lambda d: d["asks"][id]); b.end(); thread = f"thr-{b.made}"; b.thread(thread, said="While away."); pages = [{"events": [{"eventId": "x1", "cursor": "c1", "data": {"type": "thread.run_settled", "threadId": "unknown"}}], "cursor": "c1", "hasMore": True}, {"events": [{"eventId": "x2", "cursor": "c2", "data": {"threadId": thread, "outcome": "completed"}}, {"eventId": "x3", "cursor": "c3", "data": 5}], "cursor": "c9"}]
        t3.say["events/poll"] = lambda a: pages.pop(0) if pages and a["name"] == "thread.run_settled" else {"events": []}; b.begin().ready(); t3.asked(); t3.held["thread.run_settled"].put(None); b.answered(id); until("the cursor", lambda: json.load(open(b.state))["cursors"]["thread.run_settled"] == "c9"); run.note("polled", [c[1] for c in t3.asked() if c[0] == "events/poll" and c[1]["name"] == "thread.run_settled"][:2])
        b.end(); d = json.load(open(b.state)); lost = b.ask("send busy: finish it", by="instinct"); gone = b.ask("send nowhere: finish it", by="instinct"); b.thread("busy", said="Recovered.", run="run-2")
        for q in (lost, gone): urllib.request.urlopen(urllib.request.Request(f"{r.muse}/v1/requests/{q}/claim", b"", {"Content-Type": "application/json"}))
        d["asks"] = {q: {"request_id": q, "from": "instinct", "thread_id": t, "ignore_run_id": "run-1", "sending": True, "pending_send_body": "finish it", "pending_send_mode": "queue", "created_at": moment(-1), "updated_at": moment(-1)} for q, t in ((lost, "busy"), (gone, "nowhere"))}; run.write(b.state, d); t3.say["t3_thread_send"] = lambda a: {} if a["threadId"] == "busy" else failed("not found")
        b.begin().ready(); b.answered(lost, by="instinct"); b.answered(gone, by="instinct"); b.keeps(b.state, lambda d: d["asks"][lost].get("done") and gone not in d["asks"]); run.note("sent", sorted(scrub(json.dumps(c[1], sort_keys=True), run.home) for c in t3.asked() if c[0] == "t3_thread_send")); b.end()


def closing(run):
    "A reply to an ask that is closed is given up, and one to an ask that is still open is not. Go tries both again, so it has no part in this."
    if run.is_go: return
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); b.begins = "running"; b.begin().ready(); kept = lambda: json.load(open(b.state)); noted = lambda text: until("a note of " + text, lambda: any(text in t[1] for t in b.way.told))
        refused = lambda id: [t for t in b.way.told if t[0].endswith(f"/{id}/reply") and t[2] == 409]
        # Someone else answers it while its thread is at work.
        id = b.ask("take long"); noted("Started"); until("the ask to be kept", lambda: id in kept().get("asks", {}))
        urllib.request.urlopen(urllib.request.Request(f"{r.muse}/v1/requests/{id}/reply", json.dumps({"body": "By hand.", "status": "answered"}).encode(), {"Content-Type": "application/json"}))
        b.thread("thr-1", said="Too late."); t3.tell("thread.run_settled", "c1", threadId="thr-1", outcome="completed"); until("the ask to be let go", lambda: kept()["asks"][id].get("done")); until("the cursor", lambda: kept()["cursors"].get("thread.run_settled") == "after-c1")
        time.sleep(4); assert len(refused(id)) == 1, refused(id); assert b.about(id)["reply"]["body"] == "By hand."
        # The thread asks something and goes on without the answer: the relay takes no reply until the asker gives it.
        id = b.ask("ask me"); b.did("t3_thread_launch", 2); until("the ask to be kept", lambda: id in kept()["asks"]); t3.say["t3_pending_request"] = lambda a: {"requestIds": ["q1"]} if a["action"] == "list" else {"questions": [{"question": "Which?"}]}
        t3.tell("thread.needs_input", "c2", threadId="thr-2", requestId="q1"); until("the question", lambda: b.about(id)["status"] == "needs_input"); t3.say["t3_pending_request"] = {"requestIds": []}
        b.thread("thr-2", said="Went on."); t3.tell("thread.run_settled", "c3", threadId="thr-2", outcome="completed"); until("two refusals", lambda: len(refused(id)) > 1); assert not kept()["asks"][id].get("done") and kept()["cursors"]["thread.run_settled"] == "after-c1"
        t3.say["t3_thread_send"] = {}; run("answer", id, "that one", code=0, **at(r.grokbot)); v = until("the answer", lambda: (v := b.about(id)) and v["status"] == "answered" and v); assert "Went on." in v["reply"]["body"], v; until("the cursor", lambda: kept()["cursors"]["thread.run_settled"] == "after-c3"); b.end(); run.log.clear()


ENDS = "forbidden access_denied invalid_params invalid_input validation_failed permission_denied".split()
def late(run):
    "A reply nobody waits for any more goes into the thread that asked, once."
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); older(b.way); theirs = Between(r.instinct); older(theirs); beside, apart = run.t3 + "/other.json", run.home + "/apart/other.json"; os.mkdir(run.home + "/apart"); [run.config(p, theirs.url, "instinct") for p in (beside, apart)]; signed_in(run, t3, agent="muse", config_path=b.own)
        near = run.write(run.t3 + "/near.json", {**json.load(open(beside)), "relay_urls": [b.way.url + "/"]})
        def asks(body, config, thread): return ident(run("ask", "grokbot", body, "--wait", "0s", code=0, TINCAN_CONFIG=config, T3CODE_THREAD_ID=thread))
        def replies(id, text): run("reply", id, text, code=0, **at(r.grokbot))
        refusal = lambda code: failed('OrchestratorMcpFailure: {"code" : "' + code + '"}'); tries = collections.Counter(); b.thread("t-ok")
        def send(a):
            t, key = a["threadId"], a["clientRequestId"]; tries[key] += 1
            return {"t-gone": failed("thread was deleted"), "t-lost": refusal("Thread_Not_Found"), "t-never": refusal("runtime_mode_escalation_denied"), "t-bad": refusal("invalid_argument"), "t-empty": (200, {"jsonrpc": "2.0", "id": 1}) if tries[key] < 2 else {}, **{"t-" + c: refusal(c) for c in ENDS}, "t-later": refusal("busy") if tries[key] < 2 else {}}.get(t, {})
        t3.say["t3_thread_send"] = send; threads = ("t-ok", "t-gone", "t-lost", "t-never", "t-bad", "t-later"); escape = run.t3 + "/escape.json"; os.symlink(apart, escape)
        # Asked and answered while no bridge runs.
        ids = {(c, t): asks(f"from {t}\n\twith <words>", c, t) for c in (b.own, beside, near) for t in threads}; ids["apart", "t-ok"] = asks("out of reach", apart, "t-ok"); ids["escape", "t-ok"] = asks("out of reach by a link", escape, "t-ok"); notice = ident(run("ask", "grokbot", "fyi", "--notify", code=0, TINCAN_CONFIG=b.own, T3CODE_THREAD_ID="t-ok"))
        stray = ident(subprocess.run([go, "ask", "grokbot", "no thread", "--wait", "0s"], env=run.environ(TINCAN_CONFIG=b.own), capture_output=True, text=True).stdout)
        subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True)
        for (c, t), id in ids.items(): replies(id, f"to {t} of {os.path.basename(c)}" + ("\n" + "z" * 17000 if t == "t-ok" else ""))
        replies(stray, "to nobody"); acked = lambda way: "".join(t[1] for t in way.told if t[0].endswith("/ack") and 0 < t[2] < 300)
        b.begin().ready(); until("every reply to be dealt with", lambda: all(ids[b.own, t] in acked(b.way) for t in threads) and stray in acked(b.way) and all(ids[near, t] in acked(theirs) for t in threads) and all(ids[beside, t] in acked(theirs) for t in ("t-ok", "t-gone", "t-lost", "t-later")), 60)
        b.keeps(b.routes, lambda d: True); run.log.pop(); run.note("routes", in_order(b.routes)); run.note("sent", sorted((c[1]["threadId"], c[1]["mode"], scrub(c[1]["clientRequestId"], run.home), scrub(c[1]["message"], run.home)) for c in t3.asked() if c[0] == "t3_thread_send")); run.note("times", sorted(tries.values())); b.inbox("instinct", 2); run.note("never asked of another's", [t for t in theirs.told for c in ("apart", "escape") if ids[c, "t-ok"] in t[1]]); b.end()
        # One that T3 Code has, but the relay does not know of, is not sent again.
        b.way.refuse = lambda path: path.endswith("/ack")
        id = asks("twice?", b.own, "t-ok"); subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True); replies(id, "once"); b.begin().ready(); b.did("t3_thread_send"); until("it to be kept", lambda: json.load(open(b.routes))["routes"][id].get("delivered_gen") == 1); time.sleep(.5); b.end()
        b.way.refuse, b.way.told = lambda path: False, []; b.begin().ready(); until("the reply to be read", lambda: id in acked(b.way)); b.calls(); b.end()
        # A question goes there, and so does the answer after it.
        b.way.told, theirs.told = [], []; b.begin().ready()
        for c, way in ((b.own, b.way), (beside, theirs)):
            id = asks("which one?", c, "t-ok"); subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True); run("reply", id, "This or that?", "--status", "needs_input", code=0, **at(r.grokbot)); until("the question to be read", lambda: acked(way).count(id) == 1); b.did("t3_thread_send")
            run("answer", id, "that", code=0, TINCAN_CONFIG=c); subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True); replies(id, "that it is"); until("the answer to be read", lambda: acked(way).count(id) == 2); b.keeps(b.routes, lambda d: d["routes"][id].get("delivered_gen") == 2); run.log.pop(); b.calls()
        # An answer without a result says nothing of whether T3 Code took it. What it will never take is not sent again.
        ends = ["t-" + c for c in ENDS]; ids = {t: asks("to " + t, b.own if t == "t-empty" else beside, t) for t in ("t-empty", *ends)}; subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True); [replies(id, "for " + t) for t, id in ids.items()]
        until("the empty answer's reply to be read", lambda: ids["t-empty"] in acked(b.way)); kept = lambda: json.load(open(b.routes))["routes"]; until("each to be given up", lambda: all(kept()[ids[t]].get("undeliverable") for t in ends)); run.note("given up", [kept()[ids[t]]["undeliverable_reason"] for t in ends]); run.note("sent", sorted((c[1]["threadId"], c[1]["message"]) for c in t3.asked() if c[0] == "t3_thread_send")); b.end()
        # Whoever still waits takes its reply itself.
        b.way.change = lambda method, path, body, status, v: (status, v); b.begin().ready(); id = asks("still here", b.own, "t-ok"); subprocess.run([go, "inbox"], env=run.environ(**at(r.grokbot)), capture_output=True); replies(id, "at once"); run("get", id, code=0, TINCAN_CONFIG=b.own, T3CODE_THREAD_ID="t-ok"); time.sleep(7); b.calls(); b.end()


def over_https(run):
    "The bridge with a T3 Code server on https, which curl talks to. No program's arguments show the sign-in."
    d = tempfile.mkdtemp(); cert, key = d + "/cert.pem", d + "/key.pem"
    open(d + "/cnf", "w").write("[req]\ndistinguished_name=n\nx509_extensions=v\nprompt=no\n[n]\nCN=localhost\n[v]\nsubjectAltName=DNS:localhost\nbasicConstraints=critical,CA:TRUE\n"); subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", cert, "-days", "2", "-config", d + "/cnf"], check=True, capture_output=True)
    with Relay() as r, T3() as t3:
        t3.url = t3.url.replace("127.0.0.1", "localhost")
        # Go asks the system whom to trust on a Mac, so there its side goes without.
        if not run.is_go or sys.platform != "darwin": c = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); c.load_cert_chain(cert, key); t3.server.socket = c.wrap_socket(t3.server.socket, server_side=True, do_handshake_on_connect=False); t3.url = t3.url.replace("http:", "https:")
        b = Bridge(run, r, t3); hidden = "hidden-" + os.urandom(8).hex(); signed_in(run, t3, token=hidden); shown, over = [], threading.Event(); trust = {"SSL_CERT_FILE": cert}
        def look():
            while not over.wait(.3): shown.append(subprocess.run(["ps", "-axww", "-o", "args"], capture_output=True, text=True, errors="replace").stdout)
        looking = threading.Thread(target=look); looking.start()
        try:
            b.begins = "running"; b.begin(**trust).ready(); open(run.home + "/a.txt", "w").write("one"); t3.say["/up"] = (200, "", "text/plain"); t3.say["t3_attachment_prepare_upload"] = {"attachmentId": "up", "relativeUrl": "/up"}
            id = b.ask("read this", "--attach", run.home + "/a.txt"); b.did("t3_thread_launch"); run.note("upload", [(c[4] == "Bearer " + hidden, c[5]) for c in t3.calls if c[1] == "/up"]); b.keeps(b.state, lambda d: d["asks"][id]); t3.say["t3_pending_request"] = lambda a: {"requestIds": ["q"], "questions": [{"question": "Which?"}]}
            t3.tell("thread.needs_input", "e1", threadId="thr-1", requestId="q"); b.answered(id, "needs_input"); b.keeps(b.state, lambda d: d["asks"][id].get("pending_request_id")); run("answer", id, "this", code=0, **at(r.grokbot)); b.keeps(b.state, lambda d: d["asks"][id].get("answered_count")); b.thread("thr-1"); t3.tell("thread.run_settled", "e2", threadId="thr-1", outcome="completed"); b.answered(id); b.calls("t3_thread_read"); run("t3", "threads", code=0, **trust)
            until("a look at the arguments", lambda: len(shown) > 2); t3.say["/token"] = {"access_token": hidden + "-2", "expires_in": 2592000}; b.end(); signed_in(run, t3, token=hidden, expires_at=moment(.5), refresh_token=hidden + "-3", token_endpoint=t3.url + "/token", client_id="me"); b.begin(**trust).ready(); until("the renewal", lambda: "rotated" in b.said()); b.end()
        finally: over.set(); looking.join()
        assert hidden not in "".join(shown), "a token is in a program's arguments"


def proxied(run):
    "A late reply for an agent whose relay is behind a proxy, which only Go goes through."
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); b.thread("t-ok"); way = Between(r.instinct); beside = run.t3 + "/other.json"
        if not run.is_go: run.stand_in(run.home + "/bin/tincan-go", f"#!/bin/sh\necho \"$1\" >> '{run.home}/handed'\nTS_SOCKET='{TAILNET}' exec '{go}' \"$@\"\n")
        run.write(beside, {**json.load(open(run.config(beside, "http://relay.example.com", "instinct"))), "proxy": way.url}); older(way)
        id = ident(run("ask", "grokbot", "far away", "--wait", "0s", code=0, TINCAN_CONFIG=beside, T3CODE_THREAD_ID="t-ok")); run("reply", id, "from afar", code=0, **at(r.grokbot)); b.begin().ready(); b.did("t3_thread_send"); b.keeps(b.routes, lambda d: d["routes"][id].get("inline_done")); run.log.pop(); run.note("routes", in_order(b.routes)); b.calls(); time.sleep(4); run.note("once", str(len(t3.asked()))); b.end()
        assert run.is_go or set(open(run.home + "/handed").read().split()) == {"ask", "get"}, "the Go program was asked for something else"


def renewing(run):
    "The sign-in while the bridge runs: renewed once, taken from its file, and told of before it ends."
    auth = run.t3 + "/t3-auth.json"
    with Relay() as r, T3() as t3:
        b = Bridge(run, r, t3); tokens = lambda: run.note("signed in as", sorted({c[4]["Authorization"] for c in t3.asked() if isinstance(c[4], dict)})); b.thread("idle"); logged = lambda text: until("a log of " + text, lambda: text in b.said())
        end = dict(expires_at=moment(.51), refresh_token="secret-refresh", token_endpoint=t3.url + "/token", client_id="me", scope="a", token_source="oauth", issued_at=moment(-29)); t3.say["/token"] = {"access_token": "renewed-token", "refresh_token": "renewed-refresh", "expires_in": 2592000}
        signed_in(run, t3, **end); b.begin("--notify-expiry", "grokbot").ready(); logged("rotated"); time.sleep(3.5); run.note("asked to renew", [(*c[:5], sorted(urllib.parse.parse_qsl(c[5]))) for c in t3.calls if c[1] == "/token"]); t3.asked(); b.answered(b.ask("status idle")); tokens(); saved(run, auth); b.end()
        for said in ((400, {"error": "invalid_grant", "error_description": "secret-refresh secret-token"}, "application/json"), {"token_type": "x"}, (302, "", "text/plain", {"Location": "/else"}), "no"):
            t3.say["/token"] = said; signed_in(run, t3, **end); run.write(b.state, {}); b.begin("--notify-expiry", " grokbot ").ready(); logged("attempt failed"); b.inbox("grokbot"); run.note("asked to renew", len([c for c in t3.calls if c[1] == "/token"])); b.answered(b.ask("status idle")); tokens(); b.keeps(b.state, lambda d: d.get("last_expiry_alert_date")); b.end()
        # Without a new refresh token the old one stays.
        t3.say["/token"] = {"access_token": "renewed-token", "expires_in": 2592000}; signed_in(run, t3, **end); b.begin().ready(); logged("rotated"); b.end(); saved(run, auth)
        # Told once a day, with the time that is left.
        signed_in(run, t3, expires_at=moment(3.51)); b.begin("--notify-expiry", "grokbot").ready(); time.sleep(1); b.notes(); b.end()
        for days in (3.51, -2, 6): signed_in(run, t3, expires_at=moment(days)); run.write(b.state, {}); b.begin("--notify-expiry", "grokbot").ready(); b.inbox("grokbot") if days < 5 else time.sleep(1); b.end()
        signed_in(run, t3, expires_at=moment(1)); b.begin("--notify-expiry", "nobody").ready(); logged("failed to send"); b.end()
        # A new sign-in in the file is used at once, and one that is no use is left alone.
        signed_in(run, t3); b.begin().ready(); time.sleep(.5); signed_in(run, t3, token="another-token"); logged("reloaded"); t3.asked(); b.answered(b.ask("status idle")); tokens(); run.write(auth, "{"); logged("ignore unreadable"); signed_in(run, t3, origin="http://127.0.0.1:1", token="elsewhere"); logged("changed origin"); b.answered(b.ask("status idle")); tokens()
        t3.held["pr.watch_wake"].put(["error", {"error": {"code": 3, "message": "three"}}]); logged("three"); b.end()
        t3.say["events/stream"] = (401, "secret-token", "text/plain"); signed_in(run, t3); b.begin(); logged("rejected on pr.watch_wake"); [logged("rejected on " + k) for k in KINDS]; b.end()
    assert not re.search("(secret|renewed|another)-(token|refresh)", str([x for x in run.log if x[0] == "serve"])), "a token is in the log"



def played(case, binary):
    "What a case noted with one binary, and what went wrong."
    run = Runner(binary)
    try:
        case(run)
    except Exception as e:
        return run.log, f"{binary} broke the case: {type(e).__name__}: {e}"
    return run.log, ""


bad = 0
only = sys.argv[4:]
cases = [case for case in [routes_cli, routes_mcp, together, watching, looking, signing_in, approving, wiring, checking, starting, launching, steering, refusing, guests, guest_threads, telling, closing, late, over_https, proxied, renewing] if not only or case.__name__ in only]
if len(cases) < len(set(only)): raise SystemExit("there is no such case")
# Each has a home and a relay of its own, so they need not wait for each other.
with concurrent.futures.ThreadPoolExecutor(8) as pool: ran = [(case, [pool.submit(played, case, binary) for binary in (go, other)]) for case in cases]
for case, runs in ran:
    if os.environ.get("T3_CONTRACT_SHOW"): print("\n".join(str(step) for step in runs[1].result()[0]))
    logs, broken = zip(*(r.result() for r in runs))
    broken = [why for why in broken if why]
    if broken and os.environ.get("T3_CONTRACT_SHOW"): print("the last step was", logs[0][-1:])
    for why in broken:
        bad += 1
        print(f"FAIL {case.__name__}: {why[:1500]}")
    same = 0
    for a, b in zip(*logs):
        if a == b:
            same += 1
            continue
        bad += 1
        print(f"FAIL {case.__name__}: {a[0]}")
        for x, y in zip(a, b):
            if x != y:
                x, y = str(x), str(y); k = max(0, next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y))) - 200)
                print(f"       go:    {x[k:k + 600]!r}\n       other: {y[k:k + 600]!r}")
    if len(logs[0]) != len(logs[1]):
        bad += 1
        print(f"FAIL {case.__name__}: {len(logs[0])} steps against {len(logs[1])}")
    print(f"ok   {case.__name__}: {same} of {len(logs[0])} steps match")
sys.exit(bool(bad))
