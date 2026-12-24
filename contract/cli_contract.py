"""Runs the same commands through two tincan binaries and compares them.

Usage: cli_contract.py GO_BINARY OTHER_BINARY RELAY_TEST_BINARY
Covers the help of every command in inventory.json, usage errors, and one
conversation between two agents, each binary against its own fresh relay.
"""
import atexit, json, os, re, shutil, subprocess, sys, tempfile, time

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
    return re.sub(r"\b(just now|\d+s( ago)?)", "<age>", s)


class Relay:
    def __enter__(self):
        out = tempfile.mktemp()
        self.p = subprocess.Popen([relaybin, "-test.run", "TestServe", "-test.timeout", "0"],
                                  env={**os.environ, "TINCAN_TESTRELAY_OUT": out}, stdout=-3, stderr=-3)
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

    def __call__(self, *args, relay="", stdin=""):
        env = {"HOME": self.home, "PATH": os.environ["PATH"], **({"TINCAN_RELAY": relay} if relay else {})}
        r = subprocess.run([self.binary, *args], env=env, cwd=self.home, input=stdin, capture_output=True, text=True, timeout=60)
        self.log.append((scrub(" ".join(args), self.home), r.returncode, scrub(r.stdout, self.home), scrub(r.stderr, self.home)))
        return r.stdout


def help_text(run):
    for name in ["", *sorted(json.load(open(here + "/inventory.json"))["commands"])]:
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


bad = 0
for case in [help_text, usage, conversation]:
    logs = []
    for binary in (go, other):
        run = Runner(binary)
        try:
            case(run)
        except Exception as e:
            run.log.append((f"{binary} broke the case: {type(e).__name__}: {e}", None, "", ""))
            bad += 1
        logs.append(run.log)
    same = 0
    for a, b in zip(*logs):
        if a == b:
            same += 1
            continue
        bad += 1
        print(f"FAIL {case.__name__}: tincan {a[0]}")
        for what, x, y in zip(("exit", "stdout", "stderr"), a[1:], b[1:]):
            if x != y:
                print(f"     {what}\n       go:    {str(x)[:600]!r}\n       other: {str(y)[:600]!r}")
    if len(logs[0]) != len(logs[1]):
        bad += 1
        print(f"FAIL {case.__name__}: {len(logs[0])} commands against {len(logs[1])}")
    print(f"ok   {case.__name__}: {same} of {len(logs[0])} commands match")
sys.exit(bool(bad))
