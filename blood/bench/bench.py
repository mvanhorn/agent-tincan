"""Times the Blood client and the Go program at the same work.

Usage: bench.py DIR [RUNS]    DIR holds tincan and tincan-go

A relay on loopback answers from memory, so what is timed is the client: start
it, make its calls, print, end. The two programs take turns, so a busy moment
hits both. Memory is the most the process ever held, as the system counts it.
"""
import http.server, json, os, platform, select, statistics, subprocess, sys, tempfile, threading, time

here, runs = os.path.abspath(sys.argv[1]), int(sys.argv[2]) if len(sys.argv) > 2 else 200
ANSWERS = {
    "/v1/poll": {"waiting": 1, "queued": 1, "pending": [{"id": "a", "kind": "ask", "from": "ann", "created_at": "2026-12-24T00:00:00Z"}]},
    "/v1/agents": {"agents": [{"name": f"agent{n}", "online": True, "wake": "none"} for n in range(8)]},
}
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        raw = json.dumps(ANSWERS.get(self.path.split("?")[0], {})).encode()
        self.send_response(200); self.send_header("Content-Length", str(len(raw))); self.end_headers(); self.wfile.write(raw)
    def log_message(self, *a): pass
relay = http.server.ThreadingHTTPServer(("127.0.0.1", 0), H); threading.Thread(target=relay.serve_forever, daemon=True).start()
home = tempfile.mkdtemp(prefix="tincan-bench-"); env = {"HOME": home, "PATH": "/usr/bin:/bin", "TINCAN_RELAY": f"http://127.0.0.1:{relay.server_port}"}


def once(program, args, expect):
    "Milliseconds and peak megabytes of one run."
    start = time.perf_counter()
    p = subprocess.Popen([f"{here}/{program}", *args], env=env, cwd=home, stdout=-1, stderr=-3)
    out = p.stdout.read(); _, status, use = os.wait4(p.pid, 0); ms = (time.perf_counter() - start) * 1000
    p.returncode = status
    assert status == 0 and expect in out, (program, args, status, out)
    return ms, use.ru_maxrss / (2**20 if sys.platform == "darwin" else 2**10)


def session(program):
    "Megabytes an MCP session holds once it has listed its tools and gone quiet."
    p = subprocess.Popen([f"{here}/{program}", "mcp"], env=env, cwd=home, stdin=-1, stdout=-1, stderr=-3)
    def ask(id, method, **params):
        p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": id, "method": method, "params": params}).encode() + b"\n"); p.stdin.flush()
        assert select.select([p.stdout], [], [], 20)[0] and "result" in json.loads(p.stdout.readline())
    ask(1, "initialize", protocolVersion="2025-06-18", capabilities={}, clientInfo={"name": "bench", "version": "1"})
    p.stdin.write(b'{"jsonrpc":"2.0","method":"notifications/initialized"}\n'); ask(2, "tools/list"); ask(3, "tools/call", name="list_agents", arguments={}); time.sleep(2)
    kb = int(subprocess.run(["ps", "-o", "rss=", "-p", str(p.pid)], capture_output=True, text=True).stdout)
    p.stdin.close(); p.wait(15); return kb / 1024


programs = ("tincan", "tincan-go"); version = lambda x: subprocess.run([f"{here}/{x}", "version"], env=env, capture_output=True, text=True).stdout.strip()
print(f"{platform.platform()} {platform.machine()}, {runs} runs each after 10 to warm up, load {os.getloadavg()[0]:.1f}")
for x in programs: print(f"{x}: {version(x)}, {os.path.getsize(f'{here}/{x}') / 2**20:.1f} MB on disk, {session(x):.1f} MB in a quiet MCP session")
for name, args, expect in (("hook", ["hook", "claude-code"], b"1 teammate request"), ("roster", ["agents"], b"agent7")):
    got = {x: [] for x in programs}
    for n in range(runs + 10):
        for x in programs:
            r = once(x, args, expect)
            if n >= 10: got[x].append(r)
    for x in programs:
        ms = sorted(r[0] for r in got[x])
        print(f"{name:7} {x:10} median {statistics.median(ms):5.1f} ms, 95th percentile {ms[int(len(ms) * .95)]:5.1f} ms, peak {max(r[1] for r in got[x]):5.1f} MB")
