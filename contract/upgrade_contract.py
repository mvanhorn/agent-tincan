"""Upgrades an installed tincan through the one-program and two-program releases.

Usage: upgrade_contract.py OLD_BINARY BRIDGE_BINARY NEW_BINARY RELAY_TEST_BINARY
OLD is the starting program, such as a published release. BRIDGE and NEW are
builds of this checkout as versions 9.0.0 and 9.1.0. The Blood client of the
9.1.0 release is a stand-in script that hands every command to tincan-go.
"""
import atexit, hashlib, os, platform, shutil, stat, subprocess, sys, tempfile, time

# Everything this run writes goes here and is removed when it ends.
tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

old, bridge, new, relaybin = map(os.path.abspath, sys.argv[1:5])
goos = {"darwin": "darwin", "linux": "linux"}[sys.platform]
arch = {"arm64": "arm64", "aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
asset, blood = f"tincan_{goos}_{arch}", f"tincan-blood_{goos}_{arch}"
# Whether the Blood client can be installed here, not only published.
has_blood = arch == "arm64" and int(platform.mac_ver()[0].split(".")[0]) >= 15 if goos == "darwin" else True
STANDIN = '#!/bin/sh\n[ "$1" = version ] && { echo 9.1.0; exit 0; }\nexec "$(dirname "$0")/tincan-go" "$@"\n'
BROKEN = "#!/bin/sh\nexit 127\n"
tmp = os.path.realpath(tempfile.mkdtemp())
dist = tmp + "/dist"
os.mkdir(dist)


def release(version, program, blood_client=None):
    for f in os.listdir(dist):
        os.remove(os.path.join(dist, f))
    shutil.copy(program, f"{dist}/{asset}")
    if blood_client and blood != "tincan-blood_darwin_amd64":
        open(f"{dist}/{blood}", "w").write(blood_client)
    sums = "".join(f"{hashlib.sha256(open(f'{dist}/{f}', 'rb').read()).hexdigest()}  {f}\n" for f in sorted(os.listdir(dist)))
    open(dist + "/checksums.txt", "w").write(sums)
    open(dist + "/VERSION", "w").write(version + "\n")


urls = tmp + "/urls"
relay = subprocess.Popen([relaybin, "-test.run", "TestServe", "-test.timeout", "0"], stdout=-3, stderr=-3,
                         env={**os.environ, "TINCAN_TESTRELAY_OUT": urls, "TINCAN_TESTRELAY_DIST": dist})
end = time.time() + 60
while not (os.path.exists(urls) and open(urls).read().count("\n") == 3):
    if relay.poll() is not None or time.time() > end:
        raise SystemExit("the test relay did not start")
    time.sleep(0.02)
url = open(urls).read().split()[0]


class Install:
    def __init__(self, program):
        self.dir = tempfile.mkdtemp(dir=tmp)
        shutil.copy(program, self.dir + "/tincan")
        os.chmod(self.dir + "/tincan", 0o755)

    def run(self, *args):
        r = subprocess.run([self.dir + "/tincan", *args], capture_output=True, text=True, timeout=120,
                           env={"HOME": self.dir + "/home", "PATH": os.environ["PATH"], "TINCAN_RELAY": url})
        assert r.returncode == 0, (args, r.stdout, r.stderr)
        return r.stdout

    def expect(self, version, programs):
        assert self.run("version").strip() == version, self.run("version")
        assert "muse" in self.run("agents")
        got = sorted(f for f in os.listdir(self.dir) if f != "home")
        assert got == sorted(programs), got


pair = ["tincan", "tincan-go"] if has_blood else ["tincan"]
try:
    release("9.0.0", bridge)
    a = Install(old)
    a.run("upgrade")
    a.expect("9.0.0", ["tincan"])
    print("ok   old to bridge")

    release("9.1.0", new, STANDIN)
    a.run("upgrade")
    a.expect("9.1.0", pair + (["tincan.previous"] if has_blood else []))
    assert "up to date" in a.run("upgrade")
    print("ok   bridge to two programs")

    b = Install(old)
    b.run("upgrade")
    b.expect("9.1.0", ["tincan"])
    print("ok   old straight to a two-program release gets a working Go program")
    if has_blood:
        b.run("upgrade")
        b.expect("9.1.0", pair + ["tincan.previous"])
        print("ok   and its next upgrade adds the Blood client")

    release("9.1.0", new, BROKEN)
    c = Install(bridge)
    out = c.run("upgrade")
    c.expect("9.1.0", ["tincan"] + (["tincan.previous"] if has_blood else []))
    assert not has_blood or "cannot be used on this machine" in out, out
    print("ok   a machine that cannot run the Blood client stays on Go")
finally:
    relay.kill()
    shutil.rmtree(tmp, ignore_errors=True)
