"""Runs the same commands through two tincan binaries and compares them.

Usage: cli_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Covers the help of every command in inventory/, usage errors, and one
conversation between two agents, each binary against its own fresh relay.
"""
import atexit, glob, hmac, http.server, json, os, re, shutil, subprocess, sys, tempfile, threading, time

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

go, other, relaybin = map(os.path.abspath, sys.argv[1:4])
here = os.path.dirname(os.path.abspath(__file__))


def scrub(s, home):
    "Hide values that differ on every run: ids, times, ports and paths."
    s = s.replace(home, "<home>")
    s = re.sub(r"\b[0-9a-f]{20}\b", "<id>", s)
    s = re.sub(r"\bgroup-[A-Z2-7]{26}\b", "<group>", s)
    s = re.sub(r"\d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d)", "<time>", s)
    s = re.sub(r"127\.0\.0\.1:\d+", "<addr>", s)
    s = re.sub(r"\b\d\d:\d\d\b", "<clock>", s)
    s = re.sub(r"\b(REPLY|TASK) [A-Z2-7]{16}\b", r"\1 <mark>", s)
    s = re.sub(r"\bin \d[\d.]*m?s\b|(?<=round_trip_ms\":)\d+", "<took>", s)
    s = re.sub(r'(?<="rev": )\d+', "<rev>", s)
    s = re.sub(r"\.tincan-\w+", ".tincan-<random>", s)
    s = re.sub(r'(?<="(hash)": )"\w+"|(?<="(prev_hash)": )"\w*"', "<hash>", s)
    return re.sub(r"\b(just now|\d+s( ago)?)", "<age>", s)


class Relay:
    def __init__(self, **env):
        self.env = env

    def __enter__(self):
        out = tempfile.mktemp()
        self.p = subprocess.Popen([relaybin, "-test.run", "TestServe", "-test.timeout", "0"],
                                  env={**os.environ, "TINCAN_TESTRELAY_OUT": out, **self.env}, stdout=-3, stderr=-3)
        end = time.time() + 60
        while not (os.path.exists(out) and open(out).read().count("\n") == 3):
            if self.p.poll() is not None or time.time() > end:
                raise SystemExit("the test relay did not start")
            time.sleep(0.02)
        self.muse, self.instinct, self.grokbot = open(out).read().split()
        return self

    def __exit__(self, *a):
        self.p.kill()
        self.p.wait()


class Runner:
    def __init__(self, binary):
        self.binary, self.home, self.log = binary, os.path.realpath(tempfile.mkdtemp()), []

    def environ(self, relay, **more):
        return {"HOME": self.home, "PATH": os.environ["PATH"], **({"TINCAN_RELAY": relay} if relay else {}), **more}

    def start(self, *args, relay="", **more):
        "Runs a command beside the others. `ended` waits for it and logs it."
        return args, subprocess.Popen([self.binary, *args], env=self.environ(relay, **more), cwd=self.home, stdout=-1, stderr=-1, text=True)

    def ended(self, job):
        args, p = job; out, err = p.communicate(timeout=60)
        self.log.append((scrub(" ".join(args), self.home), p.returncode, scrub(out, self.home), scrub(err, self.home)))
        return out

    def __call__(self, *args, relay="", stdin="", code=None, unordered=False, **more):
        env = self.environ(relay, **more)
        r = subprocess.run([self.binary, *args], env=env, cwd=self.home, input=stdin, capture_output=True, text=True, timeout=60)
        out = scrub(r.stdout, self.home)
        # The relay lists asks of one moment in any order.
        if unordered: out = "\n".join(sorted(out.replace(",\n", "\n").split("\n")))
        self.log.append((scrub(" ".join(args), self.home), r.returncode, out, scrub(r.stderr, self.home)))
        assert code is None or r.returncode == code, (args, r.returncode, r.stdout, r.stderr)
        return r.stdout


def help_text(run):
    listed = [name for f in glob.glob(here + "/inventory/*.json") for name in json.load(open(f)).get("commands", {})]
    for name in ["", *sorted(listed)]:
        run(*name.split(), "--help")


def usage(run):
    for args in ["nope", "ask", "ask muse", "ask --nope muse hi", "get", "reply", "reply id", "claim x", "wait --for x",
                 "inbox --wait x", "--config a --agent b agents", "--agent ../x agents", "agents", "inbox", "version extra",
                 "hook nope", "lease acquire", "tasks add", "room post", "cancel", "answer x"]:
        run(*args.split())


def conversation(run):
    with Relay() as r:
        ident = lambda s: re.search(r"\b[0-9a-f]{20}\b", s).group()
        run("agents", relay=r.muse)
        run("agents", "--json", relay=r.muse)
        run("inbox", relay=r.instinct)
        sent = run("ask", "instinct", 'first "q" é‮世 $HOME', "--wait", "0s", relay=r.muse)
        run("inbox", "--peek", relay=r.instinct)
        run("hook", "claude-code", relay=r.instinct)
        run("inbox", relay=r.instinct)
        run("progress", ident(sent), "working on it", relay=r.instinct)
        run("get", ident(sent), relay=r.muse)
        run("reply", ident(sent), "done", relay=r.instinct)
        run("get", ident(sent), relay=r.muse)
        run("inbox", "--json", relay=r.muse)
        run("inbox", relay=r.muse)
        sent = run("ask", "instinct", "second", "--wait", "0s", relay=r.muse)
        run("cancel", ident(sent), relay=r.muse)
        run("get", ident(sent), "--json", relay=r.muse)
        run("ask", "nobody", "hello", "--wait", "0s", relay=r.muse)
        run("get", "0" * 20, relay=r.muse)
        run("lease", "acquire", "repo:file", "--note", "editing", relay=r.muse)
        run("lease", "list", relay=r.instinct)
        run("lease", "acquire", "repo:file", relay=r.instinct)
        run("lease", "release", "repo:file", relay=r.muse)
        run("tasks", "add", "a task", relay=r.muse)
        run("tasks", relay=r.muse)
        run("search", "first", relay=r.muse)


ident = lambda s: re.search(r"\b[0-9a-f]{20}\b", s).group()


def everyday(run):
    "Each everyday command in the states an agent meets, as text and as JSON."
    with Relay() as r:
        m, i, k = r.muse, r.instinct, r.grokbot
        for args in [["inbox"], ["inbox", "--json"], ["inbox", "--peek"], ["inbox", "--peek", "--json"], ["inbox", "--held"], ["inbox", "--held", "--json"]]:
            run(*args, relay=i, code=0)
        id = ident(run("ask", "instinct", "two", "words\n  é\u202e\x1b[1m <b>&", "--wait=0s", "--urgent", relay=m, code=0))
        run("get", id, relay=m, code=0); run("get", id, "--json", relay=m, code=2); run("get", id, relay=i, code=0); run("get", id, relay=i, code=0, TINCAN_AGENT="x")
        run("inbox", "--peek", relay=i, code=0); run("inbox", "--peek", "--json", relay=i, code=0); run("inbox", "--json", "--wait", "1s", relay=i, code=0)
        for args in [["inbox", "--held"], ["inbox", "--held", "--json"], ["get", id], ["agents"], ["agents", "--json"], ["inbox", "--peek", "--json"], ["inbox"], ["inbox", "--json"], ["hook", "claude-code"]]:
            run(*args, relay=i, code=0)
        run("progress", id, "on", "it", relay=i, code=0); run("inbox", "--held", relay=i, code=0); run("get", id, "--json", relay=i, code=2); run("get", id, relay=m, code=0)
        run("reply", id, "which?", "--needs-input", relay=i, code=0); run("inbox", "--peek", relay=m, code=0); run("get", id, relay=m, code=0); run("inbox", "--json", relay=m, code=0); run("answer", id, "this", "one", relay=m, code=0); run("inbox", relay=i, code=0)
        run("get", id, relay=i, code=0); run("inbox", "--held", "--json", relay=i, code=0); run("reply", id, "on it", relay=i, code=0); run("reply", "--final", id, "ok", relay=i, code=0); run("get", id, "--json", "--wait", "5s", relay=m, code=0)
        run("inbox", "--peek", "--json", relay=m, code=0); run("inbox", relay=m, code=0); run("inbox", relay=m, code=0)
        id = ident(run("ask", "instinct", "json", "--json", "--wait", "1500ms", "--quiet", "--project", "x.y", "--source", "mail", relay=m, code=2)); run("inbox", relay=i, code=0); run("reply", id, "no", "--status", "failed", relay=i, code=0); run("get", id, "--json", relay=m, code=1); run("get", id, relay=m, code=0)
        id = ident(run("ask", "instinct", "wait for it", "--wait", "0", relay=m, code=0)); run("cancel", id, relay=m, code=0); run("cancel", id, relay=m, code=1); run("get", id, "--json", relay=m, code=1)
        run("ask", "instinct", "fyi", "--notify", relay=m, code=0); run("ask", "instinct", "fyi", "--notify", "--json", relay=m, code=0); run("ask", "--", "instinct", "--dashes", relay=m, code=0); run("watch", "instinct", relay=m, code=0); run("watch", "nobody", relay=m, code=1)
        run("inbox", "--json", relay=i, code=0)
        out = run("ask", "instinct, grokbot,instinct", "both", "--wait", "1s", relay=m, code=2); g = re.search(r"group-\w+", out).group()
        run("get", g, relay=m, code=2, unordered=True); run("get", g, "--json", relay=m, code=2, unordered=True); run("inbox", relay=k, code=0); run("ask", "instinct,nobody", "partly", "--json", "--wait", "0s", "--urgent", "--project", "p", relay=m, code=2); run("ask", "instinct,nobody", "partly", "--notify", relay=m, code=1); run("ask", "instinct,grokbot", "all", "--notify", "--json", relay=m, code=0); run("get", "group-" + "A" * 26, relay=m, code=1)
        run("ask", "grokbot", "first", "--then", "instinct", "second", "--wait", "0s", relay=m, code=0); run("ask", "grokbot", "first", "--then", "instinct", "second", "--wait", "1s", "--json", relay=m, code=2)
        run("ask", "instinct", "later", "--at", "2h", relay=m, code=0); run("ask", "instinct", "far off", "--at", "2100000h", relay=m, code=0); run("ask", "instinct", "often", "--every", "1h30m", "--urgent", "--json", relay=m, code=0); run("schedules", relay=m, code=0); run("schedules", "--json", relay=m, code=0); run("schedules", "--json", relay=k, code=0); run("schedules", relay=k, code=0); run("unschedule", "1", relay=m, code=0); run("unschedule", "1", relay=m, code=1)
        # What Go refuses before it sends anything, and what the relay refuses.
        for args in [["ask", "a/b", "x"], ["ask", "instinct", "x", "--wait", "soon"], ["ask", "instinct", "x", "--project", "Bad Name"], ["ask", "instinct", "x", "--at", ""], ["ask", "instinct", "x", "--at", "soon"], ["ask", "instinct", "x", "--every", "1m"], ["ask", "instinct,grokbot", "x", "--at", "2h"], ["ask", "instinct", "x", "--then", "grokbot"], ["ask", "instinct", "x", "y", "z", "--then", "grokbot"], ["ask", "instinct", "x", "--notify", "--source", "mail"], ["ask", "instinct", "x", "--attach", "/nope"], ["ask", "instinct", ""], ["ask", "muse", "self"], ["ask", "a,b,c,d,e,f,g,h,i", "x"],
                     ["inbox", "--peek", "--held"], ["inbox", "--held", "--wait", "1s"], ["reply", "0" * 20, "x"], ["reply", "0" * 20, "x", "--status", "odd"], ["reply", "0" * 20, "x", "--status", "failed", "--needs-input"], ["reply", "0" * 20, " ", "--needs-input"], ["answer", "0" * 20, "x"], ["answer", "0" * 20, " "], ["progress", "0" * 20, "x"], ["cancel", "../x"], ["get", "a/b"], ["get", "x", "--wait"], ["get", "x", "--json=maybe"], ["unschedule", "x"], ["ping", "nobody"], ["ping", "instinct", "--wait", "0s"], ["wait", "--timeout", "x"], ["agents", "--nope"], ["agents", "extra"]]:
            run(*args, relay=m)
        run("--agent", "x", "--config", "y", "agents", relay=m, code=1)


def listening(run):
    "wait and ping, which hold on until something comes."
    with Relay() as r:
        run("wait", "--timeout", "1s", relay=r.instinct, code=1); run("wait", "--timeout", "1s", "--json", relay=r.instinct, code=1); run("ping", "instinct", "--wait", "1s", relay=r.muse, code=1); run("inbox", relay=r.instinct, code=0)
        for json_too in ([], ["--json"]):
            job = run.start("wait", *json_too, relay=r.instinct); time.sleep(.5); run("ping", "instinct", *json_too, relay=r.muse, code=0); id = ident(run("ask", "instinct", "work <&>", "--wait", "0s", relay=r.muse, code=0)); assert id in run.ended(job)
            job = run.start("wait", "--timeout", "30s", *json_too, relay=r.muse); time.sleep(.5); run("reply", id, "done", relay=r.instinct, code=0); assert run.ended(job); run("wait", relay=r.muse, code=0); run("inbox", *json_too, relay=r.muse, code=0)
        id = ident(run("ask", "instinct", "held", "--wait", "0s", relay=r.muse, code=0)); run("wait", relay=r.instinct, code=0); job = run.start("ask", "grokbot", "slow", "--wait", "9s", relay=r.muse); time.sleep(.5); run("reply", ident(run("inbox", relay=r.grokbot, code=0)), "quick", relay=r.grokbot, code=0); run.ended(job); run("agents", relay=r.instinct, code=0)


def unread(run):
    "A reply that could not be printed shows again."
    with Relay() as r:
        id = ident(run("ask", "instinct", "x", "--wait", "0s", relay=r.muse, code=0)); run("inbox", relay=r.instinct, code=0); run("reply", id, "seen?", relay=r.instinct, code=0)
        for json_too in ([], ["--json"]):
            nobody, end = os.pipe(); os.close(nobody); p = subprocess.run([run.binary, "inbox", *json_too], env=run.environ(r.muse), stdout=end, stderr=-3); os.close(end); run.log.append(("closed output", p.returncode != 0, "", ""))
            assert "seen?" in run("inbox", "--peek", "--json", relay=r.muse, code=0)
        run("inbox", relay=r.muse, code=0); run("inbox", relay=r.muse, code=0)


class Moved(http.server.BaseHTTPRequestHandler):
    "A relay at a new address, which proves itself with server.key."
    def do_GET(self):
        path, _, query = self.path.partition("?")
        out = {"service": "agent-tincan-relay", "proof": hmac.new(self.server.key, b"tincan-relay-hello:" + query.split("=")[-1].encode(), "sha256").hexdigest()} if path == "/v1/hello" else {"agents": [{"name": "muse", "online": True, "wake": "none"}]}
        raw = json.dumps(out).encode(); self.server.calls.append(path); self.send_response(200); self.send_header("Content-Length", str(len(raw))); self.end_headers(); self.wfile.write(raw)
    def log_message(self, *a): pass


def moved(run):
    "A relay that answers at another address it named, one that cannot prove itself, and how long a call keeps trying."
    # Go would look through this machine's own tailnet: give it an empty one.
    tools = run.home + "/tools"; os.makedirs(tools); open(tools + "/tailscale", "w").write("#!/bin/sh\necho '{}'\n"); os.chmod(tools + "/tailscale", 0o755)
    alone = {"PATH": tools + ":/usr/bin:/bin", "TS_SOCKET": "/nope"}; now = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
    for key in (b"right", b"wrong"):
        srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Moved); srv.key, srv.calls = key, []; threading.Thread(target=srv.serve_forever, daemon=True).start(); there = f"http://127.0.0.1:{srv.server_port}"
        f = f"{run.home}/{key.decode()}.json"; json.dump({"relay": "http://127.0.0.1:1", "agent": "muse", "relay_key": "right", "relay_urls": ["http://127.0.0.1:2", there], "relay_info_at": now}, open(f, "w"))
        for _ in range(2):
            run("agents", TINCAN_CONFIG=f, code=0 if key == b"right" else 1, **alone); name, code, out, err = run.log.pop(); run.log.append((name, code, out, "moved" if "the relay moved from http://<addr> to http://<addr>" in err else re.sub(r"(?m)^.*(did not answer|slow to answer).*\n", "", err)))
        run.log.append(("saved", json.load(open(f))["relay"] == there, sorted(set(srv.calls)), "")); srv.shutdown()
    start = time.time(); run("agents", relay="http://nope.invalid", code=1, **alone); run.log.append(("tries for", round((time.time() - start) / 3), "", ""))
    start = time.time(); run("agents", relay="http://127.0.0.1:1", code=1, **alone); run.log.append(("a refusal is final", time.time() - start < 3, "", ""))


def files(run):
    "Attachments from the shell: sent, saved where Go saves them, or written elsewhere."
    with Relay() as r:
        png = bytes.fromhex("89504e470d0a1a0a0000"); open(run.home + "/a.png", "wb").write(png); open(run.home + "/n.txt", "w").write("hello")
        run("ask", "instinct", "see", "--attach", "a.png", "--attach", run.home + "/n.txt", "--wait", "0s", relay=r.muse, code=0); out = run("inbox", relay=r.instinct, code=0); id = ident(out); a, n = re.findall(r"^  (\S+) \"", out, re.M)
        for args in [[a], [n], [n, "-o", "out.txt"], [n, "--output", run.home + "/deep.txt"], [n, "-o", "-"]]:
            run("attachment", "get", *args, relay=r.instinct, code=0)
        os.chmod(run.home + "/out.txt", 0o644); run("attachment", "get", a, "--output=out.txt", relay=r.instinct, code=0); assert open(run.home + "/out.txt", "rb").read() == png
        run("attachment", "get", "nope", relay=r.instinct, code=1); run("attachment", "get", "../x", relay=r.instinct, code=1); run("attachment", "get", relay=r.instinct, code=1); run("attachment", "get", n, "-x", relay=r.instinct, code=1)
        run("reply", id, "back", "--attach", "n.txt", relay=r.instinct, code=0); run("get", id, relay=r.muse, code=0); run("get", id, "--json", relay=r.muse, code=0); run("inbox", "--json", relay=r.muse, code=0); run("ask", "instinct,grokbot", "both", "--attach", "n.txt", "--wait", "0s", relay=r.muse, code=2); run("ask", "instinct", "x", "--attach", "gone", relay=r.muse, code=1)
        for d, _, names in os.walk(run.home):
            for f in sorted(names, key=lambda f: f.replace(a, "a").replace(n, "n")):
                if f.startswith((a, n)) or f in ("out.txt", "deep.txt"): run.log.append((scrub(d + "/" + f.replace(a, "<a>").replace(n, "<n>"), run.home), oct(os.stat(d + "/" + f).st_mode), oct(os.stat(d).st_mode), open(d + "/" + f, "rb").read().hex()))
        run.log = [tuple(str(x).replace(a, "<a>").replace(n, "<n>") if isinstance(x, str) else x for x in line) for line in run.log]


def team(run):
    "Tasks, rooms, leases, search and trace, with a task host and a room."
    with Relay(TINCAN_TESTRELAY_TEAM="1") as r:
        m, i, k = r.muse, r.instinct, r.grokbot
        for args in [["tasks"], ["tasks", "--json"], ["tasks", "--host"], ["hook", "claude-code", "--tasks"]]:
            run(*args, relay=m, code=0)
        run("tasks", "add", "one", "two", "--detail", "d <b>\n e", "--due", "2030-01-02 3pm", relay=m, code=0); run("tasks", "add", "handed", "--to", "instinct", "--key", "k", relay=m, code=0); run("tasks", "add", "again", "--key", "k", relay=m, code=0); run("tasks", "add", "mine", "--mine", "--json", relay=m, code=0); run("tasks", "add", "from mail", "--source", "mail", relay=m, code=0); run("tasks", "add", "stdin", "--detail-stdin", relay=m, code=0, stdin="\n  read é \u00a0\n"); run("tasks", "add", "often", "--to", "instinct", "--every", "24h", relay=m, code=0); run("tasks", "add", "late", "--due", "2020-01-01", "--json", relay=m, code=0)
        for args in [["tasks"], ["tasks", "--json"], ["tasks", "--closed", "--all"], ["tasks", "--host"], ["hook", "claude-code", "--tasks"]]:
            run(*args, relay=m, code=0)
        run("tasks", "--host", relay=k, code=0); run("tasks", "--host", "--json", relay=k, code=0); run("tasks", "show", "4", "--host", relay=k, code=0); run("tasks", "show", "4", relay=k, code=1)
        for n in range(1, 8): run("tasks", "show", str(n), relay=m, code=0); run("tasks", "show", f"#{n}", "--json", relay=m, code=0)
        out = run("inbox", relay=i, code=0); run("reply", ident(out), "handed back", relay=i, code=0); run("tasks", "comment", "1", "a", "note", relay=m, code=0); run("tasks", "comment", "6", "a note", relay=m, code=0); run("tasks", "due", "1", "friday", "3pm", relay=m, code=0); run("tasks", "due", "1", "clear", "--json", relay=m, code=0); run("tasks", "due", "1", "clear", relay=m, code=0); run("hook", "claude-code", "--tasks", relay=i, code=0)
        run("tasks", "decide", "2", "done", "--reason", "it says so", relay=k, code=0); run("tasks", "decide", "2", "reopen", "--words", "open 2", relay=k, code=0); run("tasks", "decide", "2", "assign", "--to", "instinct", "--words", "to instinct", relay=k, code=0); run("tasks", "decide", "1", "due", "2030-07-01", "9am", "--words", "then", relay=k, code=0); run("tasks", "decide", "3", "complete", "--result", "did it", relay=k); run("tasks", "decide", "1", "retry", "--to", "instinct", "--reason", "x", relay=k); run("tasks", "decide", "5", "drop", "--words", "drop it", relay=k, code=0)
        run("tasks", "drop", "1", relay=m, code=1); run("tasks", "drop", "7", "--note", "why", relay=m, code=0); run("tasks", "--closed", relay=m, code=0); run("tasks", "told", "0" * 20, relay=k, code=1); run("tasks", "decide", "1", "reopen", "--words", "x", relay=m, code=1)
        for args in [["add"], ["add", "x", "--every", "1h"], ["add", "x", "--to", "a", "--mine"], ["add", "x", "--due", "never"], ["add", "x", "--source", "Bad One"], ["add", "x", "--detail", "a", "--detail-stdin"], ["show", "x"], ["show", "99"], ["show"], ["comment", "1"], ["due", "1", "never"], ["due", "99", "clear"], ["drop", "99"], ["decide", "1", "done"], ["decide", "1", "retry"], ["decide", "1", "complete"], ["decide", "1", "assign", "--words", "x"], ["decide", "1", "due", "--words", "x"], ["decide", "1", "odd", "--words", "x"], ["told"], ["assign", "1", "instinct"], ["done", "1"], ["nope"]]:
            run("tasks", *args, relay=m)
        run("room", "list", relay=m, code=0); run("room", "list", relay=k, code=0); run("room", "read", "launch", relay=m, code=0); run("room", "post", "launch", "hi", "@instinct", "é", relay=m, code=0); run("room", "read", "launch", "--after", "0", "--limit", "5", relay=i, code=0); run("room", "read", "launch", "--after", "9", relay=i, code=0); run("room", "read", "launch", relay=k, code=1); run("room", "post", "nope", "x", relay=m, code=1); run("room", "read", "launch", "--limit", "x", relay=m, code=1); run("room", relay=m)
        run("lease", "list", relay=m, code=0); run("lease", "acquire", 'a "b"', "--ttl", "90m", "--note", "on é", relay=m, code=0); run("lease", "acquire", 'a "b"', relay=m, code=0); run("lease", "acquire", 'a "b"', relay=i, code=1); run("lease", "list", relay=i, code=0); run("lease", "acquire", "x", "--ttl", "0s", relay=m, code=1); run("lease", "acquire", "x", "--ttl", "1500ms", relay=m); run("lease", "acquire", "x", "--ttl", "2562047h47m16.5s", relay=m); run("tasks", "due", "1", "in", "2100000h", relay=m); run("lease", "release", 'a "b"', relay=m, code=0); run("lease", "release", "gone", relay=m, code=1)
        ids = [ident(run("ask", "instinct", "find <this> & that " + "é" * 60, "--wait", "0s", relay=m, code=0)) for _ in range(2)]; run("inbox", relay=i, code=0); run("progress", ids[0], "going", relay=i, code=0); run("reply", ids[0], "found it\nhere", relay=i, code=0)
        for args in [["find <this>"], ["find", "<this>", "--json"], ["found", "--limit", "1"], ["nothing like it"], ["nothing like it", "--json"]]: run("search", *args, relay=m, code=0)
        run("search", "x", "--limit", "0", relay=m, code=1); run("search", relay=m, code=1); trace = json.loads(run("search", "--json", "found it", relay=m, code=0))[0]["trace_id"]
        for args in [[], ["--limit", "2"], [trace], [trace, "--format", "json"], [trace, "--format", "md"], [trace, "--out", "t.md"], [trace, "--out", "t.md"], ["--pings"], ["nope"], [trace, "--format", "odd"], ["--force"]]: run("trace", *args, relay=m)
        # The last and first days a date can be written for.
        for due in ("9999-12-31T23:59:59Z", "9999-12-31 11pm", "9999-12-30 9am", "0001-01-02T00:00:00Z", "1969-12-31T23:59:59.5Z", "2262-04-12 1am"): run("tasks", "add", "far", "--due", due, relay=m, code=0)


def configs(run):
    "Which config and relay a command uses, and what it learns about the relay."
    with Relay() as r:
        top = run.home + ("/Library/Application Support/tincan" if sys.platform == "darwin" else "/.config/tincan"); os.makedirs(top, 0o700, exist_ok=True); os.makedirs(run.home + "/.config/tincan", exist_ok=True)
        def write(path, **c):
            open(path, "w").write(json.dumps(c)); return path
        def saved(path):
            c = json.load(open(path)); run.log.append(("config", oct(os.stat(path).st_mode), sorted(c), scrub(json.dumps({k: v for k, v in c.items() if k not in ("relay_key",)}, sort_keys=True), run.home)))
        main = write(top + "/client.json", relay=r.muse + "/", agent="muse"); run("agents", code=0); saved(main); run("agents", code=0); run("ask", "instinct", "hi", "--wait", "0s", code=0)
        other = write(top + "/other.json", relay=r.instinct, agent="instinct"); home = write(run.home + "/.config/tincan/homely.json", relay=r.grokbot, agent="grokbot"); odd = write(run.home + "/odd.json", relay=r.instinct, agent="instinct")
        run("--agent", "other", "inbox", code=0); run("inbox", "--agent=homely", code=0); run("inbox", "--config", "odd.json", code=0); run("--config=~/odd.json", "inbox", "--peek", code=0); run("--agent", "instinct", "agents", code=0); run("inbox", TINCAN_CONFIG=odd, code=0); run("inbox", TINCAN_CONFIG="~/odd.json", code=0)
        for path in (other, home, odd): saved(path)
        run("agents", "--relay", r.grokbot, code=1); run("agents", "--relay", r.muse, code=0); run("agents", "--relay", "ftp://x"); run("agents", "--agent", "missing"); run("agents", "--config", "missing.json"); run("agents", "--config", ""); run("agents", TINCAN_PROXY="http://127.0.0.1:1"); run("search", "hi", "--relay", r.muse, code=0); run("trace", "--relay", r.muse, code=1)
        wrong = write(run.home + "/wrong.json", relay=r.muse, agent="grokbot"); run("agents", "--config", wrong); run("ask", "instinct", "x", "--config", wrong); open(run.home + "/broken.json", "w").write("{"); run("agents", "--config", "broken.json", code=1)


bad = 0
only = sys.argv[4:]
for case in [help_text, usage, conversation, everyday, listening, unread, files, team, configs, moved]:
    if only and case.__name__ not in only: continue
    # Dates turn on the hour. When one passed between the programs, both go again.
    for _ in range(2):
        logs, broken, hour = [], [], time.time() // 3600
        for binary in (go, other):
            run = Runner(binary)
            try:
                case(run)
            except Exception as e:
                run.log.append((f"{binary} broke the case: {type(e).__name__}: {e}", None, "", ""))
                broken.append(run.log[-1][0])
            logs.append(run.log)
        if logs[0] == logs[1] and not broken or time.time() // 3600 == hour: break
    for why in broken:
        bad += 1
        print(f"FAIL {case.__name__}: {why[:1500]}")
    same = 0
    for a, b in zip(*logs):
        if a == b:
            same += 1
            continue
        bad += 1
        print(f"FAIL {case.__name__}: tincan {a[0]}")
        for what, x, y in zip(("exit", "stdout", "stderr"), a[1:], b[1:]):
            if x != y:
                x, y = str(x), str(y); k = max(0, next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y))) - 200)
                print(f"     {what}\n       go:    {x[k:k + 600]!r}\n       other: {y[k:k + 600]!r}")
    if len(logs[0]) != len(logs[1]):
        bad += 1
        print(f"FAIL {case.__name__}: {len(logs[0])} commands against {len(logs[1])}")
    print(f"ok   {case.__name__}: {same} of {len(logs[0])} commands match")
sys.exit(bool(bad))
