"""Runs the T3 Code bridge of two tincan binaries and compares them.

Usage: t3_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Everything is on loopback in temporary homes: a relay of its own for each binary
and a stand-in for the T3 Code server. The programs run without tincan-go
beside them, so what the other binary says is its own.
"""
import atexit, concurrent.futures, json, os, re, select, shutil, subprocess, sys, tempfile, time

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
    s = re.sub(r"127\.0\.0\.1:\d+", "<addr>", s)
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
cases = [case for case in [routes_cli, routes_mcp, together, watching] if not only or case.__name__ in only]
# Each has a home and a relay of its own, so they need not wait for each other.
with concurrent.futures.ThreadPoolExecutor(6) as pool: ran = [(case, [pool.submit(played, case, binary) for binary in (go, other)]) for case in cases]
for case, runs in ran:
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
