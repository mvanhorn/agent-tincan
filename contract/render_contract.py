"""Shows two tincan binaries the same unusual relay data and compares them.

Usage: render_contract.py GO_BINARY OTHER_BINARY
A fake relay on loopback answers from tables, so guests, relay notices, wake
hints and old or odd fields are covered without setting each one up.
"""
import atexit, datetime as dt, http.server, json, os, re, select, shutil, subprocess, sys, tempfile, threading, time

tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other = map(os.path.abspath, sys.argv[1:3])
now = dt.datetime.now(dt.timezone.utc)
ago = lambda **k: (now - dt.timedelta(seconds=30, **k)).isoformat().replace("+00:00", "Z")
ZERO = "0001-01-01T00:00:00Z"
AGENTS = [
    {"name": "plain", "online": True, "wake": "none"},
    {"name": "busy", "online": True, "status": "busy", "busy_for": "muse", "busy_since": ago(minutes=12), "wake": "webhook", "last_poll": ago(minutes=3), "last_active": ago(minutes=1)},
    {"name": "stuck", "online": False, "status": "stuck", "status_reason": "claim lapsed", "wake": "email", "last_active": ago(days=3), "last_poll": ago(days=4), "kind": "codex", "version": "0.36.0"},
    {"name": "cron", "wake": "schedule", "check_every_seconds": 300, "overdue": True, "last_poll": ago(minutes=50), "queued": 3, "oldest_queued_at": ago(hours=5), "claimed": 1},
    {"name": "cron2", "wake": "schedule", "check_every_seconds": 5400, "overdue": True, "queued": 1, "oldest_queued_at": ZERO},
    {"name": "cron3", "wake": "schedule", "check_every_seconds": 90}, {"name": "cron4", "wake": "schedule", "check_every_seconds": 7203},
    {"name": "web", "status": "limited", "status_reason": "until 14:00", "wake": "none", "signed_out_site": "claude.ai", "signed_out_since": ago(hours=2), "working_on": 'Fix "it", now‮ é世', "working_on_others": 2},
    {"name": "woken", "wake": "webhook", "unanswered": True, "woken_at": ago(minutes=12), "wake_result": "ok (fallback email)"},
    {"name": "woken2", "wake": "webhook", "unanswered": True, "woken_at": ago(minutes=12), "wake_result": "HTTP 500, \"no\"\n"},
    {"name": "stats", "wake": "none", "stats": {"answered": 12, "failed": 1, "expired": 0, "median_reply_ms": 181000}},
    {"name": "stats2", "wake": "none", "stats": {"answered": 0, "failed": 1, "expired": 2, "median_reply_ms": None}},
    {"name": "stats3", "wake": "none", "stats": {"answered": 1, "failed": 0, "expired": 0, "median_reply_ms": 999}}, {"name": "stats4", "wake": "none", "stats": {"answered": 1, "failed": 0, "expired": 0, "median_reply_ms": 59999}},
    {"name": "host", "wake": "none", "task_host": True, "fallback": "muse", "good_at": "cc <task>: opens \\ a \"window\"\tnow"}, {"name": "host2", "wake": "none", "task_host": True, "task_host_suspended": "node changed"},
    {"name": "guest", "wake": "none", "guest_until": "2099-01-01T00:00:00Z"}, {"name": "me", "wake": "none", "self": True, "last_active": "2099-01-01T00:00:00Z"},
]
R = lambda **k: {"id": "0123456789abcdef0123", "from": "muse", "to": "instinct", "kind": "ask", "body": "do it", "created_at": ago(minutes=5), **k}
N = lambda **k: R(**{"from": "relay", "kind": "notify", "body": "Task news.\nOwner message: It came back.\nmore", **k})
REQUESTS = [
    R(), R(urgent=True, chain=["a", "b", "muse"], hop=3), R(from_guest=True), R(from_guest=True, guest_approved=True, urgent=True), R(room_post_id=4), R(kind="notify"),
    R(resumed=True, exchanges=[{"question": "which?", "answer": "this", "at": ago()}, {"question": "sure?", "at": ago()}]),
    R(body="cc  fix the build"), R(body="CC fix"), R(body="cc"), R(body="cc fix", to="host"), R(body="\n  multi\n"), R(body=""),
    N(), N(body="plain notice", created_at=ZERO), N(created_at=ago(days=40)), N(task_notice_id=7, task_notice_status="returned"),
    *[N(task_notice_id=7, task_notice_status=s, task_notice_receipt=True, body="no line") for s in ("returned", "question", "open", "proposed", "done")],
    *[N(task_notice_id=7, task_notice_status="working", task_notice_kind=k, task_notice_receipt=True, body="x") for k in ("task-reminder", "task-action", "task-stall", "task-returned-close")],
    N(task_notice_id=7, task_notice_status="returned", task_notice_receipt=True), N(task_notice_id=7, task_notice_status="returned", task_notice_receipt=True, task_notice_resend=True),
    N(task_notice_kind="task-briefing", task_notice_receipt=True, body="2 back.\nOwner message: Two came back."), N(task_notice_kind="task-reminder", task_notice_id=9, task_notice_receipt=True),
]
P = lambda **k: {"generation": 2, "from": "muse", "status": "answered", "body": "done", **k}
S = lambda **k: {"request": R(**{"from": "instinct", "to": "muse", "body": "  long  ask \n" + "é" * 200}), "status": "answered", "reply": P(), **k}
parent = lambda s: {"id": "ffff", "from": "grok", "body": "p " * 200, "status": s}
REPLIES = [
    S(), S(reply=P(generation=0)), S(status="failed", reply=P(status="failed", body="")), S(status="expired", reply=None), S(parent=parent("claimed")), S(parent=parent("needs_input")), S(parent=parent("answered")),
    S(status="needs_input", reply=P(status="needs_input", body="which?"), parent=parent("queued"), exchanges=[{"question": "q", "answer": "a", "at": ago()}]), {**S(), "request": {**S()["request"], "task_id": 12}},
]
T = lambda **k: S(status="queued", reply=None, target=k)
RESULTS = [
    *REPLIES, S(status="held", reply=None), S(status="cancelled", reply=None), S(status="declined", reply=P(status="declined", body="no")), S(status="claimed", reply=None),
    S(status="claimed", reply=None, progress={"by": "muse", "at": ago(hours=2, minutes=3), "note": "a\n b‮ \x1b[31m c"}), S(status="queued", reply=None, relay_note={"by": "relay", "at": ago(minutes=2), "note": "x\n y"}),
    S(status="expired", reply=None, relay_note={"by": "relay", "at": ago(days=2), "note": "never came"}), T(project_match="none"), T(project_match="live"), T(check_every_seconds=300), T(check_every_seconds=3600, expect_reply_seconds=5400, overdue=True),
    T(unanswered=True, woken_at=ago(minutes=2), wake_result="ok"), T(unanswered=True, woken_at=ago(days=20), wake_result="HTTP 500"), *[T(wake_via=v, listening=l) for v in ("socket", "channel", "wait", "command", "none", "mcp-events", "webhook", "new") for l in (True, False)],
    T(signed_out_site="claude.ai", web_host="mini"), T(signed_out_site="copilot.com"),
]
HELD = [{"id": "aa", "from": "muse", "claimed_at": ago(minutes=9)}, {"id": "bb", "from": "g", "from_guest": True, "urgent": True, "claimed_at": ago(days=1)}, {"id": "cc", "from": "h", "from_guest": True, "guest_approved": True}]
state = {"calls": [], "inbox": {}, "result": {}}


class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def answer(self):
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        path = self.path.split("?")[0]
        state["calls"].append((self.command, self.path, body.decode()))
        code, out = 200, {}
        if path == "/v1/agents": out = {"agents": AGENTS}
        elif path == "/v1/capabilities": out = {"needs_input": True, "progress": True, "watches": True}
        elif path == "/v1/poll": out = state["inbox"]
        elif path.endswith("/claim"): code, out = state.get("claim", (200, {}))
        elif path == "/v1/send": out = {**R(**{"from": "instinct", "to": "muse"}), **state["result"].get("send", {}), "target": state["result"].get("target")}
        elif path.startswith("/v1/requests/"): out = state["result"]
        raw = json.dumps(out).encode()
        self.send_response(code)
        self.send_header("Content-Length", str(len(raw)))
        if state.get("held"): self.send_header("X-Tincan-Held", json.dumps(state["held"]))
        self.end_headers(); self.wfile.write(raw)

    do_GET = do_POST = do_PUT = answer
    def log_message(self, *a): pass


srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
threading.Thread(target=srv.serve_forever, daemon=True).start()


class Host:
    def __init__(self, binary):
        self.home = tempfile.mkdtemp(); self.buf = b""; self.n = 0
        self.p = subprocess.Popen([binary, "mcp"], stdin=-1, stdout=-1, stderr=-3, cwd=self.home,
                                  env={"HOME": self.home, "PATH": os.environ["PATH"], "TINCAN_RELAY": f"http://127.0.0.1:{srv.server_port}"})
        self.ask("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "codex", "version": "1"}})

    def ask(self, method, params):
        self.n += 1
        self.p.stdin.write((json.dumps({"jsonrpc": "2.0", "id": self.n, "method": method, "params": params}) + "\n").encode()); self.p.stdin.flush()
        end = time.time() + 60
        while b"\n" not in self.buf:
            if not select.select([self.p.stdout], [], [], max(0, end - time.time()))[0]: return "<timeout>"
            d = os.read(self.p.stdout.fileno(), 65536)
            if not d: return "<eof>"
            self.buf += d
        line, _, self.buf = self.buf.partition(b"\n")
        return json.loads(line)


hosts = [Host(go), Host(other)]
EMPTY = {"requests": [], "replies": []}
cases = [("roster", "list_agents", {}, {}), ("held", "list_agents", {}, {"held": HELD}), ("held one", "list_agents", {}, {"held": HELD[:1]})]
for i, q in enumerate(REQUESTS):
    for host in (False, True):
        cases.append((f"request {i} host={host}", "check_inbox", {}, {"inbox": {"task_host": host, "requests": [q]}}))
    cases.append((f"claim {i}", "claim", {"request_id": "x"}, {"claim": (200, q)}))
for i, r in enumerate(REPLIES): cases.append((f"reply {i}", "check_inbox", {}, {"inbox": {"requests": [], "replies": [r]}}))
for i, r in enumerate(RESULTS):
    cases.append((f"result {i}", "get_reply", {"request_id": "x"}, {"result": r}))
    cases.append((f"ask result {i}", "ask", {"to": "muse", "message": "m", "wait_seconds": 1}, {"result": r}))
cases += [
    ("everything", "check_inbox", {}, {"inbox": {"task_host": True, "requests": REQUESTS[:3] + REQUESTS[-3:], "replies": REPLIES[:2], "replies_remaining": 1}, "held": HELD}),
    ("more replies", "check_inbox", {}, {"inbox": {"requests": [], "replies": REPLIES[:1], "replies_remaining": 4}}),
    ("claim refused", "check_inbox", {}, {"inbox": {"requests": [R()]}, "claim": (409, {"error": "taken"})}),
    ("ping", "check_inbox", {}, {"inbox": {"requests": [R(kind="ping"), R()], "replies": [{**S(), "request": R(kind="ping")}]}}),
    ("only a ping", "check_inbox", {}, {"inbox": {"requests": [R(kind="ping")]}}), ("notice body from claim", "check_inbox", {}, {"inbox": {"task_host": True, "requests": [N(task_notice_id=7, task_notice_status="open", task_notice_receipt=True)]}, "claim": (200, N(body="new\nOwner message: newer"))}),
    ("held send", "ask", {"to": "muse", "message": "m", "wait_seconds": -1}, {"result": {"send": {"status": "held"}}}), ("filed task", "ask", {"to": "muse", "message": "m", "wait_seconds": -1}, {"result": {"send": {"task_id": 5}}}),
    ("notify held", "ask", {"to": "muse", "message": "m", "notify": True}, {"result": {"send": {"status": "held"}, "target": {"signed_out_site": "x.ai", "project_match": "none"}}}),
]
# Whole seconds move between the two calls; everything coarser must agree.
scrub = lambda x: re.sub(r"\b(\d+[hm])*\d+s ago", "<age>", re.sub(r'(tincan )[^\\"]*?(\)|:)', r"\1V\2", json.dumps(x, sort_keys=True)))
bad = 0
for name, tool, args, st in cases:
    got = []
    for h in hosts:
        state.pop("held", None); state.pop("claim", None); state.update({"calls": [], "inbox": EMPTY, "result": {}, **st})
        x = h.ask("tools/call", {"name": tool, "arguments": args})
        if isinstance(x, dict): x.pop("id", None)
        time.sleep(0.01)
        acks = [json.loads(b) for m, p, b in state["calls"] if p == "/v1/replies/ack"]
        got.append((scrub(x), sorted({(m, p) for m, p, b in state["calls"]}), acks))
    if got[0] != got[1] or "<timeout>" in got[0][0] or "<eof>" in got[0][0]:
        bad += 1
        print("FAIL", name)
        for x, y in zip(*got):
            if x != y:
                x, y = str(x), str(y); k = next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y)))
                print("     go:   ", x[max(0, k - 80):k + 200]); print("     other:", y[max(0, k - 80):k + 200])
print(f"{len(cases) - bad} of {len(cases)} match")
for h in hosts: h.p.stdin.close(); h.p.wait(30)
sys.exit(bool(bad))
