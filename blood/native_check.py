"""Checks what the comparison suites cannot see: that the Blood client does
everyday work without its Go companion, and survives a companion that dies.

Usage: native_check.py BLOOD_TINCAN GO_TINCAN RELAY_TEST_BINARY
"""
import gc, os, re, shutil, subprocess, sys, time, urllib.request

here = os.path.dirname(os.path.abspath(__file__))
blood, gobin, relaybin = map(os.path.abspath, sys.argv[1:4])
sys.argv = ["", gobin, blood, relaybin]
check = os.path.abspath(__file__)
__file__ = here + "/../contract/claude_contract.py"
exec(open(__file__).read().split("bad = 0\n")[0])


def install(companion, does="exit 99"):
    d = tempfile.mkdtemp(); shutil.copy(blood, d + "/tincan")
    if companion is None: open(d + "/tincan-go", "w").write(f'#!/bin/sh\necho "$@" >> {d}/ran\n{does}\n'); os.chmod(d + "/tincan-go", 0o755)
    else: shutil.copy(companion, d + "/tincan-go")
    return d + "/tincan"


rss = lambda pid: int(subprocess.run(["ps", "-o", "rss=", "-p", str(pid)], capture_output=True, text=True).stdout) / 1024
kids = lambda pid: subprocess.run(["pgrep", "-P", str(pid)], capture_output=True, text=True).stdout.split()
def config(**c):
    f = tempfile.mkdtemp() + "/client.json"; json.dump({"agent": "muse", **c}, open(f, "w")); return f
now = dt.datetime.now(dt.timezone.utc).isoformat()


def sections(file):
    """Runs the parts of `file` that start with "#: name" side by side, each in a
    process of its own. ONLY=name runs one of them in this process."""
    head, *parts = open(file).read().split("\n#: "); names = [p.split("\n")[0] for p in parts]; only = os.environ.get("ONLY")
    if only:
        try: exec(compile("\n" * (head + "".join("\n#: " + p for p in parts[:names.index(only)])).count("\n") + "\n#: " + parts[names.index(only)], file, "exec"), globals()); return
        except BaseException:
            # What failed may be how a program ended, or that it did not.
            for p in [p for p in gc.get_objects() if isinstance(p, subprocess.Popen) and "tincan" in str(p.args)]:
                if p.poll() is None: where(p)
                else: print(f"{p.args} ended with {p.returncode}")
            raise
    ran = [(n, subprocess.Popen([sys.executable, "-u", file, blood, gobin, relaybin], env={**os.environ, "ONLY": n}, stdout=-1, stderr=subprocess.STDOUT, text=True)) for n in names]
    said = [(n, p.communicate()[0], p.returncode) for n, p in ran]
    for n, out, code in said: print(out, end="" if code == 0 else f"FAIL {n}\n")
    sys.exit(any(code for _, _, code in said))


if check.endswith("native_check.py"): sections(check); sys.exit()

#: everyday
# Everyday work with a companion that only records that it ran.
exe = install(None)
with Relay() as r:
    handshake(exe, r)
    everyday_part = Host(exe, r.muse); everyday_part.hello(); i = Host(gobin, r.instinct); i.hello(); m = everyday_part
    print(f"     idle {rss(m.p.pid):.1f} MB", end="")
    for n in range(20):
        id = ident(m.text(m.tool("ask", to="instinct", message=f"job {n}", wait_seconds=1))); i.tool("check_inbox"); i.tool("reply", request_id=id, message="done")
        assert "done" in m.text(m.tool("get_reply", request_id=id)); m.tool("check_inbox")
        id = ident(i.text(i.tool("ask", to="muse", message="back", wait_seconds=1))); m.tool("check_inbox"); m.tool("progress", request_id=id, note="on it"); m.tool("reply", request_id=id, message=f"answer {n}")
        m.tool("list_agents")
    t = time.time()
    for _ in range(200): m.tool("list_agents")
    print(f", after 300 calls {rss(m.p.pid):.1f} MB, {(time.time() - t) * 5:.1f} ms per roster call")
    # Six slow waits at once must not hold up a quick call.
    for n in range(6): m.send({"jsonrpc": "2.0", "id": f"slow{n}", "method": "tools/call", "params": {"name": "check_inbox", "arguments": {"wait_seconds": 4}}})
    time.sleep(.5); t = time.time(); m.send({"jsonrpc": "2.0", "id": "quick", "method": "tools/call", "params": {"name": "list_agents", "arguments": {}}})
    assert m.read()["id"] == "quick" and time.time() - t < 1, "a slow wait held up a quick call"
    assert sorted(m.read()["id"] for _ in range(6)) == [f"slow{n}" for n in range(6)]
    assert m.close() == 0 and i.close() == 0
assert not os.path.exists(os.path.dirname(exe) + "/ran"), open(os.path.dirname(exe) + "/ran").read()
print("ok   everyday work never starts Go")

#: tools
# The rest of the tools, in normal use, and calls the relay refuses.
exe = install(None)
with Relay(TINCAN_TESTRELAY_TEAM="1") as r:
    m, i, k = Host(exe, r.muse), Host(gobin, r.instinct), Host(exe, r.grokbot); m.hello(); i.hello(); k.hello(); open(m.home + "/notes.txt", "w").write("hello"); png = bytes.fromhex("89504e470d0a1a0a0000000d49484452"); open(m.home + "/a.png", "wb").write(png); files = [m.home + "/notes.txt", m.home + "/a.png"]
    def use(h, tool, refused=False, **a):
        x = h.tool(tool, **a); assert "result" in x and bool(x["result"].get("isError")) == refused, (tool, a, x); return h.text(x)
    id = ident(use(m, "ask", to="instinct", message="see", attach=files, wait_seconds=1)); i.tool("check_inbox"); i.tool("reply", request_id=id, message="same", attach=files); x = use(m, "check_inbox"); assert "saved to" in x and "shown as an image" in x, x
    for a in re.findall(r"Attachment (\S+) \"", x): use(m, "get_attachment", id=a)
    use(m, "get_attachment", refused=True, id="nope"); id = ident(i.text(i.tool("ask", to="muse", message="file?", wait_seconds=1))); use(m, "check_inbox"); use(m, "reply", request_id=id, message="here", attach=files)
    g = re.search(r"group-\w+", use(m, "ask", to="instinct", also=["grokbot"], message="both", wait_seconds=1)).group(); use(m, "get_reply", request_id=g); use(k, "get_reply", refused=True, request_id=g)
    use(m, "ask", to="instinct", message="first", then={"to": "grokbot", "message": "next"}, wait_seconds=1); use(m, "ask", to="instinct", message="later", at="2h"); use(m, "ask", to="instinct", message="often", every="24h"); use(m, "list_schedules"); use(m, "cancel_schedule", schedule_id=1); use(m, "cancel_schedule", refused=True, schedule_id=1)
    use(m, "list_rooms"); use(m, "room_post", room="launch", message="hi @instinct"); use(m, "room_read", room="launch"); use(k, "room_read", refused=True, room="launch"); use(m, "lease", action="acquire", resource="x"); use(k, "lease", refused=True, action="acquire", resource="x"); use(m, "list_leases"); use(m, "lease", action="release", resource="x")
    use(m, "trace", trace_id=json.loads(use(m, "search", query="first"))[0]["trace_id"]); use(m, "add_task", title="one", due="friday 3pm"); use(m, "add_task", title="two", to="instinct", every="24h"); use(m, "list_tasks"); use(k, "list_tasks", closed=True, include_quiet=True); n = int(re.search(r"#(\d+)", use(m, "add_task", title="three")).group(1))
    use(m, "get_task", task_id=n); use(m, "update_task", task_id=n, action="comment", message="note"); use(m, "update_task", task_id=n, action="due", when="2030-07-01 9am"); use(m, "update_task", task_id=n, action="assign", to="instinct"); use(k, "decide_task", task_id=n, decision="done", owner_words="done"); use(k, "decide_task", task_id=n, decision="reopen", owner_words="open it"); use(m, "update_task", task_id=n, action="drop"); use(k, "tell_task_notices", refused=True, notice_ids=["0" * 20])
    assert m.close() == 0 and i.close() == 0 and k.close() == 0
assert not os.path.exists(os.path.dirname(exe) + "/ran"), open(os.path.dirname(exe) + "/ran").read()
print("ok   the other tools never start Go")

#: shell
# The same work from a shell.
exe = install(None); home = tempfile.mkdtemp(); left = ["agents", "ask", "get", "inbox", "wait", "progress", "reply", "answer", "cancel", "watch", "ping", "schedules", "unschedule", "search", "trace", "attachment get", "hook claude-code", "room post", "room read", "room list", "lease acquire", "lease release", "lease list", "tasks", "tasks add", "tasks show", "tasks comment", "tasks drop", "tasks due", "tasks decide", "tasks told"]
with Relay(TINCAN_TESTRELAY_TEAM="1") as r:
    env = lambda who: {"HOME": home, "PATH": os.environ["PATH"], "TINCAN_RELAY": getattr(r, who)}
    def run(who, *args, code=0, stdin=""):
        for name in (args[0], " ".join(args[:2])):
            if name in left: left.remove(name)
        p = subprocess.run([exe, *args], env=env(who), cwd=home, input=stdin, capture_output=True, text=True, timeout=60); assert p.returncode == code, (args, p); return p.stdout
    open(home + "/n.txt", "w").write("hello"); id = ident(run("muse", "ask", "instinct", "see", "--attach", "n.txt", "--wait", "0s")); out = run("instinct", "inbox"); file = re.search(r"^  (\S+) \"", out, re.M).group(1)
    run("instinct", "attachment", "get", file); run("instinct", "attachment", "get", file, "-o", "copy.txt"); run("instinct", "progress", id, "on it"); run("instinct", "inbox", "--held"); run("instinct", "reply", id, "which?", "--needs-input"); run("muse", "answer", id, "that"); run("instinct", "inbox", "--json"); run("instinct", "reply", id, "done", "--attach", "n.txt")
    run("muse", "inbox", "--peek"); run("muse", "wait"); run("muse", "inbox"); run("muse", "get", id, "--json"); run("muse", "get", id); run("muse", "agents"); run("muse", "agents", "--json"); run("muse", "watch", "instinct"); id = ident(run("muse", "ask", "instinct", "never mind", "--wait", "0s", "--json", code=2)); run("muse", "cancel", id); run("muse", "cancel", id, code=1)
    p = subprocess.Popen([exe, "wait"], env=env("instinct"), stdout=-1, stderr=-3); time.sleep(.5); run("muse", "ping", "instinct"); g = re.search(r"group-\w+", run("muse", "ask", "instinct,grokbot", "both", "--wait", "0s", code=2)).group(); assert p.wait(30) == 0; run("muse", "get", g, code=2); run("instinct", "wait", "--timeout", "1s", code=1)
    run("muse", "ask", "instinct", "a", "--then", "grokbot", "b", "--wait", "0s"); run("muse", "ask", "instinct", "later", "--at", "2h"); run("muse", "ask", "instinct", "fyi", "--notify"); run("muse", "schedules"); run("muse", "unschedule", "1"); run("muse", "ask", "nobody", "x", code=1)
    run("muse", "room", "list"); run("muse", "room", "post", "launch", "hi @instinct"); run("muse", "room", "read", "launch"); run("muse", "lease", "acquire", "x", "--ttl", "1h"); run("muse", "lease", "list"); run("muse", "lease", "release", "x"); trace = json.loads(run("muse", "search", "see", "--json"))[0]["trace_id"]; run("muse", "trace", trace); run("muse", "trace", trace, "--format", "json")
    one, two = (re.search(r"#(\d+)", x).group(1) for x in (run("muse", "tasks", "add", "one", "--due", "friday 3pm", "--detail-stdin", stdin="more"), run("muse", "tasks", "add", "two", "--to", "instinct"))); run("muse", "tasks"); run("grokbot", "tasks", "--host", "--json"); run("muse", "tasks", "show", one); run("muse", "tasks", "comment", one, "note"); run("muse", "tasks", "due", one, "clear"); run("grokbot", "tasks", "decide", two, "done", "--words", "done"); run("muse", "tasks", "drop", one); run("grokbot", "tasks", "told", "0" * 20, code=1); run("muse", "hook", "claude-code", "--tasks"); run("muse", "hook", "claude-code")
    # A saved config, whose relay key and addresses it learns by itself.
    f = home + "/saved.json"; json.dump({"relay": r.muse, "agent": "muse"}, open(f, "w")); run("muse", "agents", "--config", f); r2 = subprocess.run([exe, "agents"], env={"HOME": home, "PATH": os.environ["PATH"], "TINCAN_CONFIG": f}, capture_output=True, text=True); assert r2.returncode == 0 and json.load(open(f)).get("relay_key"), r2
    took = []
    for _ in range(20): t = time.time(); run("muse", "agents"); took.append(time.time() - t)
    gone = [subprocess.run(["/usr/bin/time", "-l" if sys.platform == "darwin" else "-v", b, "agents"], env=env("muse"), capture_output=True, text=True).stderr for b in (exe, gobin)]
    size = [int(re.search(r"(\d+)\s+maximum resident|Maximum resident set size \(kbytes\): (\d+)", x).group(1) or 0) / 2**20 for x in gone]
    go = []
    for _ in range(20): t = time.time(); subprocess.run([gobin, "agents"], env=env("muse"), capture_output=True); go.append(time.time() - t)
    print(f"     tincan agents takes {sorted(took)[10] * 1000:.0f} ms and {size[0]:.1f} MB, Go {sorted(go)[10] * 1000:.0f} ms and {size[1]:.1f} MB")
assert not left, left
assert not os.path.exists(os.path.dirname(exe) + "/ran"), open(os.path.dirname(exe) + "/ran").read()
print("ok   everyday commands never start Go")

#: session
# A Claude Code session as Claude Code opens one: found by server/discover,
# woken, answered and reported, with a companion that only records that it ran.
exe = install(None); meta = {"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": {"name": "claude-code", "version": "2.1"}, "io.modelcontextprotocol/clientCapabilities": {}}
with Relay() as r:
    w = Window(exe, r.muse); i = Host(gobin, r.instinct); i.hello(); w.ask("server/discover", {"_meta": meta}); w.ask("tools/list", {"_meta": meta}); w.ask("subscriptions/listen", {"notifications": {"toolsListChanged": True}, "_meta": meta}); ready(w); time.sleep(1); idle = rss(w.p.pid)
    use = lambda name, **a: w.text(w.ask("tools/call", {"name": name, "arguments": a, "_meta": meta}))
    for n in range(4):
        i.tool("ask", to="muse", message=f"job {n}", wait_seconds=1); assert until(lambda: len(w.turns) == n + 1, 20), (n, w.turns, w.said())
        w.save(status="busy"); use("reply", request_id=ident(use("check_inbox")), message="done"); use("list_agents"); time.sleep(.2); w.save(status="idle")
    after = rss(w.p.pid); assert max(idle, after) < 15, (idle, after); cpu = lambda: subprocess.run(["ps", "-o", "time=", "-p", str(w.p.pid)], capture_output=True, text=True).stdout.strip(); a = cpu(); time.sleep(10)
    print(f"     Claude Code session idle {idle:.1f} MB, after 4 turns {after:.1f} MB, processor time {a} then {cpu()} ten seconds later, {len(kids(w.p.pid))} child processes")
    assert w.close() == 0 and i.close() == 0
assert not os.path.exists(os.path.dirname(exe) + "/ran"), open(os.path.dirname(exe) + "/ran").read()
print("ok   a Claude Code session never starts Go")

#: moved
# A relay that moved: only Go can search for it, and Blood follows the address
# Go saves, for the wake as for calls.
with Relay() as r:
    key = json.load(urllib.request.urlopen(urllib.request.Request(r.muse + "/v1/whoami", headers={"X-Tincan-Agent": "muse"})))["relay_key"]
    f = config(relay="http://127.0.0.1:1", relay_key=key, relay_info_at=now); exe = install(None, f"sleep 1; sed 's#http://127.0.0.1:1\"#{r.muse}\"#' {f} > {f}.new; mv {f}.new {f}")
    w = Window(exe, "", env={"TINCAN_RELAY": None, "TINCAN_CONFIG": f}); i = Host(gobin, r.instinct); i.hello(); w.hello()
    i.tool("ask", to="muse", message="found you?", wait_seconds=1); assert until(lambda: w.turns, 20), w.said()
    assert "found you" in w.text(w.tool("check_inbox")) and w.close() == 0 and open(os.path.dirname(exe) + "/ran").read() == "agents\n"
    # An address the relay named itself needs no search.
    exe = install(None); f = config(relay="http://127.0.0.1:1", relay_key=key, relay_urls=["http://127.0.0.1:2", r.muse], relay_info_at=now); w = Window(exe, "", env={"TINCAN_RELAY": None, "TINCAN_CONFIG": f}); w.hello(); assert "instinct" in w.text(w.tool("list_agents")) and w.close() == 0 and json.load(open(f))["relay"] == r.muse and not os.path.exists(os.path.dirname(exe) + "/ran"), w.said()
    # What is known of the relay is a day old: it is learned again, without Go.
    for known in (dict(relay_key="k", relay_info_at=now), dict(relay_key="k", relay_info_at="2026-01-01T00:00:00Z"), {}):
        exe = install(None); f = config(relay=r.muse, **known); w = Window(exe, "", env={"TINCAN_RELAY": None, "TINCAN_CONFIG": f}); w.hello(); w.tool("list_agents"); time.sleep(1); assert w.close() == 0
        assert not os.path.exists(os.path.dirname(exe) + "/ran"), known; key = json.load(open(f)).get("relay_key"); assert (key == "k") == (known.get("relay_info_at") == now) and key, key
print("ok   a moved relay is followed, and what finds it is kept fresh")

#: helper
# A tool only Go has: one helper, recovery when it dies, none left behind.
exe = install(gobin)
with Relay() as r:
    h = Host(exe, r.instinct); h.hello(); h.tool("onboard"); k = kids(h.p.pid); assert len(k) == 1, k
    h.tool("list_agents"); assert kids(h.p.pid) == k, "an everyday call disturbed the helper"
    os.kill(int(k[0]), 9); time.sleep(.3); assert "result" in h.tool("onboard"), "no recovery"
    # Of a key given twice both take the last.
    twice = lambda id: b'{"jsonrpc":"2.0","id":"%s","method":"tools/call","params":{"name":"ask","arguments":{"to":"grokbot","to":"muse","message":"x","wait_seconds":1}}}\n' % id
    g = Host(gobin, r.instinct); g.hello(); took = []
    for x in (g, h): x.raw(twice(b"twice")); e = x.read(); took.append((e["id"], "muse" in x.text(e), "grokbot" in x.text(e)))
    assert took[0] == took[1] == ("twice", True, False) and g.close() == 0, took
    k = kids(h.p.pid); os.kill(int(k[0]), signal.SIGSTOP); h.raw(b'{"jsonrpc":"2.0","id":"owed","method":"tools/call","params":{"name":"onboard","arguments":{}}}\n'); time.sleep(1)
    os.kill(int(k[0]), 9); e = h.read(); assert e["id"] == "owed" and "stopped" in e["error"]["message"], e
    h.tool("onboard"); k = kids(h.p.pid); assert h.close() == 0; time.sleep(.3)
    assert not any(subprocess.run(["ps", "-o", "comm=", "-p", x], capture_output=True, text=True).stdout.strip().endswith("tincan-go") for x in k), "left a helper behind"
print("ok   the helper starts once, recovers and leaves")

#: unreachable
# No relay: the call goes to Go, which explains.
exe = install(gobin); h = Host(exe, "http://127.0.0.1:1"); h.hello(); x = h.tool("list_agents"); assert x["result"]["isError"] and "refused" in h.text(x), x; h.close()
print("ok   an unreachable relay is Go's to explain")
