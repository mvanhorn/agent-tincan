"""Checks what the comparison suites cannot see: that the Blood client does
everyday work without its Go companion, and survives a companion that dies.

Usage: native_check.py BLOOD_TINCAN GO_TINCAN RELAY_TEST_BINARY
"""
import os, re, shutil, subprocess, sys, time

here = os.path.dirname(os.path.abspath(__file__))
blood, gobin, relaybin = map(os.path.abspath, sys.argv[1:4])
sys.argv = ["", gobin, blood, relaybin]
exec(open(here + "/../contract/mcp_contract.py").read().split("bad = 0\n")[0])


def install(companion):
    d = tempfile.mkdtemp(); shutil.copy(blood, d + "/tincan")
    if companion is None: open(d + "/tincan-go", "w").write(f'#!/bin/sh\necho "$@" >> {d}/ran\nexit 99\n'); os.chmod(d + "/tincan-go", 0o755)
    else: shutil.copy(companion, d + "/tincan-go")
    return d + "/tincan"


rss = lambda pid: int(subprocess.run(["ps", "-o", "rss=", "-p", str(pid)], capture_output=True, text=True).stdout) / 1024
kids = lambda pid: subprocess.run(["pgrep", "-P", str(pid)], capture_output=True, text=True).stdout.split()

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

# A tool only Go has: one helper, recovery when it dies, none left behind.
exe = install(gobin)
with Relay() as r:
    h = Host(exe, r.instinct); h.hello(); h.tool("list_rooms"); k = kids(h.p.pid); assert len(k) == 1, k
    h.tool("list_agents"); assert kids(h.p.pid) == k, "an everyday call disturbed the helper"
    os.kill(int(k[0]), 9); time.sleep(.3); assert "result" in h.tool("list_rooms"), "no recovery"
    k = kids(h.p.pid); h.send({"jsonrpc": "2.0", "id": "owed", "method": "tools/call", "params": {"name": "ask", "arguments": {"to": "muse", "also": ["grokbot"], "message": "x", "wait_seconds": 15}}}); time.sleep(1)
    os.kill(int(k[0]), 9); e = h.read(); assert e["id"] == "owed" and "stopped" in e["error"]["message"], e
    h.tool("list_rooms"); k = kids(h.p.pid); assert h.close() == 0; time.sleep(.3)
    assert not any(subprocess.run(["ps", "-o", "comm=", "-p", x], capture_output=True, text=True).stdout.strip().endswith("tincan-go") for x in k), "left a helper behind"
print("ok   the helper starts once, recovers and leaves")

# No relay: the call goes to Go, which explains.
exe = install(gobin); h = Host(exe, "http://127.0.0.1:1"); h.hello(); x = h.tool("list_agents"); assert x["result"]["isError"] and "refused" in h.text(x), x; h.close()
print("ok   an unreachable relay is Go's to explain")
