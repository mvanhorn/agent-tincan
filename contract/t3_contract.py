"""Runs the T3 Code bridge of two tincan binaries and compares them.

Usage: t3_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Everything is on loopback in temporary homes: a relay of its own for each binary
and a stand-in for the T3 Code server. The programs run without tincan-go
beside them, so what the other binary says is its own.
"""
import atexit, base64, concurrent.futures, hashlib, http.server, json, os, re, select, shutil, subprocess, sys, tempfile, threading, time, urllib.error, urllib.parse, urllib.request

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = os.path.realpath(tempfile.mkdtemp(prefix="tincan-contract-"))
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other, relaybin = map(os.path.abspath, sys.argv[1:4])
THREAD = "3f2b8c1e-aaaa-4bbb-8ccc-0123456789ab"


def scrub(s, home):
    "Hide values that differ on every run: ids, times, ports and paths."
    s = s.replace(home, "<home>")
    s = re.sub(r"\b[0-9a-f]{20}\b", "<id>", s)
    s = re.sub(r"\bgroup-[A-Z2-7]{26}\b", "<group>", s)
    s = re.sub(r"\bcli-\d{16,}\b", "cli-<n>", s)
    s = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)", lambda m: m.group() if m.group() in KNOWN else "<time>", s)
    s = re.sub(r"(127\.0\.0\.1|localhost):\d+", r"<\1>", s)
    # Only Go says what its JSON library stumbled on.
    s = re.sub(r"unexpected end of JSON input|invalid character '.+?' (looking for beginning of|after|in) [a-z :]+( ?\(expecting '.'\))?", "it is not valid JSON", s)
    s = re.sub(r'json: cannot unmarshal[^\n]*?(?=",?\n|\n|$)', "it is not valid JSON", s)
    s = re.sub(r'(unreachable as \S+: )(Get .*?connection refused|the relay cannot be reached)', r"\1no way there", s)
    s = re.sub(r"\b(REPLY|TASK) [A-Z2-7]{16}\b", r"\1 <mark>", s)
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
        # Alone in a folder, with a tincan-go that only says it was asked.
        self.binary = self.home + "/bin/tincan"; os.mkdir(self.home + "/bin"); shutil.copy(binary, self.binary)
        if binary != go: self.stand_in(self.home + "/bin/tincan-go", "#!/bin/sh\necho 'handed to Go' >&2\nexit 97\n")
        self.t3 = self.home + "/.config/tincan"; os.makedirs(self.t3, 0o700)
        self.usual = self.home + ("/Library/Application Support/tincan" if sys.platform == "darwin" else "/.config/tincan"); os.makedirs(self.usual, 0o700, exist_ok=True)

    def stand_in(self, path, text): open(path, "w").write(text); os.chmod(path, 0o755)

    def environ(self, **more): return {"HOME": self.home, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR": tempfile.tempdir, **more}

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
        self.say, self.calls, self.lock, t3 = {}, [], threading.Lock(), self
        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"
            def log_message(self, *a): pass
            def answer(self, status, body, kind="application/json", **headers):
                body = body if isinstance(body, bytes) else body.encode() if isinstance(body, str) else json.dumps(body).encode()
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
        q = json.loads(body); p = dict(q["params"]); meta = p.pop("_meta"); method, name = q["method"], p.get("name", "")
        with self.lock: self.calls.append((name or method, p.get("arguments", p), q["jsonrpc"], meta, {k: h.headers.get(k) for k in ("Authorization", "Content-Type", "Accept", "MCP-Protocol-Version", "MCP-Method", "MCP-Name")}, h.command, h.path))
        said = self.say.get(name if method == "tools/call" else method, {})
        if callable(said): said = said(p.get("arguments", p))
        if isinstance(said, tuple): return h.answer(*said[:3], **(said[3] if len(said) > 3 else {}))
        if isinstance(said, list): return self.stream(h, said)
        if method == "tools/call" and not (isinstance(said, dict) and ("content" in said or "structuredContent" in said or "isError" in said)): said = {"structuredContent": said, "content": [{"type": "text", "text": json.dumps(said)}]}
        h.answer(200, {"jsonrpc": "2.0", "id": q["id"], "result": said})

    def stream(self, h, items):
        "Server-sent events: text as it is, and the rest as notifications of [method, params]."
        h.close_connection = True; h.send_response(200); h.send_header("Content-Type", "text/event-stream; charset=utf-8"); h.send_header("Connection", "close"); h.end_headers()
        for i in items: h.wfile.write((i if isinstance(i, str) else "data: " + json.dumps({"jsonrpc": "2.0", "method": "notifications/events/" + i[0], "params": i[1]}) + "\n\n").encode()); h.wfile.flush()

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
cases = [case for case in [routes_cli, routes_mcp, together, watching, looking, signing_in, approving, wiring, checking] if not only or case.__name__ in only]
# Each has a home and a relay of its own, so they need not wait for each other.
with concurrent.futures.ThreadPoolExecutor(6) as pool: ran = [(case, [pool.submit(played, case, binary) for binary in (go, other)]) for case in cases]
for case, runs in ran:
    if os.environ.get("T3_CONTRACT_SHOW"): print("\n".join(str(step) for step in runs[1].result()[0]))
    logs, broken = zip(*(r.result() for r in runs))
    broken = [why for why in broken if why]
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
