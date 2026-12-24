"""Runs the same hook cases against two tincan binaries and compares them.

Usage: hook_contract.py GO_BINARY OTHER_BINARY
The relay is a fake on loopback that records what each binary sent.
"""
import atexit, datetime as dt, http.server, json, os, shutil, subprocess, sys, tempfile, threading

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

go, other = map(os.path.abspath, sys.argv[1:3])
now = dt.datetime.now(dt.timezone.utc)
ago = lambda **k: (now - dt.timedelta(seconds=20, **k)).isoformat().replace("+00:00", "Z")
req = lambda id, kind="ask", **k: {"id": id, "from": "muse", "kind": kind, "created_at": ago(**k)}
reply = {"request": {"id": "r"}, "status": "answered"}
W = lambda total, queued, **k: (200, json.dumps({"waiting": total, "queued": queued, **k}))
CASES = {
    "nothing waiting": W(0, 0),
    "one request": W(1, 1, pending=[req("a", minutes=12)]),
    "two requests, oldest wins": W(2, 2, pending=[req("a", minutes=5), req("b", hours=3)]),
    "59 minutes": W(1, 1, pending=[req("a", minutes=59)]),
    "47 hours": W(1, 1, pending=[req("a", hours=47)]),
    "days": W(1, 1, pending=[req("a", days=3)]),
    "only a ping": W(1, 1, pings=1, pending=[req("p", "ping", days=1)]),
    "ping and a request": W(2, 2, pings=1, pending=[req("p", "ping", days=1), req("a", minutes=2)]),
    "one reply": W(1, 0, replies=[reply]),
    "more replies than listed": W(7, 1, replies=[reply] * 3, pending=[req("a")]),
    "more listed than counted": W(0, 0, replies=[reply] * 2),
    "old relay, no pending list": W(4, 4),
    "zero time": W(1, 1, pending=[{"id": "a", "kind": "ask", "created_at": "0001-01-01T00:00:00Z"}]),
    "future time": W(1, 1, pending=[{"id": "a", "kind": "ask", "created_at": "2099-01-01T00:00:00.123456789Z"}]),
    "offset time": W(1, 1, pending=[{"id": "a", "kind": "ask", "created_at": "2026-01-01T00:00:00+05:30"}]),
    "null lists": W(1, 1, pending=None, replies=None),
    "unicode and unknown fields": W(1, 1, pending=[{**req("a"), "from": "é‮世"}], extra={"x": [1, 2]}),
    "not joined": (403, '{"error":"this machine is not a joined agent"}'),
    "server error": (500, "boom"),
    "bad JSON": (200, "{"),
    "wrong type": (200, '{"waiting":"x"}'),
    "empty body": (200, ""),
    "no content": (204, ""),
}
seen, current = [], [200, ""]
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        seen.append((self.command, self.path, {k.lower(): v for k, v in self.headers.items() if k.lower().startswith("x-tincan")}))
        body = current[1].encode()
        self.send_response(current[0])
        if current[0] != 204: self.send_header("Content-Length", str(len(body)))
        self.end_headers(); self.wfile.write(body if current[0] != 204 else b"")
    do_POST = do_PUT = do_PATCH = do_DELETE = do_HEAD = do_OPTIONS = do_GET
    def log_message(self, *a): pass
srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
threading.Thread(target=srv.serve_forever, daemon=True).start()
url = f"http://127.0.0.1:{srv.server_port}"
tmp = os.path.realpath(tempfile.mkdtemp())
def cfg(name, **c):
    p = os.path.join(tmp, name); open(p, "w").write(json.dumps(c)); return p
def repo(*p, git=None):
    d = os.path.join(tmp, *p); os.makedirs(d, exist_ok=True)
    if git is True: os.makedirs(os.path.join(d, ".git"), exist_ok=True)
    elif git: open(os.path.join(d, ".git"), "w").write(git)
    return d
def run(binary, env, cwd, args=("hook", "claude-code")):
    seen.clear()
    e = {"HOME": tmp, "PATH": os.environ["PATH"], "PWD": cwd, **env}
    r = subprocess.run([binary, *args], env=e, cwd=cwd, capture_output=True, text=True, stdin=subprocess.DEVNULL, timeout=30)
    return {"stdout": r.stdout, "exit": r.returncode, "stderr": r.stderr, "calls": list(seen)}
RETRIED = {"not joined", "server error", "bad JSON", "wrong type", "empty body", "no content"}
fails = n = 0
def compare(name, env, cwd=tmp, args=("hook", "claude-code")):
    global fails, n
    n += 1
    a, b = run(go, env, cwd, args), run(other, env, cwd, args)
    # Another program may hand a failed look to the Go one, which looks again.
    if name in RETRIED and b["calls"] == a["calls"] * 2: b["calls"] = a["calls"]
    # The task summary is read at the same time as the inbox.
    if "--tasks" in args: a["calls"].sort(key=str); b["calls"].sort(key=str)
    bad = [k for k in a if a[k] != b[k]]
    fails += bool(bad)
    print(("FAIL " if bad else "ok   ") + name)
    for k in bad: print(f"     {k}\n       go:    {a[k]!r}\n       other: {b[k]!r}")
base = {"TINCAN_CONFIG": cfg("c.json", relay=url, agent="instinct", relay_key="k", relay_info_at=now.isoformat())}
for name, c in CASES.items():
    current[:] = c; compare(name, base)
current[:] = CASES["one request"]
main = repo("My Repo é.x", git=True)
compare("repository name", base, main)
compare("nested directory", base, repo("My Repo é.x", "a", "b"))
compare("long name", base, repo("n" * 90, git=True))
compare("worktree", base, repo("wt", git=f"gitdir: {main}/.git/worktrees/wt\n"))
compare("relative worktree", base, repo("wt2", git="gitdir: ../My Repo é.x/.git/worktrees/wt2\n"))
compare("submodule", base, repo("sub", git="gitdir: ../.git/modules/sub\n"))
os.symlink(main, os.path.join(tmp, "Linked"))
compare("symlinked checkout", base, os.path.join(tmp, "Linked"))
compare("trailing slash", {"TINCAN_CONFIG": cfg("s.json", relay=url + "//", agent="a")})
compare("tilde config", {"TINCAN_CONFIG": "~/c.json"})
compare("TINCAN_RELAY wins", {"TINCAN_CONFIG": cfg("w.json", relay="http://127.0.0.1:1", agent="a"), "TINCAN_RELAY": url})
d = os.path.join(tmp, "Library/Application Support/tincan" if sys.platform == "darwin" else ".config/tincan"); os.makedirs(d)
open(d + "/client.json", "w").write(json.dumps({"relay": url, "agent": "default"}))
compare("default config path", {})
compare("no config", {"TINCAN_CONFIG": tmp + "/missing.json"})
compare("broken config", {"TINCAN_CONFIG": cfg("b.json") and (open(tmp + "/b.json", "w").write("{") and tmp + "/b.json")})
compare("refused", {"TINCAN_CONFIG": cfg("r.json", relay="http://127.0.0.1:1", agent="a")})
compare("proxy goes to Go", {**base, "HTTP_PROXY": "http://127.0.0.1:1"})
compare("off switch", {**base, "TINCAN_ENGINE": "go"})
compare("--tasks", base, args=("hook", "claude-code", "--tasks"))
compare("unknown flag", base, args=("hook", "claude-code", "--nope"))
compare("version", {}, args=("version",))
compare("version extra argument", {}, args=("version", "x"))
compare("agents", base, args=("agents",))
compare("unknown command", {}, args=("nope",))
print(f"{n - fails} of {n} match")
sys.exit(bool(fails))
