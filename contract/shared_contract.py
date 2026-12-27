"""Compares the Blood helpers several areas use with the Go program's packages.

Usage: shared_contract.py GO_TEST GO_TINCAN BLOOD_DRIVER    make shared-contract builds all three

GO_TEST is TestShared in shared_test.go, GO_TINCAN the Go program and
BLOOD_DRIVER is shared_driver/ here. The first and the last answer the same JSON jobs, one a line. No job reaches a service manager, a
relay or the network outside loopback.
"""
import atexit, concurrent.futures, json, os, plistlib, random, re, shutil, subprocess, sys, tempfile

tempfile.tempdir = os.environ["TMPDIR"] = os.path.realpath(tempfile.mkdtemp(prefix="tincan-contract-"))
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

go, tincan, blood = map(os.path.abspath, sys.argv[1:4])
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


def ask(who, jobs):
    "The answers of one of the two programs to jobs."
    args = [go, "-test.run", "^TestShared$"] if who == "go" else [blood]
    p = subprocess.run(args, input="".join(json.dumps(j) + "\n" for j in jobs).encode(), cwd=tempfile.tempdir, env=ENV, capture_output=True, timeout=900)
    assert p.returncode == 0, (who, p.stdout[-2000:], p.stderr[-2000:])
    lines = p.stdout.decode().split("\n")[:-1]
    out = [json.loads(l[7:]) for l in lines if l.startswith("answer ")] if who == "go" else [json.loads(l) for l in lines]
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
    for n, p in enumerate([None, {}, {"gate": {"cx": {"from": ["visitor", "dot"]}, "dot": {"from": []}}, "notify": "instinct", "hold_ttl": "5m"},
                           {"gate": {"muse": {"unless": ["instinct", "muse", "council"]}, "council": {"from": "*"}, "pass": {"unless": []}}}]):
        if p is not None:
            with open(path, "w") as f: json.dump(p, f)
            os.chmod(path, 0o600)
        steps = [s for scenario in ask("go", [{"op": "scenario", "path": path if p is not None else "", "seed": n * 1000 + i} for i in range(60)]) for s in scenario]
        got = ask("blood", [s["given"] for s in steps])
        for s, g in zip(steps, got):
            w = s["want"]
            for x in (w, g):
                if "ask" in x: x["ask"]["body"] = nonce(x["ask"]["body"])
            if s["given"]["do"] in ("charge", "refund", "start"): g.pop("ask", None); w.pop("ask", None)
            check("rules", w == g, f"{json.dumps(s['given'])[:900]}\n  go    {w}\n  blood {g}")
            what = f"{s['given']['do']} " + (re.sub(r":.*", "", w["problem"]) if "problem" in w else "held" if w.get("ask", {}).get("held") else "taken")
            said[what] = said.get(what, 0) + 1
    print("rules:", ", ".join(f"{k} {v}" for k, v in sorted(said.items())))
    for what in ["request would loop", "request chain is too long", "parent request is not", "urgent limit", "too many requests", "ping cannot", "held", "taken"]:
        check("rules", any(k.startswith("prepare " + what) and v >= 5 for k, v in said.items()), f"no scenario reached: {what}")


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
    if sys.platform == "darwin":
        with open(path, "rb") as f: words = plistlib.load(f)["ProgramArguments"]
        return words[words.index("relay") + 1:]
    with open(path) as f: line = next(l for l in f if l.startswith("ExecStart="))
    words = re.findall(r'"((?:[^"\\]|\\.)*)"', line[len("ExecStart="):])[1:]
    return [re.sub(r"\\(.)", r"\1", w).replace("%%", "%").replace("$$", "$") for w in words]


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


for case in sys.argv[4:] or ["policies", "rules", "passes", "flags"]:
    globals()[case]()
print(f"shared: {checks} checks, {failures} failed")
sys.exit(failures > 0)
