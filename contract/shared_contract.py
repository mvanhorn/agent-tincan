"""Compares the Blood helpers several areas use with the Go program's packages.

Usage: shared_contract.py GO_FOLDER BLOOD_DRIVER    make shared-contract builds both

GO_FOLDER holds go.test (TestShared in shared_test.go), services.test
(TestServicesShared in internal/cli) and tincan, the Go program. BLOOD_DRIVER is
shared_driver/ here. The tests and the driver answer the same JSON jobs, one a
line. No job reaches a service manager, a relay or the network outside loopback.
"""
import atexit, base64, concurrent.futures, http.server, json, os, plistlib, random, re, select, shlex, shutil, socket, ssl, stat, subprocess, sys, tempfile, threading, time

tempfile.tempdir = os.environ["TMPDIR"] = os.path.realpath(tempfile.mkdtemp(prefix="tincan-contract-"))
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

go, services, tincan = (os.path.abspath(os.path.join(sys.argv[1], f)) for f in ["go.test", "services.test", "tincan"])
blood = os.path.abspath(sys.argv[2])
HOME = os.path.join(tempfile.tempdir, "home")
os.mkdir(HOME)
ENV = {"HOME": HOME, "PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR": tempfile.tempdir, "TINCAN_SHARED": "1"}
failures = checks = 0


def check(name, ok, detail=""):
    global failures, checks
    checks += 1
    if not ok:
        failures += 1
        if failures <= 40: print(f"FAIL {name}: {str(detail)[:1500]}")


def ask(who, jobs, **env):
    "The answers of one of the programs to jobs."
    args = {"go": [go, "-test.run", "^TestShared$"], "services": [services, "-test.run", "^TestServicesShared$"], "blood": [blood]}[who]
    p = subprocess.run(args, input="".join(json.dumps(j) + "\n" for j in jobs).encode(), cwd=tempfile.tempdir, env={**ENV, **env}, capture_output=True, timeout=900)
    assert p.returncode == 0, (who, p.stdout[-2000:], p.stderr[-2000:])
    lines = p.stdout.decode().split("\n")[:-1]
    out = [json.loads(l[7:]) for l in lines if l.startswith("answer ")] if who != "blood" else [json.loads(l) for l in lines]
    assert len(out) == len(jobs), (who, len(out), len(jobs))
    return out


# Approval policies: written files in every state of repair.

NAMES = ["muse", "instinct", "cx", "council", "dot", "visitor", "grokbot", "a", "0-", "x" * 32]
BAD_NAMES = ["", "Muse", "bad name", "-x", "x" * 33, "mu_se", "é", "É", "*", "\u212a", "muse\n", "\ud800", "@owner"]
TTLS = ["2h", "1ms", "1h30m", "90s", "1.5h", ".5h", "+3m", "1000µs", "1000μs", "2562047h47m16.854775807s", "1000000h", "0.0010000000000000000000001s"]
BAD_TTLS = ["0s", "bad", "-2h", "999us", "2", "1h ", " 1h", "2562047h47m16.854775808s", "9999999999h", "1d", "0", "1hh", "h", ".s", "1.2.3s", "0.0009999s", "99999999999999999999ns"]


def rule(r):
    names = lambda: [r.choice(NAMES) for _ in range(r.choice([0, 1, 1, 2, 4]))]
    return r.choice([lambda: {"from": "*"}, lambda: {"from": names()}, lambda: {"unless": names()}])()


def policy(r):
    p = {}
    if r.random() < .9: p["gate"] = {r.choice(NAMES): rule(r) for _ in range(r.choice([0, 1, 1, 2, 3]))}
    if r.random() < .4: p["notify"] = r.choice(NAMES + [""])
    if r.random() < .4: p["hold_ttl"] = r.choice(TTLS + [""])
    items = list(p.items()); r.shuffle(items)
    return items


JUNK = [None, True, 0, -1.5, "", "x", [], {}, ["muse"], [None], [1], {"from": "*"}, "*", 1e300]


def spoil(r, p):
    "One mistake in a policy, as pairs so that a key can come twice."
    p = json.loads(json.dumps(p))
    gate = next((v for k, v in p if k == "gate" and v), None)
    n = r.randrange(16)
    if n == 0: p.append(["typo", r.choice(JUNK)])
    elif n == 1 and p: p.append([r.choice([str.upper, str.title, str])(p[0][0]), r.choice([p[0][1], *JUNK])])
    elif n == 2 and p: p[r.randrange(len(p))][1] = r.choice(JUNK)
    elif n == 3: p = [q for q in p if q[0] != "hold_ttl"] + [["hold_ttl", r.choice(BAD_TTLS)]]
    elif n == 4: p = [q for q in p if q[0] != "notify"] + [["notify", r.choice(BAD_NAMES)]]
    elif n == 5 and gate: gate[r.choice(BAD_NAMES)] = rule(r)
    elif n == 6 and gate: gate[r.choice(list(gate))] = r.choice(JUNK)
    elif n == 7 and gate: gate[r.choice(list(gate))] = {"from": r.choice(JUNK)}
    elif n == 8 and gate: gate[r.choice(list(gate))] = {"unless": r.choice(JUNK)}
    elif n == 9 and gate: gate[r.choice(list(gate))] = {"from": ["muse"], "unless": r.choice([[], ["cx"]])}
    elif n == 10 and gate: gate[r.choice(list(gate))] = {r.choice(["form", "", "from ", "unles", "un\u017fess", "unle\u017fs", "From", "UNLESS", "fr-om", "unle_ss"]): r.choice(["*", [], ["muse"]])}
    elif n == 11 and gate: gate[r.choice(list(gate))] = {r.choice(["from", "unless"]): ["muse", r.choice(BAD_NAMES)]}
    elif n == 12 and p: p[0][0] = r.choice(["GATE", "Gate", "gates", "hold-ttl", "holdttl", "Hold_TTL", "NOTIFY", "\u212a", "gate\u0000"])
    elif n == 13 and gate: k = r.choice(list(gate)); gate[k.upper()] = rule(r)
    elif n == 14 and gate: gate[r.choice(list(gate))] = {"from": "*", "FROM": []}
    elif n == 15 and gate: gate[r.choice(list(gate))] = {"unless": ["muse"], "unle\u017fs": r.choice([[], "x", ["cx"]])}
    return p


def text(r, p):
    dump = lambda v: json.dumps(v, ensure_ascii=r.random() < .5, separators=r.choice([(",", ":"), (", ", ": "), (" ,\n\t", " :\r\n ")]))
    return ("{" + ",".join(dump(k) + ":" + dump(v) for k, v in p) + "}").encode("utf-8", "surrogatepass")


def damage(r, raw):
    "A file cut short or with bytes changed."
    n = r.randrange(9)
    at = r.randrange(len(raw) + 1)
    if n < 3: return raw[:at]
    if n == 3: return raw[:at] + bytes([r.randrange(256)]) + raw[at:]
    if n == 4: return raw[:at] + raw[at + 1:]
    if n == 5: return raw + r.choice([b"{}", b" x", b"null", b"\n\n", b"}", b",", b"\x00", b"[", b"\"", b"//", b"\xef\xbb\xbf"])
    if n == 6: return r.choice([b"\xef\xbb\xbf", b" \n", b"\x0c", b"[", b"\xff"]) + raw
    if n == 7: return raw.replace(b'"', b"'", 1)
    return raw.replace(b"m", r.choice([b"\\u006d", b"\\u006D", b"\\x6d", b"\\u00", b"\\ud83d", b"\\ud83d\\ude00", b"\xff", b"\xc3"]), 1)


EXAMPLES = [b"", b"null", b"5", b"5x", b"5 x", b"1e999", b'{"gate":1e999}', b'{"gate":{"muse":{"unless":[1e400]}}}', b"[]", b"[1 2]", b"[1,]", b"true", b"tru", b'"x"', b"{}", b" {} ", b"{},", b'{"gate":{}} {}',
            b'{"gate":{}}{"gate":{"muse":{"from":"*"}}}', b'{"gate":{"muse":{"from":"\\u002a"}}}', b'{"gate":{"muse":{"from":"everyone"}}}', b'{"notify":"instinct","notify":"muse"}',
            b'{"gate":{"muse":{"from":"*"}},"gate":{}}', b'{"gate":{"muse":{"from":"*","from":[]}}}', b'{"gate":{"muse":{"from":["bad name"]},"Bad":{"from":"*"},"cx":{}}}',
            b'{"gate":{"\xff":{},"\xfe":{}}}', b'{"gate":{"\\ud800":{},"\\udfff":{}}}', b'{"gate":{},"x":-}', b'{"gate":{},"x":01}', b'{"gate":{},"x":1.}', b'{"gate":{},"x":.1}', b'{"gate":{},"x":1e}', b'{"gate":{},"x":-0}',
            b'{"gate":{"muse":{"from":"*"}},"hold_ttl":"2h","notify":"instinct"}' + b" " * (1 << 20), b" " * ((1 << 20) - 2) + b"{}", b" " * ((1 << 20) - 1) + b"{}",
            b"[" * 9000 + b"]" * 9000, b'{"gate":' + b"[" * 9999 + b"]" * 9999 + b"}", b"[" * 10001 + b"]" * 10001, b"[" * 200000, b'{"a\tb":1}', b'{"gate":{}\x0b}']


def compare(name, jobs, a, b):
    "Go names every message a file with several mistakes can get."
    for j, x, y in zip(jobs, a, b):
        if isinstance(x.get("problem"), list) and y.get("problem") in x["problem"]: x = {**x, "problem": y["problem"]}
        check(name, x == y, f"{j} {j.get('about', '')}\n  go    {x}\n  blood {y}")


def policies():
    r = random.Random(20260118)
    raws = [(raw, 0o600) for raw in EXAMPLES]
    while len(raws) < len(EXAMPLES) + 10_000:
        p, n = policy(r), r.random()
        if n > .45: p = spoil(r, p)
        raw = text(r, p)
        if n > .75: raw = damage(r, raw)
        raws.append((raw, r.choice([0o600] * 30 + [0o400, 0o700, 0o644, 0o640, 0o601])))
    folder = os.path.join(tempfile.tempdir, "policies"); path = os.path.join(folder, "approval.json")
    jobs, files, last = [], [], None
    for i, (raw, mode) in enumerate(raws):
        about = repr(raw[:300]) + oct(mode)
        do = lambda what, **more: jobs.append({"op": "policy", "do": what, "path": path, "about": about, **more})
        def turn(asks):
            for _ in range(asks):
                chain = [r.choice(NAMES) for _ in range(r.randrange(4))]
                do("held", to=r.choice(NAMES), **{"from": r.choice(NAMES)}, chain=chain, contributors=[r.choice(NAMES)] * (r.random() < .2))
            do("gated", to=r.choice(NAMES)); do("notify")
        files.append((f"{folder}/{i}", raw, mode))
        do("swap", **{"from": f"{folder}/{i}"})
        # Now and then the relay keeps running while its file changes.
        if i % 5 or not i: do("load"); do("inspect")
        turn(5)
        if i % 7 == 0: do("set", to=r.choice(["muse", "", "cx", "Bad"])); turn(1)
        if i % 11 == 0: do("swap", **{"from": ""}); turn(2); do("inspect")
        if i % 77 == 0: do("set", to=r.choice(["muse", ""])); turn(1)
    answers = []
    for who in ["go", "blood"]:
        shutil.rmtree(folder, ignore_errors=True); os.mkdir(folder)
        for name, raw, mode in files:
            with open(name, "wb") as f: f.write(raw)
            os.chmod(name, mode)
        answers.append(ask(who, jobs))
    kept = [x for j, x in zip(jobs, answers[0]) if j["do"] == "load"]
    valid = sum(x["problem"] == [""] for x in kept)
    held = sum(x.get("held", False) for x in answers[0])
    print(f"policies: {len(raws)} files, {valid} of {len(kept)} loaded are valid, {held} asks held")
    check("policies", 2000 < valid < len(kept) - 2000 and held > 2000, "the generated policies are all alike")
    compare("policy", jobs, *answers)

    # A file that is no plain file, or cannot be read.
    odd = os.path.join(tempfile.tempdir, "odd"); os.mkdir(odd)
    os.mkdir(f"{odd}/dir"); os.symlink(files[0][0], f"{odd}/link"); os.mkfifo(f"{odd}/fifo"); os.symlink("nowhere", f"{odd}/dangling")
    open(f"{odd}/secret", "w").close(); os.chmod(f"{odd}/secret", 0)
    jobs = [{"op": "policy", "do": d, "path": f"{odd}/{f}"} for f in ["dir", "link", "fifo", "dangling", "secret/x", "none"] + ["secret"] * (os.getuid() != 0) for d in ["load", "inspect"]]
    compare("odd file", jobs, ask("go", jobs), ask("blood", jobs))


# The checks before a request is taken, over what the Go relay's store says.

def nonce(body):
    "A guest's text with its random mark made the same everywhere."
    m = re.search(r"<<<GUEST ([0-9a-f]{16})>>>", body)
    return body.replace(m[1], "MARK") if m and body.count(m[1]) == 4 else body


def rules():
    path = os.path.join(tempfile.tempdir, "rules.json")
    said = {}
    for n, p in enumerate([None, "missing", {}, {"gate": {"cx": {"from": ["visitor", "dot"]}, "dot": {"from": []}}, "notify": "instinct", "hold_ttl": "5m"},
                           {"gate": {"muse": {"unless": ["instinct", "muse", "council"]}, "council": {"from": "*"}, "pass": {"unless": []}}}]):
        if isinstance(p, dict):
            with open(path, "w") as f: json.dump(p, f)
            os.chmod(path, 0o600)
        steps = [s for scenario in ask("go", [{"op": "scenario", "path": path if p is not None else "", "seed": n * 1000 + i} for i in range(60)]) for s in scenario]
        got = ask("blood", [s["given"] for s in steps])
        for s, g in zip(steps, got):
            w = s["want"]
            for x in (w, g):
                if "ask" in x: x["ask"]["body"] = nonce(x["ask"]["body"])
            if s["given"]["do"] in ("charge", "refund", "start", "file"): g.pop("ask", None); w.pop("ask", None)
            check("rules", w == g, f"{json.dumps(s['given'])[:900]}\n  go    {w}\n  blood {g}")
            what = f"{s['given']['do']} " + (re.sub(r":.*", "", w["problem"]) if "problem" in w else "held" if w.get("ask", {}).get("held") else "taken")
            said[what] = said.get(what, 0) + 1
            # While the file cannot be used, an ask is held or refused.
            if s["given"].get("file") in ("cut", "unknown", "open"):
                what = f"unusable: {s['given']['do']} " + (str(w["status"]) if "problem" in w else "held" if w.get("ask", {}).get("held") else "taken")
                said[what] = said.get(what, 0) + 1
    print("rules:", ", ".join(f"{k} {v}" for k, v in sorted(said.items())))
    for what in ["request would loop", "request chain is too long", "parent request is not", "urgent limit", "too many requests", "ping cannot", "held", "taken"]:
        check("rules", any(k.startswith("prepare " + what) and v >= 5 for k, v in said.items()), f"no scenario reached: {what}")
    for what in ["prepare 503", "prepare held", "answer 503", "answer held", "move 503"]: check("rules", said.get(f"unusable: {what}", 0) >= 5, f"no scenario reached with a broken file: {what}")


# What a pass request's text names.

HEX = "0123456789abcdef"
LINKS = ["https://chatgpt.com/c/68aa-b_c", "https://chatgpt.com/g/g-abc_1/c/68aa", "https://claude.ai/chat/0f0f0f0f-1", "https://grok.com/c/ab-1", "https://gemini.google.com/app/0123ABCDEF",
         "https://gemini.google.com/u/1/app/c_0123abcdef", "https://gemini.google.com/gem/my_gem/0123abcdef/", "https://copilot.com/chat/conversation/0123ABCD-0123-0123-0123-0123456789ab",
         "https://copilot.microsoft.com/chat/conversation/01234567-0123-0123-0123-0123456789ab/", "https://www.perplexity.ai/search/some-slug_1", "https://chatgpt.com/dots/0123abcd-12",
         "https://claude.ai/duet/chan_01abcdEFG", "https://claude.ai/messages/chan_01abcdEFG/", "https://claude.ai/duet/chan_01", "https://example.com/c/1", "https://chatgpt.com/", "https://chatgpt.com", "https://chatgpt.com/dots/x"]
SPLICE = ["%", "%20", "%2F", "%63", "%c3%a9", "%zz", "/", "//", "?", "?a=%", "#", "#%", "#%41", "@", "user:p@", "u ser@", ":", ":443", ":x", ":1:2", "[::1]", "[::1%25en0]:8", "[1.2.3.4]", "[", "]", " ", "\t", "\x7f", "\u00a0",
          "é", "\u2028", "ſ", "\u212a", "\\", '"', "<", "|", "^", "{", "+", "=", ";", "..", ".", "-", "_", "c_", "0", "A", "x" * 130, "f" * 70, "\U0001f600", "\ue000", "HTTPS", "http", "latest", "LATEſT"]


def passes():
    r = random.Random(7)
    def link():
        s = r.choice(LINKS)
        for _ in range(r.choice([0, 0, 0, 0, 1, 1, 2])):
            at = r.randrange(len(s) + 1); s = s[:at] + r.choice(SPLICE) + s[at + r.choice([0, 0, 1, 3]):]
        return s.replace("https", r.choice(["https"] * 8 + ["HTTPS", "Https", "http", "ftp"]), 1)
    def named(): return r.choice(["chatgpt", "claude-ai", "grok", "gemini", "copilot", "ChatGPT", "gro\u212a", "perplexity", "codex", "x" * 50, ""]) + r.choice([" ", "  ", "\u3000", "\t", ""]) + r.choice(["abc-1", "a.b_c", "-a", "latest", "Latest", "lateſt", "a" * 128, "a" * 129, "a b", "", "é"])
    def line(): return r.choice([lambda: "", lambda: "  ", lambda: "please", lambda: "x" * 59 + "éé" * r.randrange(3), lambda: "subject: hi", lambda: ":", lambda: "\x00\x1b[1m"])()
    def frm(): return r.choice(["from:", "From :", " FROM: ", "from: "]) + r.choice([link, link, link, named])()
    def to(): return r.choice(["to:", "To: ", " tO :"]) + r.choice(["muse", "claude-web", "Muse_1.x", "-x", "", "two words", "é", "x" * 64, "x" * 65, "\u00a0muse\u00a0"])
    jobs = [{"op": "pass", "text": f"from: {x}\nto: muse"} for x in LINKS] + [{"op": "pass", "text": ""}]
    for _ in range(12_000):
        parts = [frm(), "to: muse" if r.random() < .8 else to()]
        n = r.random()
        if n < .1: parts.append(r.choice([frm, to, line])())
        elif n < .15: parts.pop(r.randrange(2))
        elif n < .3: parts.append(r.choice(["", " "]))
        r.shuffle(parts)
        jobs.append({"op": "pass", "text": r.choice(["\n", "\r\n", "\n\n"]).join(parts)})
    a, b = ask("go", jobs), ask("blood", jobs)
    print(f"passes: {len(jobs)} requests, {sum('id' in x for x in a)} of them clear")
    check("passes", 2000 < sum("id" in x for x in a) < 10_000, "the generated requests are all alike")
    compare("pass", jobs, a, b)


# The relay's flags, read by the Go program's `relay install` in a HOME of its
# own. It writes a service file and starts nothing.

def service_file(home):
    if sys.platform == "darwin": return f"{home}/Library/LaunchAgents/com.agenttincan.relay.plist"
    return f"{home}/.config/systemd/user/tincan-relay.service"


def service_words(path):
    "The arguments of a service file after `tincan relay`."
    if sys.platform != "darwin": return unit_words(path)[1:]
    with open(path, "rb") as f: words = plistlib.load(f)["ProgramArguments"]
    return words[words.index("relay") + 1:]


def go_flags(args):
    home = tempfile.mkdtemp()
    p = subprocess.run([tincan, "relay", "install", *args], env={**ENV, "HOME": home}, cwd="/", capture_output=True, timeout=60)
    if p.returncode: out = {"problem": p.stderr.decode().removeprefix("tincan: ").rstrip("\n")}
    elif not os.path.exists(service_file(home)): out = {"help": True}
    else: out = {"args": [w.replace(home, HOME) for w in service_words(service_file(home))]}
    shutil.rmtree(home)
    return out


WORDS = {
    "string": ["", "x", "a b", "/x/é", "--port", "a=b", "tag:ops", "07:30", "24:00", "7:00", "off", "on", "auto", "UTC", "Local", "Europe/Paris", "europe/none", "../x", "/etc", "https://a.example/x", "http://a.example", "a\nb", "a\rb", '"q" & <x> \\ $HOME %h', "'"],
    "int": ["0", "5", "-1", "+7", "007", "0x1F", "0b11", "0o17", "08", "1_000", "_1", "1_", "1__0", "0_7", "0x_f", "", "x", "1.5", " 1", "9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809", "99999999999999999999999", "0x", "é", "-", "0b2", "0x1g"],
    "": ["=true", "=false", "=1", "=T", "=yes", "=", "", "", ""],
    "duration": ["1m", "0", "0s", "-5m", "1h30m", "90s", "1.5h", "1500ms", "10us", "10µs", "3ns", "2540400h10m10s", "2562047h47m16.854775807s", "-2562047h47m16.854775808s", "9999999h", "", "x", "5", "1d", "1hé", '1"', "1\x01s", ".s", "1h 2m", "1.0000000001s", "99999999999999999999s", "1h-2m", "+1m"],
    "strings": ["a", "a,b", "", '"a,b"', '"a""b",c', 'a"b', '"a', '"a"b', "a b , c", " a", "a,", ",", "\n", "a\nb", '"a\nb"', '"a\nb', '"a\nb"c', "\r\n\na", "a\r\n", "a\rb", "é", '"a"\r', '"\r\n"', "tab\t"],
}


def flags():
    r = random.Random(44)
    [table] = ask("blood", [{"op": "flagtable", "text": "install"}]); [relay] = ask("blood", [{"op": "flagtable", "text": "relay"}])
    for rows, command in [(table, ["relay", "install"]), (relay, ["relay"])]:
        shown = subprocess.run([tincan, *command, "--help"], env=ENV, capture_output=True, text=True, timeout=60).stdout
        want = sorted(" ".join(l.split()) for l in re.findall(r"^ +(?:-h, )?--.*", shown, re.M) if "--help " not in l)
        def row(name, kind, fallback, usage):
            tail = {"string": f' (default "{fallback}")', "strings": "", "": ""}.get(kind, f" (default {fallback})") if fallback else ""
            return " ".join(f"--{name} {kind} {usage}{tail}".split())
        got = sorted(row(*x) for x in rows)
        check("flag table", got == want, "\n".join(sorted(set(got) ^ set(want))))
    kinds = {n: k for n, k, _, _ in table if n not in ("binary", "self-upgrade", "state-dir", "dist", "agent", "config")}
    def one(n, v): return [f"--{n}{v}"] if not kinds[n] else r.choice([[f"--{n}={v}"], [f"--{n}", v]])
    cases = [[]] + [one(n, v) for n, k in kinds.items() for v in WORDS[k] if "\0" not in v]
    cases += [["x"], ["--"], ["--", "x"], ["--nope"], ["--nope=1"], ["---x"], ["--=x"], ["-p"], ["-p", "1"], ["-hx"], ["-é"], ["-'"], ["-h"], ["--help"], ["--help=x"], ["--port"], ["--admin"], ["-"], ["--port", "--"], [""],
              ["--state-dir", "/x/y"], ["--state-dir="], ["--dist=/d"], ["--admin=a", "--admin", "b,c", "--admin=", "--admin-login=d"], ["--task-nudge-after=30m"], ["--task-stall-after=15m"], ["--task-stall-after=15m1s"], ["--agent", "a"], ["--config=/c d.json"], ["--config="], ["--no-auto-rebind", "false"]]
    good = {"string": [], "int": ["5", "0x1F"], "": ["", "=false"], "duration": ["45m", "1.5h", "90s"], "strings": ["a,b", '"c,d"', "e", ""]}
    while len(cases) < 900:
        words = []
        for _ in range(r.randrange(2, 7)):
            n = r.choice(list(kinds)); k = kinds[n]
            words += one(n, r.choice(WORDS[k] if r.random() < .08 or not good[k] and r.random() < .3 else good[k] or ["off"]))
        cases.append(words)
    with concurrent.futures.ThreadPoolExecutor(4) as pool: a = list(pool.map(go_flags, cases))
    jobs = [{"op": "flags", "args": c} for c in cases]
    b = ask("blood", jobs)
    print(f"flags: {len(cases)} command lines, {sum('args' in x for x in a)} of them good")
    check("flags", 200 < sum("args" in x for x in a) < 700, "the command lines are all alike")
    compare("flags", jobs, a, b)


# Service files.

PLIST = """<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>LABEL</string>
  <key>ProgramArguments</key>
  <array>
    <string>__TINCAN_BINARY__</string>
    <string>serve</string>
    <string>__CONFIG__</string>
    __ARGS__
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key>
    <string>__PATH__</string>
  </dict>
  <key>StandardOutPath</key>
  <string>__HOME__/Library/Logs/x.log</string>
</dict>
</plist>
"""
UNIT = """[Service]
ExecStart="__TINCAN_BINARY__" "serve" "__CONFIG__"__ARGS__
Environment="PATH=__PATH__"
Restart=always
"""


def tree(home):
    "Every file and link under home, with what is in it and its mode."
    out = {}
    for folder, dirs, files in os.walk(home):
        for n in dirs + files:
            p = os.path.join(folder, n); s = os.lstat(p)
            out[os.path.relpath(p, home)] = (oct(s.st_mode), os.readlink(p) if os.path.islink(p) else open(p, "rb").read() if n in files else None)
    return out


def unit_words(path):
    "The command of a unit whose words are all quoted, as systemd reads it."
    with open(path) as f: line = next(l for l in f if l.startswith("ExecStart="))
    return [re.sub(r"\\(.)", r"\1", w).replace("%%", "%").replace("$$", "$") for w in re.findall(r'"((?:[^"\\]|\\.)*)"', line[len("ExecStart="):])]


def installs():
    r = random.Random(5)
    tools = os.path.join(tempfile.tempdir, "tools"); os.makedirs(f"{tools}/codex d"); os.makedirs(f"{tools}/claude"); os.makedirs(f"{tools}/plain")
    for p, mode in [("codex d/codex", 0o755), ("claude/claude", 0o755), ("plain/codex", 0o644)]:
        with open(f"{tools}/{p}", "w") as f: f.write("#!/bin/sh\n")
        os.chmod(f"{tools}/{p}", mode)
    os.mkdir(f"{tools}/plain/claude")
    odd = ["", "a", "a b", "it's", 'say "hi"', "back\\slash", "$HOME", "$$", "100%", "%h", "<&>", "é\u2028", "\t", "\x01", "\ufffe", "\U0001f600", "__ARGS__", "__HOME__", "--flag=__PATH__", "]]>", "\\", "`x`", "# no comment"]
    for path in [f"{tools}/plain::rel:{tools}//codex d/:{tools}/claude:/usr/bin:/bin", "/usr/bin:/bin"]:
        jobs = []
        for i in range(250):
            home = os.path.join(tempfile.tempdir, "services", r.choice(["h", "h ome", "h&<%\\$", "h\u00e9"]) + str(i))
            jobs.append({"op": "install", "os": r.choice(["darwin", "linux"]) if i % 50 else "plan9", "home": home, "binary": r.choice(["/opt/tincan", "/opt/a b/tincan", "/opt/$x&'/tincan"] * 3 + ["tincan", '/a"b', "/a%b", "/a\nb", "/a\\b"]),
                "launcher": r.choice(["", "", "/Apps/Agent <Tincan>.app/x"]), "label": "com.example.x", "unit": "x.service", "launchd": PLIST.replace("LABEL", "com.example.x") if i % 9 else r.choice(["no array __HOME__", PLIST + "\n"]), "systemd": UNIT,
                "vars": ["__CONFIG__", r.choice(odd)] + ["__EXTRA__", "x"] * (i % 2), "args": [r.choice(odd) for _ in range(r.randrange(4))], "toolDirs": [r.choice(["/t/one", "/t/two", "rel", "", "/a:b", "/usr/bin", "/q\"q"]) for _ in range(r.randrange(3))],
                "unsupported": "no service here", "mode": r.choice([0, 0, 0o600])})
        # Go writes each service first. Blood then writes over it and must leave the same file.
        a = ask("go", jobs, PATH=path); before = tree(os.path.join(tempfile.tempdir, "services"))
        b = ask("blood", jobs, PATH=path); after = tree(os.path.join(tempfile.tempdir, "services"))
        compare("install", jobs, a, b)
        check("install over Go's", before == after, [k for k in before if before[k] != after.get(k)][:5])
        shutil.rmtree(os.path.join(tempfile.tempdir, "services"))
        os.umask(0o002)
        c = ask("blood", jobs, PATH=path); fresh = tree(os.path.join(tempfile.tempdir, "services"))
        os.umask(0o022)
        compare("install afresh", jobs, a, c)
        for k in sorted(set(before) | set(fresh)): check("install afresh", before.get(k) == fresh.get(k), f"{k}\n  go    {before.get(k)}\n  blood {fresh.get(k)}")
        good = 0
        for j, x in zip(jobs, c):
            if "path" not in x or j["launchd"].startswith("no array") or j["vars"][1] == "__ARGS__": continue
            # Each file must mean what was asked, as the system reads it.
            want = [j["binary"], "serve", j["vars"][1], *j["args"]]
            if j["os"] == "darwin":
                want = [j["launcher"]] * bool(j["launcher"]) + [re.sub("[\x01\ufffe]", "\ufffd", w) for w in want]
                with open(x["path"], "rb") as f: p = plistlib.load(f)
                check("plist", p["ProgramArguments"] == want and p.get("AssociatedBundleIdentifiers", []) == ["com.agenttincan.app"] * bool(j["launcher"]), (want, p))
            else:
                # The caller itself doubles a $ in vars, so only args can hold one.
                want[2] = want[2].replace("$$", "$")
                check("unit", unit_words(x["path"]) == want, (want, unit_words(x["path"])))
            good += 1
        check("install", good > 130, f"only {good} services were written")
        shutil.rmtree(os.path.join(tempfile.tempdir, "services"))
    print(f"installs: {len(jobs) * 2} services")

    # Which program a service names: tincan, never the tincan-go beside it.
    d = os.path.join(tempfile.tempdir, "own")
    for f in ["both/tincan", "both/tincan-go", "alone/tincan-go", "folder/tincan-go", "folder/tincan/x", "linked/tincan-go", "dangling/tincan-go"]:
        os.makedirs(os.path.dirname(f"{d}/{f}"), exist_ok=True); open(f"{d}/{f}", "w").close()
    os.symlink("../both/tincan", f"{d}/linked/tincan"); os.symlink("none", f"{d}/dangling/tincan"); os.symlink("both/tincan-go", f"{d}/tincan"); os.symlink("both/tincan", f"{d}/tincan-go")
    jobs = [{"op": "own program", "path": f"{d}/{f}"} for f in ["both/tincan", "both/tincan-go", "alone/tincan-go", "folder/tincan-go", "linked/tincan-go", "dangling/tincan-go", "tincan", "tincan-go", "none"]]
    a, b = ask("go", jobs), ask("blood", jobs)
    for j, x, y in zip(jobs, a, b): check("own program", x == y, (j, x, y))
    check("own program", b[1] == b[6] == os.path.realpath(d) + "/both/tincan", b)


# `tincan services refresh`, with a stand-in for launchd.

def refreshes():
    if sys.platform != "darwin": print("refreshes: not run, only macOS has launchd and plutil"); return
    r = random.Random(9)
    root = os.path.join(tempfile.tempdir, "refresh"); counts = {}

    def fixture(home):
        agents = f"{home}/Library/LaunchAgents"; os.makedirs(agents); os.makedirs(f"{home}/bin")
        for n in ["tincan", "tincan-go", "other"]:
            with open(f"{home}/bin/{n}", "w") as f: f.write("#!/bin/sh\n")
            os.chmod(f"{home}/bin/{n}", 0o755)
        os.symlink("tincan", f"{home}/bin/linked")
        app = f"{home}/Applications/Agent Tincan.app/Contents/MacOS/agent-tincan"
        def one(label, name=None):
            prog = r.choice([f"{home}/bin/tincan"] * 6 + [f"{home}/bin/linked", f"{home}/bin/other", f"{home}/bin/none", "/bin/echo", ""])
            args = [prog, *r.choice([["history", "serve"], ["relay", "--admin=a & b", "--x=é\"'"], [], ["notes", "serve"], ["web"]])]
            p = {"Label": label, "ProgramArguments": args, "KeepAlive": r.choice([True, {"SuccessfulExit": False}]), "EnvironmentVariables": {"PATH": "/usr/bin", "TINCAN_CONFIG": "/a b/<c>.json"}, "ThrottleInterval": 10}
            n = r.random()
            if n < .2: args.insert(0, r.choice([app, "/old/Agent Tincan.app/Contents/MacOS/agent-tincan", "/x/agent-tincan"]))
            elif n < .3: p["Program"] = args[0]; args[0] = "tincan"
            elif n < .33: p["BundleProgram"] = "x"
            elif n < .36: del p["ProgramArguments"]
            elif n < .38: p["ProgramArguments"] = r.choice(["x", [1], [prog, 2], []])
            elif n < .4: p["StartDate"] = __import__("datetime").datetime(2026, 1, 1)
            elif n < .43: del p["Label"]
            elif n < .46: p["Label"] = "com.agenttincan.elsewhere"
            if r.random() < .25: p["AssociatedBundleIdentifiers"] = r.choice([["com.agenttincan.app"], ["com.example.a"], ["com.agenttincan.app", "com.example.a"], [], "com.agenttincan.app"])
            path = f"{agents}/{name or label}.plist"
            with open(path, "wb") as f:
                if r.random() < .05: f.write(b"<plist>" if r.random() < .5 else plistlib.dumps([1]))
                else: plistlib.dump(p, f, fmt=r.choice([plistlib.FMT_XML, plistlib.FMT_XML, plistlib.FMT_BINARY]), sort_keys=r.random() < .5)
            os.chmod(path, r.choice([0o644, 0o644, 0o600]))
        for l in r.sample(["history", "relay", "web.dots", "notes", "pass", "council"], r.randrange(1, 5)): one("com.agenttincan." + l)
        for l in r.sample(["com.example.relay", "my relay", "net.other"], r.randrange(3)):
            one(l)
            if r.random() < .4: one(l, l + " copy")
            if r.random() < .3: one(l, "." + l)
        if r.random() < .2: one("com.example.moved", "a-name")
        if r.random() < .1: os.symlink(f"{home}/bin/other", f"{agents}/com.agenttincan.link.plist")
        if r.random() < .1: os.symlink("none", f"{agents}/other.plist")
        if r.random() < .1: os.mkdir(f"{agents}/com.agenttincan.dir.plist")
        return app

    for n in range(60):
        homes = {}
        state = r.getstate()
        steps = None
        for who in ["services", "blood"]:
            # Both work at the same path, since plists hold it.
            shutil.rmtree(root, ignore_errors=True); home = os.path.join(root, "u s&r"); os.makedirs(home)
            r.setstate(state); app = fixture(home)
            labels = sorted({os.path.basename(p)[:-6] for p in os.listdir(f"{home}/Library/LaunchAgents")})
            seen = []
            for i in range(4):
                job = {"op": "refresh", "home": home, "program": os.path.realpath(f"{home}/bin/tincan"), "launcher": r.choice([app, app, app.replace("Applications", "Moved"), ""]) if i else r.choice([app] * 4 + [""]), "restart": r.random() < .4,
                       "own": r.choice(labels) if r.random() < .3 else "", "loaded": [l for l in labels if r.random() < .7], "fail": r.choice([0] * 5 + [1, 2, 3, 4, 6, 7, 20])}
                got = ask(who, [job])[0]
                # plutil writes the names of a binary plist in any order.
                kept = {k: (m, plistlib.loads(v)) if isinstance(v, bytes) and v.startswith(b"bplist") else (m, v) for k, (m, v) in tree(home).items()}
                seen.append((job, got, kept))
                if r.random() < .3:
                    # Someone edits a plist between two runs.
                    for p in sorted(os.listdir(f"{home}/Library/LaunchAgents"))[:2]:
                        p = f"{home}/Library/LaunchAgents/{p}"
                        if os.path.isfile(p) and not os.path.islink(p): subprocess.run(["/usr/bin/plutil", "-replace", "ThrottleInterval", "-integer", "30", p], capture_output=True)
            homes[who] = seen
        for (job, a, x), (_, b, y) in zip(homes["services"], homes["blood"]):
            # Blood's words for a plist that is no dictionary, see contract/differences/setup.md.
            a["said"] = a["said"].replace("json: cannot unmarshal array into Go value of type map[string]interface {}", "not a property list of names and values")
            check("refresh", a == b, f"{job}\n  go    {a}\n  blood {b}")
            check("refresh files", x == y, [(k, x.get(k), y.get(k)) for k in sorted(set(x) | set(y)) if x.get(k) != y.get(k)][:2])
            for l in a["said"].split("\n")[:-1]:
                what = re.sub(r"\(.*", "", l.split(": ", 1)[1]).strip(); counts[what] = counts.get(what, 0) + 1
    print("refreshes:", ", ".join(f"{k} {v}" for k, v in sorted(counts.items())))
    for k in ["updated", "updated, restarted", "restored", "restored, restarted", "already current", "already current, restarted", "restart failed", "skipped"]: check("refresh", counts.get(k, 0) >= 5, f"no run said: {k}")


def starts():
    """The Go program's own services, refreshed by Blood, keep their settings and run.
    A script stands in for tincan and one for the app's launcher: what the service
    file says is run as the system would, and the script writes down how."""
    home = os.path.join(tempfile.tempdir, "starts"); bin = f"{home}/bin/tincan"; app = f"{home}/Applications/Agent Tincan.app/Contents/MacOS/agent-tincan"
    for p, does in [(bin, f"printf '%s\\0' \"$@\" >'{home}/ran'; printf '%s' \"$PATH\" >'{home}/path'"), (app, 'exec "$@"')]:
        os.makedirs(os.path.dirname(p)); open(p, "w").write(f"#!/bin/sh\n{does}\n"); os.chmod(p, 0o755)
    def run(argv, env):
        subprocess.run(argv, env=env, check=True, cwd="/", timeout=30)
        with open(f"{home}/ran") as f, open(f"{home}/path") as g: return f.read().split("\0")[:-1], g.read()
    count = 0
    if sys.platform == "darwin":
        [wrote] = ask("go", [{"op": "own services", "os": "darwin", "home": home, "binary": bin}])
        subprocess.run([tincan, "relay", "install", "--binary", bin, "--admin", 'a,"b,c"', "--state-dir", "/s t&/x"], env={**ENV, "HOME": home}, check=True, capture_output=True, timeout=60)
        paths = [w["path"] for w in wrote] + [service_file(home)]
        read = lambda: [plistlib.load(open(p, "rb")) for p in paths]
        plain = read(); first = tree(home); labels = [p["Label"] for p in plain]
        for launcher in [app, ""]:
            [got] = ask("blood", [{"op": "refresh", "home": home, "program": bin, "launcher": launcher, "restart": True, "loaded": labels}])
            check("services refreshed", not got["failed"] and sorted(got["calls"]) == sorted(f"{c} {l}" for l in labels for c in ["bootout", "bootstrap"]), got)
            for old, new in zip(plain, read()):
                wrapped = bool(launcher) and "notes" not in old["Label"]
                check("service keeps its settings", new == {**old, **({"ProgramArguments": [app, *old["ProgramArguments"]], "AssociatedBundleIdentifiers": ["com.agenttincan.app"]} if wrapped else {})}, (old, new))
                ran = run(new["ProgramArguments"], new["EnvironmentVariables"])
                check("service starts", ran == (old["ProgramArguments"][1:], old["EnvironmentVariables"]["PATH"]), (old, ran)); count += 1
        last = {k: v for k, v in tree(home).items() if k in first and k not in ("ran", "path")}
        check("services taken back", last == first, "a plist is not as Go wrote it")
    else:
        # systemd has no launcher, so installing again is the refresh.
        flags = ["--admin=a", '--admin="b,c"', "--hostname=$5 & 100% \\\\ %h", f"--state-dir={home}/s t"]
        subprocess.run([tincan, "relay", "install", "--binary", bin, *flags], env={**ENV, "HOME": home}, check=True, capture_output=True, timeout=60)
        path = service_file(home); first = tree(home)
        with open(path) as f: unit = f.read()
        line = next(l for l in unit.split("\n") if l.startswith("ExecStart="))
        mould = re.sub('"PATH=[^"\n]*"', '"PATH=__PATH__"', unit.replace(line, 'ExecStart="__TINCAN_BINARY__" relay__ARGS__'))
        [got] = ask("blood", [{"op": "install", "home": home, "binary": bin, "unit": os.path.basename(path), "systemd": mould, "args": flags}])
        check("service keeps its settings", got.get("path") == path and tree(home) == first, got)
        env = re.search('"PATH=([^"\n]*)"', unit)[1]
        ran = run([w.replace("%%", "%").replace("$$", "$") for w in shlex.split(line[len("ExecStart="):])], {"PATH": env})
        check("service starts", ran == (["relay", *flags], env), ran); count += 1
    print(f"starts: {count} services started")


# Requests through curl, to an https server of our own on loopback.

class Site(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    seen, closed = [], []

    def log_message(self, *_): pass

    def give(self, body, status=200, **headers):
        self.send_response(status)
        for k, v in headers.items(): self.send_header(k.replace("_", "-"), v)
        self.send_header("Content-Length", str(len(body))); self.end_headers(); self.wfile.write(body)

    def answer(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        Site.seen.append(self.path)
        what = self.path.split("?")[0]
        if "slow" in what: time.sleep(2.5)
        if what.startswith("/redirect"): return self.give(b"moved", 302, Location="/stolen")
        if what == "/slow": return self.give(b"late")
        if what.startswith("/status/"): return self.give(b"no", int(what[8:]), Retry_After="7")
        if what == "/big": return self.give(b"z" * 300_000)
        if what == "/early":
            self.wfile.write(b"HTTP/1.1 103 Early Hints\r\nLink: </x>\r\n\r\n"); return self.give(b"after", X_Real="yes")
        if what.startswith("/broken"):
            self.send_response(200); self.send_header("Content-Length", "100"); self.end_headers(); self.wfile.write(b"half"); self.close_connection = True; return
        if what == "/trailer":
            self.send_response(200); self.send_header("Transfer-Encoding", "chunked"); self.send_header("Trailer", "X-Sum"); self.end_headers()
            self.wfile.write(b"2\r\nok\r\n0\r\nX-Sum: 1\r\n\r\n"); return
        if what == "/stream":
            self.send_response(200); self.send_header("Content-Type", "text/event-stream"); self.end_headers()
            try:
                for i in range(100): self.wfile.write(b"data: %d\n\n" % i); self.wfile.flush(); time.sleep(.35)
            except OSError: Site.closed.append(self.path)
            self.close_connection = True; return
        self.give(json.dumps({"method": self.command, "path": self.path, "headers": [[k, v] for k, v in self.headers.items()], "body": body.hex()}).encode())

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = answer


class Server(http.server.ThreadingHTTPServer):
    daemon_threads = True
    def handle_error(self, *_): pass


def certificates():
    "A certificate authority of our own and a server certificate from it."
    d = os.path.join(tempfile.tempdir, "certs"); os.mkdir(d)
    def openssl(*args): subprocess.run(["openssl", *args], cwd=d, check=True, capture_output=True)
    with open(f"{d}/ca.cnf", "w") as f: f.write("[req]\ndistinguished_name=n\nx509_extensions=v\nprompt=no\n[n]\nCN=Test CA\n[v]\nbasicConstraints=critical,CA:TRUE\nkeyUsage=critical,keyCertSign\nsubjectKeyIdentifier=hash\n")
    with open(f"{d}/site.cnf", "w") as f: f.write("[req]\ndistinguished_name=n\nprompt=no\n[n]\nCN=localhost\n")
    with open(f"{d}/site.ext", "w") as f: f.write("subjectAltName=DNS:localhost,DNS:hooks.example.com,DNS:mac.example.ts.net,IP:127.0.0.1\nextendedKeyUsage=serverAuth\nbasicConstraints=CA:FALSE\n")
    openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", "ca.key", "-out", "ca.pem", "-days", "2", "-config", "ca.cnf")
    openssl("req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", "other.key", "-out", "other.pem", "-days", "2", "-config", "site.cnf")
    openssl("req", "-newkey", "rsa:2048", "-nodes", "-keyout", "site.key", "-out", "site.csr", "-config", "site.cnf")
    openssl("x509", "-req", "-in", "site.csr", "-CA", "ca.pem", "-CAkey", "ca.key", "-set_serial", "7", "-out", "site.pem", "-days", "2", "-sha256", "-extfile", "site.ext")
    return d


def visible():
    """What any user, and more, can see of every process: arguments and environment.
    Without the driver, which has a proxy's password from whoever started it."""
    if sys.platform == "darwin": return "\n".join(l for l in subprocess.run(["/bin/ps", "-axwwE", "-o", "command"], capture_output=True).stdout.decode(errors="replace").split("\n") if not l.startswith(blood))
    out = ""
    for p in os.listdir("/proc"):
        try:
            if os.readlink(f"/proc/{p}/exe") == os.path.realpath(blood): continue
        except OSError: pass
        for f in ["cmdline", "environ"]:
            try:
                with open(f"/proc/{p}/{f}", "rb") as g: out += g.read().decode(errors="replace").replace("\0", " ") + "\n"
            except OSError: pass
    return out


def requests():
    d = certificates(); ca = f"{d}/ca.pem"
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER); context.load_cert_chain(f"{d}/site.pem", f"{d}/site.key")
    site = Server(("127.0.0.1", 0), Site); site.socket = context.wrap_socket(site.socket, server_side=True, do_handshake_on_connect=False)
    port = site.server_address[1]; threading.Thread(target=site.serve_forever, daemon=True).start()
    clear = Server(("127.0.0.1", 0), Site); threading.Thread(target=clear.serve_forever, daemon=True).start()
    tmp = os.path.join(tempfile.tempdir, "t mp\""); os.mkdir(tmp)
    # Startup files that would send everything elsewhere, and a place for keys.
    for f in [".curlrc", ".netrc"]:
        with open(os.path.join(HOME, f), "w") as g: g.write('proxy = "http://127.0.0.1:1"\noutput = "%s/stolen"\nverbose\ntrace-ascii = "%s/trace"\n' % (tmp, tmp))
    base = {"SSL_CERT_FILE": ca, "TMPDIR": tmp, "CURL_HOME": HOME, "XDG_CONFIG_HOME": HOME, "SSLKEYLOGFILE": f"{tmp}/keys", "http_proxy": "http://127.0.0.1:1", "ALL_PROXY": "http://127.0.0.1:1"}
    url = f"https://localhost:{port}"
    def send(where, method="GET", env={}, **more): return ask("blood", [{"op": "request", "url": where if ":" in where else url + where, "method": method, **more}], **{**base, **env})[0]
    def kind(name, want, got, *secrets):
        check(name, got.get("kind") == want, (want, got))
        for s in secrets: check(f"{name}: no secret in the failure", s not in json.dumps(got), got)
    def tidy(name): check(f"{name}: nothing is left behind", os.listdir(tmp) == [], os.listdir(tmp))

    check("curl is there", re.match(r"\d+\.\d+", ask("blood", [{"op": "curl"}])[0].get("version", "")), "no version")

    # The server gets what Go's client would send it.
    odd = 'q"uo\\te\' $HOME %41 é = # @/etc/passwd'
    jobs = [{"op": "request", "ca": ca, "method": m, "url": url + p, "headers": h, "body": b.hex()} for m, p, h, b in [
        ("GET", "", [], b""), ("GET", "/a?b=[1-3]&c={x,y}#frag", [], b""), ("GET", "?only=query", [], b""), ("GET", "/a/../b/./c//d", [], b""), ("GET", "/sp ace/é\"<>?q={|}^\\", [], b""), ("GET", "/%41%2f?%zz", [], b""),
        ("POST", "/hook", ["Authorization", "Bearer " + odd, "X-Empty", "", "content-type", "application/json"], b'{"a":"\x00\xff@\\"}\r\n'), ("POST", "/none", [], b""), ("PUT", "/put", ["Content-Type", "text/plain"], b"@/etc/passwd"),
        ("PATCH", "/p", [], b"x"), ("DELETE", "/d", ["Mcp-Session", "s"], b""), ("POST", "/large", ["Expect", ""], bytes(range(256)) * 12_000)]]
    def heard(a):
        got = json.loads(bytes.fromhex(a["body"])) if "body" in a else a
        # Each client has headers of its own.
        if "headers" in got: got["headers"] = sorted([k.lower(), v] for k, v in got["headers"] if k.lower() not in ("user-agent", "accept", "accept-encoding", "expect"))
        return got
    for j, x, y in zip(jobs, ask("go", jobs), ask("blood", jobs, **base)):
        x, y = heard(x), heard(y)
        check("request", x == y, f"{str(j)[:300]}\n  go    {str(x)[:600]}\n  blood {str(y)[:600]}")
    tidy("requests")

    # A proxy that leads hooks.example.com to our server and refuses the rest.
    asked, keys = [], []
    class Proxy(http.server.BaseHTTPRequestHandler):
        def log_message(self, *_): pass
        def do_CONNECT(self):
            asked.append(self.path); keys.append(self.headers.get("Proxy-Authorization"))
            if self.path != "hooks.example.com:443": return self.send_error(403)
            self.send_response(200); self.end_headers(); self.close_connection = True
            with socket.create_connection(("127.0.0.1", port)) as c:
                while True:
                    for a, b in ((self.connection, c), (c, self.connection)):
                        if not select.select([a], [], [], .01)[0]: continue
                        data = a.recv(65536)
                        if not data: return
                        b.sendall(data)
    proxy = Server(("127.0.0.1", 0), Proxy); threading.Thread(target=proxy.serve_forever, daemon=True).start()
    at_proxy = f"127.0.0.1:{proxy.server_address[1]}"; through = {"HTTPS_PROXY": f"http://{at_proxy}"}

    # Nobody sees a secret while a request runs, or afterwards. A Mac shows no
    # environment of its own programs, so a script notes what curl is given.
    noting = os.path.join(tempfile.tempdir, "noting"); os.mkdir(noting); given = os.path.join(noting, "given")
    with open(f"{noting}/curl", "w") as f: f.write(f"#!/bin/sh\n{{ echo \"$@\"; env; }} >>'{given}'\nPATH=/usr/bin:/bin exec curl \"$@\"\n")
    os.chmod(f"{noting}/curl", 0o755)
    secret = "s3cr3t-" + os.urandom(8).hex()
    closely = {"HTTPS_PROXY": f"http://{secret}-user:{secret}%22%5c@{at_proxy}"}
    far = "https://hooks.example.com/slow"
    for path, want, more in [("/slow", 200, {}), ("/slow", "Timeout", {"timeout": 1800}), ("/redirect-slow", 302, {}), ("/broken-slow", "Other", {}), (far, 200, {"env": closely}), (far, "Timeout", {"env": closely, "timeout": 1800})]:
        more["env"] = {**more.get("env", {}), "PATH": f"{noting}:/usr/bin:/bin"}
        pool = concurrent.futures.ThreadPoolExecutor(1)
        t = pool.submit(send, f"{path}?key={secret}-url", "POST", headers=["Authorization", f"Bearer {secret}-header", "X-Q", f'"\\{secret}'], body=f"{secret}-body".encode().hex(), **more)
        seen, ran, bad = "", 0, []
        while not t.done():
            now = visible(); seen += now; ran += "--config -" in now
            for folder, dirs, files in os.walk(tmp):
                if folder != tmp and stat.S_IMODE(os.lstat(folder).st_mode) != 0o700: bad.append(folder)
                for f in files:
                    try: mode = stat.S_IMODE(os.lstat(f"{folder}/{f}").st_mode)
                    except FileNotFoundError: continue
                    if mode != 0o600: bad.append((f, mode))
            time.sleep(.1)
        got = t.result()
        with open(given) as f: seen += f.read()
        check("a slow request ends as it should", (got.get("status") or got.get("kind")) == want, (path, want, got))
        check("curl was looked at while it ran", ran > 0, ran)
        check("no secret in arguments or environment", secret not in seen, [l[:300] for l in seen.split("\n") if secret in l][:3])
        check("only the user can read the body's file", not bad, bad)
        check("no secret in the outcome", secret not in json.dumps(got), got)
        tidy("a slow request")
    kind("the proxy refuses", "Other", send("https://api.example.com/", env=closely), secret)
    check("the proxy gets its user and password", asked == ["hooks.example.com:443"] * 2 + ["api.example.com:443"] and set(keys) == {"Basic " + base64.b64encode(f'{secret}-user:{secret}"\\'.encode()).decode()}, (asked, keys))

    # Redirects are answers and are not followed.
    got = send(f"/redirect?{secret}", "POST", headers=["Authorization", secret], body="00")
    check("redirect", got.get("status") == 302 and bytes.fromhex(got["body"]) == b"moved" and ["Location", "/stolen"] in got["headers"] and "/stolen" not in Site.seen, got)

    # A value cannot become another option for curl.
    for h in [["X", 'a\nurl = "https://127.0.0.1/"'], ["X", "a\rb"], ["X", "a\0b"], ["X\nurl", "a"], ["@/etc/passwd", ""], ["", "x"], ["X:", "x"], ["X Y", "z"]]: kind("header", "BadRequest", send("/", headers=h))
    for u in [f"{url}/\nproxy = x", f"{url}/\0", f"{url}/\x7f", "file:///etc/passwd", f"http://127.0.0.1:{clear.server_address[1]}/", f"ftp://localhost:{port}/", f"https://u:{secret}@localhost:{port}/", "https://", "https:///x", f"https://local\nhost:{port}/", "https://[::1/", "https://[x]/", "https://a%62c/", "https://é.example/", "https://localhost:0/", "https://localhost:99999/", "https://localhost:+1/", "https://a:b:c/", "", "localhost"]:
        kind("url", "BadRequest", ask("blood", [{"op": "request", "url": u, "method": "GET"}], **base)[0], secret)
    for m in ["", "get", "HEAD", "GET\nx", "CONNECT"]: kind("method", "BadRequest", send("/", m))

    # Failures say what kind they are and name only the host.
    s = f"?{secret}"
    with socket.socket() as dead: dead.bind(("127.0.0.1", 0)); closed = dead.getsockname()[1]
    kind("refused", "Refused", send(f"https://localhost:{closed}/{s}"), secret)
    kind("timeout", "Timeout", send("/slow" + s, timeout=700), secret)
    kind("name", "NotFound", send(f"https://nowhere.invalid/{s}"), secret)
    kind("unknown authority", "Tls", send("/" + s, env={"SSL_CERT_FILE": f"{d}/other.pem"}), secret)
    kind("not https", "Tls", send(f"https://localhost:{clear.server_address[1]}/{s}"), secret)
    kind("cut short", "Other", send("/broken" + s), secret)
    kind("no curl", "NoCurl", send("/" + s, "POST", body="00", env={"PATH": "/nowhere"}), secret)
    kind("no curl", "NoCurl", ask("blood", [{"op": "curl"}], PATH="/nowhere")[0])
    kind("no folder for the body", "Other", send("/" + s, "POST", body="00", env={"TMPDIR": "/nowhere"}), secret)
    tidy("failures")

    # Answers.
    got = send("/status/429"); check("status", got.get("status") == 429 and ["Retry-After", "7"] in got["headers"], got)
    got = send("/early"); check("early hints", got.get("status") == 200 and ["X-Real", "yes"] in got["headers"] and bytes.fromhex(got["body"]) == b"after", got)
    got = send("/trailer"); check("trailer", bytes.fromhex(got.get("body", "")) == b"ok", got)
    for limit, size, cut in [(1000, 1000, True), (300_000, 300_000, False), (299_999, 299_999, True), (0, 0, True)]:
        got = send("/big", limit=limit); check("limit", len(got.get("body", "")) == 2 * size and got.get("cut") == cut, (limit, got.get("cut"), len(got.get("body", ""))))
    got = ask("blood", [{"op": "request", "url": url + "/stream", "method": "POST", "body": "00", "do": "stream", "timeout": 0}], **base)[0]
    check("stream", got.get("pieces") == [f"data: {i}\n\n" for i in range(3)] and got["quiet"] >= 3 and not got["ended"], got)
    time.sleep(1); check("a closed stream ends", Site.closed == ["/stream"], Site.closed)
    got = ask("blood", [{"op": "request", "url": url + "/status/200", "method": "GET", "do": "stream"}], **base)[0]
    check("stream", got.get("ended") and got["pieces"] == ["no"], got)
    tidy("answers")

    # Where a proxy counts.
    del asked[:], keys[:]
    got = send("https://api.example.com/" + s, env=through); check("proxy", asked == ["api.example.com:443"] and keys == [None] and "kind" in got and secret not in json.dumps(got), (asked, got))
    got = send("/", env=through); check("no proxy for this machine", got.get("status") == 200 and len(asked) == 1, (asked, got))

    # Which proxy a request takes, by the variables, as Go's client decides it.
    r = random.Random(5); pick = lambda *of: r.choice(of)
    hosts = ["example.com", "api.example.com", "a.b.example.com", "badexample.com", "example.com.", "example.org", "10.1.2.3", "10.9.0.1", "192.168.0.7", "127.0.0.1", "127.9.9.9", "[::1]", "[2001:db8::5]", "[::ffff:10.1.2.3]", "[::ffff:127.0.0.1]", "localhost", "localhost.", "a.localhost", "8.8.8.8", "x_y"]
    jobs = [{"op": "proxy", "url": f"https://{h}{p}/x"} for h in hosts for p in ("", ":443", ":8443")]
    def address(): return pick("http://", "http://", "https://", "socks5://", "socks5h://", "HTTP://", "ftp://", "", "", "//", "http:", "http:/", ":", "h t://", "1http://") + pick("", "", "", "user:pass@", "user@", "u:p:q@", "a@b:c@", "u%40x:%22%3a@", "u%zz@", "é:x@", ":@", "@", "<:>@") + pick("proxy.example", "proxy.example", "10.0.0.1", "[::1]", "[fe80::1%25en0]", "[::1", "LOCALHOST", "", "a b", "é.example", "x%41", "p_q", "a:b") + pick("", ":3128", ":3128", ":", ":0", ":99999", ":x", ":080") + pick("", "", "/", "/%zz", "/p?q#f", "?%", "#%", "\t")
    def entry(): return pick("", " ", "\u00a0") + pick(*hosts, "*", ".example.com", "*.example.com", "*.", ".", "EXAMPLE.com", "com", "ample.com", "10.0.0.0/8", "10.1.0.0/016", "10.0.0.0/33", "10.0.0.0/", "010.0.0.0/8", "::/0", "0.0.0.0/0", "2001:db8::/32", "::ffff:10.0.0.0/104", "::ffff:10.0.0.0/90", "::1", "2001:db8::5", "[2001:db8::5]", "::ffff:10.1.2.3", "a/b", "[", "[x]:1", "a:b:c", "") + pick("", "", "", ":443", ":8443", ":", ":x") + pick("", " ")
    def variables(i):
        out = {pick("HTTPS_PROXY", "HTTPS_PROXY", "https_proxy"): address() if i % 2 else "http://proxy.example:3128"}
        if i % 4: out[pick("NO_PROXY", "NO_PROXY", "no_proxy")] = ",".join(entry() for _ in range(r.randrange(4)))
        if not i % 9: out["https_proxy"], out["no_proxy"] = "http://other.example", "example.org"
        return out
    with concurrent.futures.ThreadPoolExecutor(8) as pool:
        said = [(v, pool.submit(ask, "go", jobs, **v), pool.submit(ask, "blood", jobs, **v)) for v in [{}, *map(variables, range(1500))]]
        for v, a, b in said: compare_plain(f"proxy {v}", jobs, a.result(), b.result())
    ways = [x if isinstance(x, str) else x["scheme"] for _, a, _ in said for x in a.result()]; ways = {w: ways.count(w) for w in set(ways)}
    check("proxies", len(ways) == 5 and min(ways.values()) > 200, ways)

    # Public callbacks and tailnet webhooks, with a name server of our own. A
    # script stands in for curl: it notes what it was told and leads the checked
    # addresses to our server, one to a port of it that refuses, and one to an
    # address where nobody answers.
    v4, v6, refuses, silent = "93.184.215.14", "2606:2800:21f:cb07:6820:80da:af6b:8b2c", "2606:2800::7", "93.184.215.15"
    stand = os.path.join(tempfile.tempdir, "stand"); os.mkdir(stand); told = os.path.join(stand, "told")
    with open(f"{stand}/curl", "w") as f: f.write(f"""#!{sys.executable} -I
import re, subprocess, sys
text = sys.stdin.read(); open({told!r}, "a").write(" ".join(sys.argv[1:]) + "\\n" + text)
def lead(m):
    to = [{{"{silent}": "127.0.0.2", "[{refuses}]": "[::1]"}}.get(a, "127.0.0.1") for a in m[2].split(",")]
    return f'resolve = "{{m[1]}}:{port}:{{",".join(to)}}"'
text = re.sub(r'^resolve = "([^:"]+):\\d+:(.*)"$', lead, text, flags=re.M)
text = re.sub(r'^(connect-to = "::[^:"]+):\\d+"$', r'\\1:{port}"', text, flags=re.M)
sys.exit(subprocess.run(["curl", *sys.argv[1:]], input=text.encode(), env={{**__import__("os").environ, "PATH": "/usr/bin:/bin"}}).returncode)
""")
    os.chmod(f"{stand}/curl", 0o755)
    # On a Mac nobody has 127.0.0.2. Elsewhere it is a server whose queue is full.
    full = [socket.socket() for _ in range(9)]
    try: full[0].bind(("127.0.0.2", port))
    except OSError: pass
    else:
        full[0].listen(0)
        for c in full[1:]: c.setblocking(False); c.connect_ex(("127.0.0.2", port))
    def led(where, route, addresses, name="hooks.example.com", **more):
        for f in [told, told + ".now"]:
            if os.path.exists(f): os.unlink(f)
        got = send(where, "POST", route=route, dns={name: addresses, "other.example": ["93.184.215.14"]}, body="00", env={**through, "PATH": f"{stand}:/usr/bin:/bin"}, **more)
        if not os.path.exists(told): return got, []
        # A name that is in no name server, and the checked addresses for it.
        name, at = re.findall(r'^connect-to = "::(\S+\.invalid):(\d+)"$', open(told).read(), re.M)[0]
        return got, re.findall(rf'^resolve = "{name}:({at}:.*)"$', open(told).read(), re.M)
    for addresses, pins in [([v4], [f"443:{v4}"]), ([v6, v4], [f"443:[{v6}],{v4}"]), ([f"::ffff:{v4}"], [f"443:{v4}"])]:
        got, to = led("https://hooks.example.com/x", "public", addresses); check("public", got.get("status") == 200 and to == pins, (got, to))
    got, to = led("https://Hooks.Example.com.:8443/x", "public", [v4]); check("public port", to == [f"8443:{v4}"], (got, to))
    got, to = led("https://hooks.example.com/x", "public", [refuses]); check("refused", got.get("kind") == "Refused", (got, to))
    got, to = led("https://hooks.example.com/x", "public", [refuses, v4]); check("the next address after a refusal", got.get("status") == 200, (got, to))
    got, to = led("https://hooks.example.com/x", "public", [silent], timeout=1500); check("silence", got.get("kind") == "Timeout", (got, to))
    got, to = led("https://hooks.example.com/x", "public", [silent, v4], timeout=5000); check("the next address after silence", got.get("status") == 200, (got, to))
    check("public goes by no proxy", len(asked) == 1, asked)
    for bad in [[v4, "10.0.0.1"], ["127.0.0.1", v4], ["100.100.1.1"], ["fd7a:115c:a1e0::5"], [v6, "::1"], ["::ffff:192.168.1.1"], ["169.254.169.254"], ["64:ff9b::a00:1"]]:
        got, to = led("https://hooks.example.com/x" + s, "public", bad); kind("mixed answers", "Blocked", got, secret); check("mixed answers: curl is not run", to == [] and not os.path.exists(told), to)
    for u in ["https://127.0.0.1/", "https://[::1]/", "https://localhost/", "https://a.localhost./", "https://[::ffff:10.0.0.1]/", "https://169.254.169.254/latest"]:
        got, to = led(u, "public", [v4]); kind("public", "Blocked", got); check("public: curl is not run", not os.path.exists(told), to)
    got, to = led("https://hooks.example.com/x", "public", []); kind("no address", "NotFound", got)
    got, to = led("http://hooks.example.com/x", "public", [v4]); kind("public http", "BadRequest", got)
    tail = "mac.example.ts.net"
    for u, a, pin in [(f"https://{tail}/x", ["100.101.1.2"], "443:100.101.1.2"), (f"https://{tail}./x", ["fd7a:115c:a1e0::5"], "443:[fd7a:115c:a1e0::5]")]:
        got, to = led(u, "tailnet", a, tail); check("tailnet", got.get("status") == 200 and to == [pin], (got, to))
    got, to = led(f"http://100.101.1.2:8644/x", "tailnet", [], tail); check("tailnet by http", to == ["8644:100.101.1.2"] and 'proto = "=http,https"' in open(told).read(), (got, to))
    for u, a in [(f"https://{tail}/", ["100.101.1.2", v4]), (f"https://{tail}/", ["127.0.0.1"]), ("https://hooks.example.com/", ["100.101.1.2"]), ("http://127.0.0.1/", []), (f"https://{v4}/", []), ("https://evilts.net/", ["100.101.1.2"])]:
        got, to = led(u, "tailnet", a, u.split("/")[2] or tail); kind("not the tailnet", "Blocked", got); check("not the tailnet: curl is not run", not os.path.exists(told), to)
    # The name in the certificate counts, not the address.
    got, to = led("https://hooks.example.net/x", "public", [v4], "hooks.example.net"); kind("wrong name", "Tls", got)
    with open(f"{stand}/curl", "w") as f: f.write("#!/bin/sh\necho 'curl 7.29.0 (x) libcurl/7.29.0'\necho 'Protocols: http https'\n")
    kind("old curl", "NoCurl", ask("blood", [{"op": "curl"}], PATH=f"{stand}:/usr/bin:/bin")[0])
    tidy("routes")

    # Which addresses and callback URLs are public, as Go decides it.
    r = random.Random(3)
    ips = ["1.1.1.1", "0.0.0.0", "::", "::1", "::ffff:8.8.8.8", "::8.8.8.8", "fe80::1", "febf::1", "fec0::1", "ff02::1", "2002:a00:1::", "2001:db8:1::", "2001:db9::", "192.0.1.0", "192.0.0.255", "172.15.0.1", "172.31.255.255", "172.32.0.1", "198.17.255.255", "198.19.255.255", "100.63.255.255", "100.127.255.255", "100.128.0.0", "223.255.255.255", "239.0.0.1", "240.0.0.0"]
    ips += [".".join(str(r.choice([0, 1, 10, 100, 127, 169, 172, 192, 198, 203, 224, r.randrange(256)]) if i < 2 else r.choice([0, 2, 100, 113, 254, r.randrange(256)])) for i in range(4)) for _ in range(3000)]
    ips += [":".join(f"{r.choice([0, 0x64, 0xff9b, 0x100, 0x2001, 0xdb8, 0xfc00, 0xfd7a, 0xfe80, 0xfec0, 0xff00, 1, r.randrange(65536)]) if i < 3 else r.choice([0, 0, 1, 0xffff]):x}" for i in range(8)) for _ in range(3000)]
    jobs = [{"op": "public", "text": i} for i in ips]; a = ask("go", jobs)
    check("public address", 1000 < sum(x is True for x in a) < 5500, sum(x is True for x in a)); compare_plain("public address", jobs, a, ask("blood", jobs))
    parts = ["https", "HTTPS", "http", ""], ["://", ":/", ":"], ["", "", "", "u@", "u:p@"], ["hooks.example.com", "Localhost", "a.localhost.", "localhost.", "127.0.0.1", "8.8.8.8", "8.8.8.8.", "10.1.1.1.", "[::1]", "[2606:4700::1]", "[::ffff:10.0.0.1]", "[fe80::1", "", ".", "x_y", "a b"], ["", "", ":443", ":", ":x"], ["", "/", "/a?b#c", "?x", "/%zz", "/%aé", "/%é", "/%4", "/é", "/\n", "/" + "a" * 2000]
    jobs = [{"op": "callback", "url": "".join(r.choice(p[:1] * 6 + p) for p in parts)} for _ in range(3000)]; a = ask("go", jobs)
    check("callback", min(a.count(x) for x in ["", "blocked", "invalid"]) > 200, {x: a.count(x) for x in set(a)}); compare_plain("callback", jobs, a, ask("blood", jobs))
    site.shutdown(); clear.shutdown(); proxy.shutdown()
    print(f"requests: {len(Site.seen)} reached the server")


def compare_plain(name, jobs, a, b):
    for j, x, y in zip(jobs, a, b): check(name, x == y, f"{j}\n  go    {x!r}\n  blood {y!r}")


for case in sys.argv[3:] or ["policies", "rules", "passes", "flags", "installs", "refreshes", "starts", "requests"]:
    globals()[case]()
print(f"shared: {checks} checks, {failures} failed")
sys.exit(failures > 0)
