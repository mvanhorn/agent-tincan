"""Shows two tincan binaries the same unusual relay data and compares them.

Usage: render_contract.py GO_BINARY OTHER_BINARY
A fake relay on loopback answers from tables, so guests, relay notices, wake
hints and old or odd fields are covered without setting each one up.
"""
import atexit, datetime as dt, hashlib, http.server, json, os, re, select, shutil, subprocess, sys, tempfile, threading, time

tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)
go, other = map(os.path.abspath, sys.argv[1:3])
now = dt.datetime.now(dt.timezone.utc).replace(microsecond=123456)  # Go ends a time at its last digit that is not 0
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
        if path in state.get("routes", {}): code, out = state["routes"][path]
        elif path == "/v1/agents": out = {"agents": AGENTS}
        elif path == "/v1/capabilities": out = {"needs_input": True, "progress": True, "watches": True}
        elif path == "/v1/poll": out = state["inbox"]
        elif path.endswith("/claim"): code, out = state.get("claim", (200, {}))
        elif path == "/v1/send": out = {**R(**{"from": "instinct", "to": "muse"}), **state["result"].get("send", {}), "target": state["result"].get("target")}
        elif path.startswith("/v1/requests/"): out = state["result"]
        raw = json.dumps(out).encode(); extra = {}
        if path.startswith("/v1/attachments/"):
            mime, raw, sha = FILES.get(path.split("/")[-1], (None, b'{"error": "no such file"}', None)); code = 200 if mime is not None else 404
            extra = {"X-Tincan-SHA256": sha or hashlib.sha256(raw).hexdigest(), **({"Content-Type": mime} if mime else {})}
        self.send_response(code)
        for k, v in extra.items(): self.send_header(k, v)
        self.send_header("Content-Length", str(len(raw)))
        if state.get("held"): self.send_header("X-Tincan-Held", json.dumps(state["held"]))
        self.end_headers(); self.wfile.write(raw)

    do_GET = do_POST = do_PUT = do_DELETE = answer
    def log_message(self, *a): pass


srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H)
srv.handle_error = lambda *a: None  # a client may hang up on a file that is too large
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
# The team's tools, with data a small relay seldom holds, and older relays.
ALL = {k: True for k in ("tasks", "task_hosts", "task_host_decisions", "task_host_delegation", "rooms", "leases", "schedules", "then", "groups", "attachments", "needs_input", "idempotency_key")}
CAPS = (200, {**ALL, "task_zone": "America/New_York"}); NONE = (404, {"error": "404 page not found"})
K = lambda n, **k: {"id": n, "title": f"task  {n}\t\u202e", "status": "open", "filer": "muse", "created_at": ago(days=9), **k}
day = lambda n: (now + dt.timedelta(days=n)).date().isoformat(); at = lambda **k: int((now + dt.timedelta(**k)).timestamp())
TASKS = [K(1), K(2, status="working", assignee="grok", ask_status="held", current_request="r1"), K(3, status="proposed", withheld=True, source="mail", title=""), K(4, status="proposed", withheld=True, title=""), K(5, status="returned", assignee="@owner", result="r\n\n s", result_request="r9", quiet=True),
         K(6, due_day=day(-3)), K(7, due_day=day(-2), due_at=at(days=-2)), K(8, due_day=day(-3), due_at=at(days=-3)), K(9, due_day=day(30), due_at=at(days=30), suggested_assignee="@owner"), K(10, status="done", due_day=day(-9)), K(11, status="odd"), K(12, status="question", filer="@relay", suggested_assignee="x", key="a\n b", agent_assigns=3, host_retries=1), K(13, repeat_every_seconds=5400, repeat_to="grok", repeat_schedule=4, filer="@owner"), K(14, created_at=ZERO, detail="d\n e", due_day=day(-3)), K(15, due_day="2500-01-01", due_at=16725258000), K(16, due_day="9999-12-01", due_at=253399622400)]
EVENTS = [{"id": 1, "actor": "@relay", "kind": "added", "at": ago(days=9), "status": "open"}, {"id": 2, "actor": "grok", "kind": "status", "at": ago(minutes=5), "status": "done", "for_owner": True, "body": "yes\nplease"}, *[{"id": 3, "actor": "@owner", "kind": "due", "at": ago(), "due_change": c} for c in ({"before": {}, "after": {"due_day": "2030-07-01"}}, {"before": {"due_day": "2030-07-01", "due_at": 1909166400}, "after": {}}, {"before": {"due_day": "2030-01-01", "due_at": 1893528000}, "after": {"due_day": "2052-07-04", "due_at": 2603563200}})]]
team = lambda name, tool, args, **routes: cases.append((f"{tool} {name}", tool, args, {"routes": {"/v1/capabilities": CAPS, **{k.replace("_", "/"): v if isinstance(v, tuple) else (200, v) for k, v in routes.items()}}}))
for zone in ("", "UTC", "Europe/London", "Asia/Kolkata", "America/New_York", "Australia/Lord_Howe", "America/Sao_Paulo", "Africa/Casablanca", "No/Where", "Asia/Tehran", "Pacific/Apia"):
    caps = (200, {**ALL, **({"task_zone": zone} if zone else {})})
    cases.append((f"tasks in {zone}", "list_tasks", {}, {"routes": {"/v1/capabilities": caps, "/v1/tasks": (200, {"tasks": TASKS, "host": True, "closed": {"done": 4, "dropped": 1}})}}))
    cases.append((f"task in {zone}", "get_task", {"task_id": 7}, {"routes": {"/v1/capabilities": caps, "/v1/tasks/7": (200, {"task": TASKS[6], "events": EVENTS})}}))
    for when in ("friday 3pm", "2031-07-01 02:30", "2031-03-30 2:30", "2031-10-26 1:30", "2031-04-06 1:45", "2500-07-01 9am", "2300-01-01"): cases.append((f"due {when} in {zone}", "update_task", {"task_id": 7, "action": "due", "when": when}, {"routes": {"/v1/capabilities": caps, "/v1/tasks/7/due": (200, {"task": K(7, due_day="2031-07-01", due_at=1940650200)})}}))
for t in TASKS: team(str(t["id"]), "get_task", {"task_id": 1}, _v1_tasks_1={"task": t}); team(str(t["id"]), "add_task", {"title": "x"}, _v1_tasks={"task": t}); team(str(t["id"]), "decide_task", {"task_id": 1, "decision": "drop", "owner_words": "w"}, _v1_tasks_1_decide={"task": t})
for d in ("retry", "assign", "complete", "due", "done", "reopen"): team(d, "decide_task", {"task_id": 1, "decision": d, "to": "grok", "when": "clear", "reason": "why"}, _v1_tasks_1_decide={"task": TASKS[1]})
team("not host", "list_tasks", {}, _v1_tasks={"tasks": None, "host_refused": "node  changed\n"}); team("refused add", "add_task", {"title": "x", "to": "y"}, _v1_tasks={"task": K(3), "assign_error": "relay said\nno"}); team("same page twice", "list_tasks", {}, _v1_tasks={"tasks": TASKS[:1], "next_after": 1}); team("same page twice", "get_task", {"task_id": 1}, _v1_tasks_1={"task": TASKS[0], "next_after": 1})
team("follow-on", "ask", {"to": "muse", "message": "x", "wait_seconds": -1, "then": {"to": "b", "message": "y"}})
team("told", "tell_task_notices", {"notice_ids": ["a", "b"]}, _v1_tasks_told={}); team("page", "list_schedules", {}, _v1_schedules={"schedules": [{"id": 4, "from": "a", "to": "b", "body": " x\n\x1b[1m" + "é" * 90, "next_at": ago(days=-400), "every_seconds": 90061, "blocked": True}, {"id": 5, "from": "a", "to": "b", "body": "", "next_at": ago(minutes=-70)}]}); team("page twice", "list_schedules", {}, _v1_schedules={"schedules": [], "next_after": 3})
POSTS = [{"id": 1, "room": "l", "author": "a", "body": "x\n y", "created_at": ago(minutes=2), "mentions": [{"agent": "b", "request_id": "r", "status": s} for s in ("answered", "expired", "cancelled", "needs_input", "queued", "held")] + [{"agent": "b", "status": "needs_input"}]}, *[{"id": 2, "author": "b", "body": "", "created_at": ago(days=200), "status": s, "reply_to": "r"} for s in ("needs_input", "failed", "declined", "answered")], {"id": 9, "author": "b", "status": "needs_input", "body": "z", "created_at": ZERO}]
team("posts", "room_read", {"room": "l"}, _v1_rooms_l_posts={"room": "l", "members": ["a", "b"], "posts": POSTS, "next": 9}); team("nobody", "room_read", {"room": "l"}, _v1_rooms_l_posts={"room": "l", "posts": [], "next": 9}); team("sent", "room_post", {"room": "l", "message": "x"}, _v1_rooms_l_posts={"post": POSTS[0], "notices": ["b was not asked", "c"]}); team("two", "list_rooms", {}, _v1_rooms={"rooms": [{"name": "l", "members": ["a"], "last_post": 4}, {"name": "m", "members": []}]}); team("none", "list_rooms", {}, _v1_rooms={"rooms": None})
L = {"resource": 'a "b"\n', "holder": "x", "expires_at": ago(minutes=-90), "note": "é\t\u202e"}; team("two", "list_leases", {}, _v1_leases={"leases": [L, {**L, "note": "", "expires_at": ago(days=-3)}]}); team("renewed", "lease", {"action": "acquire", "resource": "x"}, _v1_leases={**L, "renewed": True}); team("released", "lease", {"action": "release", "resource": "x"}, _v1_leases=L)
team("steps", "trace", {"trace_id": "t"}, _v1_trace_t={"steps": [{**S(), "progress": {"by": "x", "at": ago(hours=3), "note": "a\n\x1b b"}}, S(reply=None, status="queued")], "events": [{"seq": 12, "at": "2026-01-02T03:04:05.9999Z", "event": "é", "actor": "a long actor name", "request_id": "r"}, {"seq": 1, "at": "2026-01-02T03:04:05+05:30", "event": "requeued by relay", "actor": "", "request_id": ""}, {"seq": 0, "at": ZERO}]}); team("empty", "trace", {"trace_id": "t"}, _v1_trace_t={})
team("odd text", "search", {"query": "a b&c=d/é+%"}, _v1_search={"results": [{"request_id": "r", "trace_id": "t", "from": "a", "to": "b", "status": "answered", "created_at": ago(days=2), "snippet": "<b>&\u2028\u2029\x07\x08\x0c\x1f\x7f \"q\" \\ é世", "attachment_names": ["x&y"]}]}); team("none", "search", {"query": "x", "limit": 3}, _v1_search={"results": None})
for name, caps in (("no capabilities", NONE), ("nothing", (200, {})), ("failing", (500, {"error": "boom"})), ("no due dates", (200, ALL)), ("no host work", (200, {"tasks": True, "task_host_decisions": True, "task_zone": "UTC"}))):
    for tool, args in (("list_tasks", {}), ("get_task", {"task_id": 1}), ("add_task", {"title": "x", "due": "friday"}), ("add_task", {"title": "x", "mine": True}), ("update_task", {"task_id": 1, "action": "due", "when": "friday"}), ("update_task", {"task_id": 1, "action": "drop"}), ("decide_task", {"task_id": 1, "decision": "assign", "to": "x"}), ("decide_task", {"task_id": 1, "decision": "due", "when": "friday"}), ("decide_task", {"task_id": 1, "decision": "done"}), ("list_schedules", {}), ("cancel_schedule", {"schedule_id": 1}), ("ask", {"to": "muse", "message": "x", "every": "1h"}), ("list_rooms", {}), ("room_post", {"room": "x", "message": "y"}), ("list_leases", {}), ("lease", {"action": "release", "resource": "x"}), ("search", {"query": "x"}), ("get_reply", {"request_id": "group-" + "A" * 26}), ("ask", {"to": "muse", "message": "x", "attach": ["/etc/hosts"]}), ("ask", {"to": "muse", "message": "x", "wait_seconds": -1, "then": {"to": "b", "message": "y"}}), ("reply", {"request_id": "x", "message": "y", "attach": ["/etc/hosts"]})):
        cases.append((f"{name}: {tool} {json.dumps(args)[:50]}", tool, args, {"routes": {"/v1/capabilities": caps, **{p: NONE for p in ("/v1/groups/group-" + "A" * 26, "/v1/tasks", "/v1/tasks/1", "/v1/tasks/1/drop", "/v1/tasks/1/due", "/v1/tasks/1/decide", "/v1/schedules", "/v1/schedules/1", "/v1/rooms", "/v1/rooms/x/posts", "/v1/leases", "/v1/search", "/v1/attachments")}}}))
IMG = bytes.fromhex("89504e470d0a1a0a0000"); FILES = {"png": ("image/png", IMG, None), "liar": ("image/png", b"text", None), "jpg": ("IMAGE/JPEG; q=1", b"\xff\xd8\xffx", None), "gif": ("image/gif", b"GIF89a", None), "webp": ("image/webp", b"RIFF1234WEBPVP8 ", None), "wrong": ("text/plain", b"abc", "0" * 64), "right": ("text/plain; charset=utf-8", b"abc", hashlib.sha256(b"abc").hexdigest().upper()), "none": ("", b"abc", None), "odd": ("application/x-odd", b"", None), "zip": ("application/zip", b"PK", None), "swap": ("image/gif", IMG, None), "big": ("text/plain", b"0" * ((10 << 20) + 1), None), "full": ("text/plain", b"0" * (10 << 20), None)}
UNSAFE = P(attachments=[{"id": i, "name": "n", "mime": "application/json", "size": 3} for i in ("../../out", "a/b", "..", "x" * 65)])
cases += [("unsafe file names in the inbox", "check_inbox", {}, {"inbox": {"requests": [], "replies": [S(reply=UNSAFE)]}}), ("unsafe file names on a reply", "get_reply", {"request_id": "x"}, {"result": S(reply=UNSAFE)}), ("unsafe file name", "get_attachment", {"id": "../../out"}, {})]
for f in FILES: cases.append((f"file {f}", "get_attachment", {"id": f}, {})); cases.append((f"file {f} on a reply", "get_reply", {"request_id": "x"}, {"result": S(reply=P(attachments=[{"id": f, "name": "n \"x\".txt", "mime": "text/plain", "size": 3}, {"id": "gone", "name": "", "mime": "", "size": 0}]))}))
# Whole seconds move between the two calls; everything coarser must agree.
scrub = lambda x: re.sub(r"group-[A-Z2-7]{26}", "<group>", re.sub(r"\b(\d+[hm])*\d+s ago", "<age>", re.sub(r'(tincan )[^\\"]*?(\)|:)', r"\1V\2", json.dumps(x, sort_keys=True).replace(hosts[0].home, "<home>").replace(hosts[1].home, "<home>"))))
def sent(calls):
    "What was sent, in order and with every repeat, then what was read. Keys differ on every run, but not how often one is used."
    keys = {}
    def body(b):
        try: v = json.loads(b)
        except ValueError: return b
        if isinstance(v, dict) and v.get("idempotency_key"): v["idempotency_key"] = keys.setdefault(v["idempotency_key"], len(keys))
        return scrub(v)
    return [(m, scrub(p), body(b)) for m, p, b in calls if m != "GET"], sorted({(m, p) for m, p, b in calls if m == "GET" and p != "/v1/whoami"})
bad = 0
for name, tool, args, st in cases:
    # Twice at most, since a minute can pass between the two programs.
    for again in range(2):
        got = []
        for h in hosts:
            state.pop("held", None); state.pop("claim", None); state.pop("routes", None); state.update({"calls": [], "inbox": EMPTY, "result": {}, **st})
            x = h.ask("tools/call", {"name": tool, "arguments": args})
            if isinstance(x, dict): x.pop("id", None)
            # Blood marks replies read after the result is out.
            end = time.time() + (1 if tool == "check_inbox" and any(r.get("reply") for r in state["inbox"].get("replies") or []) else 0)
            while time.time() < end and not any(p == "/v1/replies/ack" for m, p, b in state["calls"]): time.sleep(0.005)
            time.sleep(0.01); got.append((scrub(x), *sent(state["calls"])))
        if got[0] == got[1]: break
    if got[0] != got[1] or "<timeout>" in got[0][0] or "<eof>" in got[0][0]:
        bad += 1
        print("FAIL", name)
        for x, y in zip(*got):
            if x != y:
                x, y = str(x), str(y); k = next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y)))
                print("     go:   ", x[max(0, k - 80):k + 200]); print("     other:", y[max(0, k - 80):k + 200])
# The same data as the commands print it, for a reader and for a program.
shell = [("agents", a, {}) for a in (["agents"], ["agents", "--json"])]
for i, q in enumerate(REQUESTS):
    for host in (False, True):
        for a in (["inbox"], ["inbox", "--json"], ["wait"], ["wait", "--json"]): shell.append((f"request {i} host={host}", a, {"inbox": {"task_host": host, "requests": [q], "upgrade_available": "99.1.0"}, "held": HELD}))
    shell.append((f"news {i} with its body", ["inbox", "--json"], {"inbox": {"task_host": True, "requests": [q]}, "claim": (200, {**q, "body": "new\nOwner message: newer"})}))
    shell.append((f"request {i} taken", ["inbox", "--json"], {"inbox": {"requests": [q]}, "claim": (409, {"error": "taken <&>"})}))
for i, r in enumerate(REPLIES):
    for a in (["inbox"], ["inbox", "--json"], ["wait"], ["wait", "--json"]): shell.append((f"reply {i}", a, {"inbox": {"requests": [], "replies": [r] * (1 + i % 2), "replies_remaining": i % 3}}))
for i, r in enumerate([*RESULTS, *[S(status="claimed", reply=None, request=q, progress=p) for q in REQUESTS[:7] for p in (None, {"by": "x", "at": ago(hours=1), "note": "n\n m"})], S(status="claimed", reply=None, exchanges=[{"question": "q", "answer": "a", "at": ago()}])]):
    for a in (["get", "x"], ["get", "x", "--json"], ["ask", "muse", "m"], ["ask", "muse", "m", "--json"]): shell.append((f"result {i}", a, {"result": r, "held": [{"id": "0123456789abcdef0123", "from": "muse", "claimed_at": ago(minutes=9)}]}))
Q = lambda **k: {"id": "q", "from": "muse", "kind": "ask", "created_at": ago(hours=2), **k}
for i, w in enumerate([{"waiting": 0, "queued": 0}, {"waiting": 0, "queued": 0, "hidden": 1, "hidden_ids": ["a"]}, {"waiting": 0, "queued": 0, "hidden": 2, "upgrade_available": "v99.0"}, {"waiting": 9, "queued": 4, "pings": 1, "urgent": 1, "hidden": 3, "pending": [Q(), Q(urgent=True, kind="ping"), Q(urgent=True, created_at=ZERO)], "replies": REPLIES[:4], "replies_remaining": 1}, {"waiting": 3, "queued": 1, "pings": 1}, {"waiting": 2, "queued": 2, "pending": [Q()]}, {"waiting": 8, "queued": 0, "replies": REPLIES[4:], "replies_remaining": 2}]):
    for a in (["inbox", "--peek"], ["inbox", "--peek", "--json"]): shell.append((f"peek {i}", a, {"inbox": w, "held": HELD}))
for me in ({"claims": HELD}, {"claims": HELD, "claims_truncated": True}, {"claims": None}, {"claims": []}, {}):
    for res in (S(status="claimed", reply=None), S(status="answered"), RESULTS[-1]):
        for a in (["inbox", "--held"], ["inbox", "--held", "--json"]): shell.append((f"held {str(me)[:20]}", a, {"routes": {"/v1/whoami": (200, me)}, "result": res, "held": HELD}))
for a in (["inbox", "--held"], ["inbox"], ["inbox", "--peek"], ["agents"], ["get", "x"], ["tasks"], ["cancel", "x"]): shell.append(("failing", a, {"routes": {p: (500, {"error": "boom \n x"}) for p in ("/v1/whoami", "/v1/poll", "/v1/agents", "/v1/requests/x", "/v1/capabilities", "/v1/requests/x/cancel")}, "held": HELD[:1]}))
# Go fills in what this data leaves out and orders it its own way. The cli
# suite compares the exact text of what a real relay says.
def bare(x):
    if isinstance(x, dict): return {k: v for k, v in ((k, bare(v)) for k, v in x.items()) if v not in (None, "", 0, False, [], {}, ZERO)}
    return [bare(v) for v in x] if isinstance(x, list) else x
def shown(args, text):
    try: return json.dumps(bare(json.loads(text)), sort_keys=True) if "--json" in args else text
    except ValueError: return text
tidy = lambda s: re.sub(r"\b(\d+[hm])*\d+s ago", "<age>", re.sub(r'(tincan )[^\\"]*?(\)|:)', r"\1V\2", s))
for name, args, st in shell:
    for again in range(2):
        got = []
        for h, binary in zip(hosts, (go, other)):
            state.pop("held", None); state.pop("claim", None); state.pop("routes", None); state.update({"calls": [], "inbox": EMPTY, "result": {}, **st})
            x = subprocess.run([binary, *args], stdin=-3, capture_output=True, text=True, timeout=60, cwd=h.home, env={"HOME": h.home, "PATH": os.environ["PATH"], "TINCAN_RELAY": f"http://127.0.0.1:{srv.server_port}"})
            got.append((x.returncode, tidy(shown(args, x.stdout)), tidy(x.stderr), sorted({(m, p) for m, p, b in state["calls"] if p != "/v1/whoami"}), [json.loads(b) for m, p, b in state["calls"] if p == "/v1/replies/ack"]))
        if got[0] == got[1]: break
    if got[0] != got[1]:
        bad += 1; print("FAIL", name, args)
        for x, y in zip(*got):
            if x != y:
                x, y = str(x), str(y); k = next((n for n, (c, d) in enumerate(zip(x, y)) if c != d), min(len(x), len(y)))
                print("     go:   ", repr(x[max(0, k - 80):k + 200])); print("     other:", repr(y[max(0, k - 80):k + 200]))
cases += shell
print(f"{len(cases) - bad} of {len(cases)} match")
for h in hosts: h.p.stdin.close(); h.p.wait(30)
sys.exit(bool(bad))
