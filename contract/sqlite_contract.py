"""Compares Blood's SQLite adapter with the Go program's SQLite.

Usage: sqlite_contract.py GO_TEST BLOOD_DRIVER    make sqlite-contract builds both

GO_TEST is TestSQLite in sqlite_test.go: it drives a relay on loopback for a
real relay database, takes the relay's turns with it, and answers the same
commands as BLOOD_DRIVER, which is sqlite_driver/ here.
"""
import atexit, hashlib, json, os, random, shutil, subprocess, sys, tempfile, threading, time

tempfile.tempdir = os.environ["TMPDIR"] = tempfile.mkdtemp(prefix="tincan-contract-")
atexit.register(shutil.rmtree, tempfile.tempdir, ignore_errors=True)

go, blood = map(os.path.abspath, sys.argv[1:3])
failures = checks = 0


def check(name, ok, detail=""):
    global failures, checks
    checks += 1
    if not ok:
        failures += 1
        print(f"FAIL {name}: {str(detail)[:1500]}")


def go_run(mode, path, **env):
    "One job of TestSQLite: its output."
    p = subprocess.run([go, "-test.run", "^TestSQLite$"], cwd=tempfile.tempdir, capture_output=True, text=True, timeout=120,
                       env={**os.environ, "TINCAN_SQLITE": mode, "TINCAN_SQLITE_DB": path, **env})
    assert p.returncode == 0, p.stdout + p.stderr
    return p.stdout


class Conn:
    "An open database in one of the two programs."
    def __init__(self, who, path, how="open"):
        env = {**os.environ, "TINCAN_SQLITE": "serve", "TINCAN_SQLITE_DB": path}
        args = [go, "-test.run", "^TestSQLite$"] if who == "go" else [blood, how, path]
        self.p = subprocess.Popen(args, cwd=tempfile.tempdir, env=env, stdin=-1, stdout=-1, stderr=-1)
        self.opened = self.p.stdout.readline() == b"ok\n"
        self.error = "" if self.opened else self.p.stderr.read().decode()

    def ask(self, command, sql="", *args):
        "The rows and how it ended, ok or an error."
        self.p.stdin.write(line(command, sql, *args)); self.p.stdin.flush()
        rows = []
        while True:
            got = self.p.stdout.readline()
            assert got.endswith(b"\n"), (command, sql[:80], self.p.poll(), self.p.stderr.read())
            got = got.decode().rstrip("\n")
            if not got.startswith("row"): return rows, got
            rows.append([value(w) for w in got.split(" ")[1:]])

    def rows(self, sql, *args):
        rows, end = self.ask("query", sql, *args)
        assert end == "ok", (sql, end)
        return rows

    def do(self, command, sql=""):
        end = self.ask(command, sql)[1]
        assert end == "ok", (command, sql, end)

    def close(self):
        self.p.stdin.close(); self.p.wait(20)

    def __enter__(self): return self
    def __exit__(self, *_): self.close()


def line(command, sql="", *args):
    word = lambda v: ("n" if v is None else f"i:{v}" if isinstance(v, int) else f"r:{v!r}" if isinstance(v, float)
                      else "t:" + v.encode().hex() if isinstance(v, str) else f"{v[0]}:{v[1].hex()}")
    return " ".join([command, sql.encode().hex(), *map(word, args)]).encode() + b"\n"


def value(w):
    "A number, or a pair of the type and its bytes, or None."
    return None if w == "n" else int(w[2:]) if w[0] == "i" else float(w[2:]) if w[0] == "r" else (w[0], bytes.fromhex(w[2:]))


text = lambda s: ("t", s.encode())
code = lambda end: int(end.split()[1]) & 255 if end.startswith("error") else 0


def dump(c):
    "The schema and every row of every table."
    schema = c.rows("SELECT type, name, sql FROM sqlite_master ORDER BY name")
    return schema, {n[1]: c.rows(f'SELECT * FROM "{n[1].decode()}"') for kind, n, _ in schema if kind == text("table")}


def files(path):
    "The bytes and change time of a database and everything beside it."
    d = os.path.dirname(path)
    return {f: (hashlib.sha256(open(f"{d}/{f}", "rb").read()).hexdigest(), os.stat(f"{d}/{f}").st_mtime_ns) for f in sorted(os.listdir(d))}


def folder(name):
    d = f"{tempfile.tempdir}/{name}"; os.mkdir(d)
    return f"{d}/relay.db"


def same_library():
    with Conn("go", folder("version-go")) as g, Conn("blood", folder("version-blood"), "create") as b:
        q = "SELECT sqlite_version(), sqlite_source_id()"
        check("both use the same SQLite", g.rows(q) == b.rows(q), (g.rows(q), b.rows(q)))


def relay_insert(c, id, word, columns):
    "A request, its reply and the audit entry that follows the last one, in one transaction."
    names = ", ".join(n for n in columns if n != "id")
    c.do("begin")
    c.rows(f"INSERT INTO requests(id, {names.replace('body', 'BODY')}) SELECT ?, {names.replace('body', '?')} FROM requests ORDER BY rowid LIMIT 1", id, f"blood asks {word}")
    c.rows("INSERT INTO replies(request_id, from_agent, status, body, created_at) VALUES (?, 'instinct', 'answered', ?, 1)", id, f"blood answers {word}")
    prev = c.rows("SELECT hash FROM audit ORDER BY seq DESC LIMIT 1")[0][0][1].decode()
    entry = ["5000", "sent", id, "", "muse", ""]
    digest = hashlib.sha256("\n".join([prev, *entry]).encode()).hexdigest()
    c.rows("INSERT INTO audit(at, event, request_id, trace_id, actor, detail, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)", 5000, *entry[1:], prev, digest)
    c.do("commit")


def turns(path):
    "Go and Blood write one relay database in turn, with search in use."
    with Conn("blood", path) as c:
        # An idempotency key belongs to one request.
        columns = [r[0][1].decode() for r in c.rows("SELECT name FROM pragma_table_info('requests')") if r[0] != text("idempotency_key")]
        audited = c.rows("SELECT count(*) FROM audit")[0][0]
    for n in range(4):
        word = f"zebra{n} été"
        with Conn("blood", path) as c:
            for pragma in ("journal_mode=WAL", "busy_timeout=5000", "foreign_keys=ON"): c.do("exec", f"PRAGMA {pragma}")
            relay_insert(c, f"blood-{n}", word, columns)
        out = go_run("turn", path, TINCAN_SQLITE_WORD=word)
        got = json.loads(next(l for l in out.splitlines() if l.startswith("turn "))[5:])
        audited += 2
        w = f"[zebra{n}] [été]"
        check(f"turn {n}: Go's checks", (got["Integrity"], got["Audited"]) == ("ok", audited), (got, audited))
        check(f"turn {n}: Go finds both", got["Found"] == [f"go asks {w} / go answers {w}", f"blood asks {w} / blood answers {w}"], got["Found"])
        with Conn("blood", path) as c:
            hits = c.rows("SELECT body, reply_body FROM requests_fts WHERE requests_fts MATCH ? ORDER BY rowid DESC", f'"zebra{n}" AND "ete"')
            check(f"turn {n}: Blood finds both", hits == [[text(f"{who} asks {word}"), text(f"{who} answers {word}")] for who in ("go", "blood")], hits)
            check(f"turn {n}: Blood's check", c.rows("PRAGMA integrity_check") == [[text("ok")]])
            c.do("exec", "INSERT INTO requests_fts(requests_fts) VALUES ('integrity-check')")
    with Conn("go", path) as g, Conn("blood", path) as b:
        check("both read the same rows", dump(g) == dump(b))
        q = "SELECT snippet(requests_fts, 2, '[', ']', '…', 24), bm25(requests_fts) FROM requests_fts WHERE requests_fts MATCH ? ORDER BY rowid"
        check("both search alike", len(g.rows(q, "cafe")) == 40 and g.rows(q, "cafe") == b.rows(q, "cafe"))


def backups(path):
    out = folder("backup")
    with Conn("blood", path) as b:
        b.rows("UPDATE audit SET detail = detail")  # leaves pages in the -wal file
        b.do("backup", out)
        with Conn("go", out) as g:
            check("a backup holds every row", dump(g) == dump(b))
            check("a backup is whole", g.rows("PRAGMA integrity_check") == [[text("ok")]])
        check("a backup to nowhere fails", code(b.ask("backup", f"{tempfile.tempdir}/none/x.db")[1]) == 14)


def killed(source):
    "A writer killed in the middle of its commits keeps each one it reported."
    path = folder("killed"); shutil.copy(source, path)
    inside = kept = 0
    for n in range(40):
        c = Conn("blood", path); c.do("exec", "PRAGMA journal_mode=WAL")
        if n == 0: c.do("exec", "CREATE TABLE pour(n INTEGER PRIMARY KEY, body TEXT); CREATE TABLE twin(n INTEGER PRIMARY KEY)")
        batch = b"".join(line("begin") + line("query", "INSERT INTO pour VALUES (?, ?)", i, f"{i} " * 3000) + line("query", "INSERT INTO twin VALUES (?)", i) + line("commit")
                         for i in range(kept + 1, kept + 400))
        feed = threading.Thread(target=pour, args=(c.p.stdin.fileno(), batch)); feed.start()
        said = os.read(c.p.stdout.fileno(), 65536)
        threading.Timer(random.uniform(0, 0.03), c.p.kill).start()
        while got := os.read(c.p.stdout.fileno(), 65536): said += got
        c.p.wait(); feed.join()
        assert b"error" not in said, said
        reported = kept + said.count(b"ok\n") // 4
        inside += said.count(b"ok\n") % 4 != 0
        with Conn("go" if n % 2 else "blood", path) as after:
            (count, last), = after.rows("SELECT count(*), coalesce(max(n), 0) FROM pour")
            twins = after.rows("SELECT count(*) FROM twin")[0][0]
            whole = after.rows("SELECT count(*) FROM pour WHERE body != replace(hex(zeroblob(1500)), '00', n || ' ' || n || ' ')")[0][0]
            check(f"kill {n}: every reported commit is there, whole", reported <= count == last == twins and whole == 0, (reported, count, last, twins, whole))
            check(f"kill {n}: the file is sound", after.rows("PRAGMA integrity_check") == [[text("ok")]])
        kept = count
    check("the kills landed among commits", kept > 40 and inside > 5, (kept, inside))


def pour(fd, data):
    "Writes until the reader dies."
    try:
        while data: data = data[os.write(fd, data):]
    except BrokenPipeError: pass


def readonly(source):
    "Reading a database another program has open changes no byte."
    for mode in ("WAL", "DELETE"):
        path = folder(f"readonly {mode} é#%41"); shutil.copy(source, path)
        with Conn("go", path) as app:
            app.rows(f"PRAGMA journal_mode={mode}")
            app.do("exec", "CREATE TABLE live(n); INSERT INTO live VALUES (1)")
            want, before = dump(app), files(path)
            check(f"{mode}: the app has it open", ("relay.db-shm" in before) == (mode == "WAL"), before)
            with Conn("blood", path, "readonly") as r:
                check(f"{mode}: it reads", r.rows("SELECT n FROM live") == [[1]])
                check(f"{mode}: it reads all of it", dump(r) == want)
                check(f"{mode}: it cannot write", code(r.ask("exec", "INSERT INTO live VALUES (9)")[1]) == 8)
                check(f"{mode}: nothing changed while it was open", files(path) == before)
                app.do("exec", "INSERT INTO live VALUES (2)")
                changed = files(path)
                check(f"{mode}: it sees the app's next write", r.rows("SELECT n FROM live") == [[1], [2]])
            check(f"{mode}: nothing changed after it closed", files(path) == changed)
        before = files(path)
        with Conn("blood", path, "readonly") as r:
            rows, end = r.ask("query", "SELECT n FROM live")
            # With no app there is no -shm file to read, and making one would be a change.
            check(f"{mode}: once the app is gone", (rows, code(end)) == (([], 14) if mode == "WAL" else ([[1], [2]], 0)), (rows, end))
        check(f"{mode}: nothing changed with the app gone", files(path) == before, (files(path).keys(), before.keys()))


    # Go's driver would take what follows the ? as options.
    path = folder("what?mode=rwc"); shutil.copy(source, path)
    with Conn("blood", path, "readonly") as r:
        check("a path with a question mark", r.rows("SELECT count(*) > 0 FROM requests") == [[1]])


def refused(source):
    "A locked, damaged or missing file is an error, never an empty result."
    path = folder("locked"); shutil.copy(source, path)
    with Conn("go", path) as app:
        app.do("exec", "PRAGMA journal_mode=DELETE; BEGIN EXCLUSIVE")
        for how in ("open", "readonly"):
            with Conn("blood", path, how) as c:
                rows, end = c.ask("query", "SELECT count(*) FROM requests")
                check(f"locked, {how}", (rows, code(end)) == ([], 5), (rows, end))
        with Conn("blood", path) as c:
            c.do("exec", "PRAGMA busy_timeout=10000")
            c.p.stdin.write(line("query", "SELECT count(*) > 0 FROM requests")); c.p.stdin.flush()
            time.sleep(0.3); app.do("exec", "COMMIT")
            check("locked, then free within its busy timeout", c.p.stdout.readline() == b"row i:1\n")

    # A write that gives rows back commits only when its statement ends.
    path = folder("unfinished"); shutil.copy(source, path)
    with Conn("go", path) as app, Conn("blood", path) as c:
        app.do("exec", "PRAGMA journal_mode=DELETE; CREATE TABLE early(n)")
        app.do("exec", "BEGIN; SELECT count(*) FROM early")
        rows, end = c.ask("first", "INSERT INTO early VALUES (1) RETURNING n")
        check("a commit that fails after the first row", (rows, code(end)) == ([[1]], 5), (rows, end))
        app.do("exec", "COMMIT")
        check("and left nothing", c.rows("SELECT count(*) FROM early") == [[0]])
        rows, end = c.ask("first", "INSERT INTO early VALUES (2) RETURNING n")
        check("and works once the reader is done", (rows, code(end)) == ([[2]], 0), (rows, end))

    good = open(source, "rb").read()
    damage = {"not a database": b"hello " * 2000, "the header alone": good[:100], "a cut-off file": good[:len(good) // 2],
              "bad pages": good[:4096] + bytes(b ^ 0x5A for b in good[4096:]), "an empty file": b""}
    for name, data in damage.items():
        path = folder(name); open(path, "wb").write(data)
        for how in ("open", "readonly"):
            with Conn("blood", path, how) as c:
                rows, end = c.ask("query", "SELECT id, body FROM requests ORDER BY rowid")
                with Conn("go", path) as g: want = code(g.ask("query", "SELECT id, body FROM requests ORDER BY rowid")[1])
                check(f"{name}, {how}", code(end) == want != 0, (len(rows), end, want))

    # These get past preparing the statement and fail while it runs.
    path = folder("late"); shutil.copy(source, path)
    with Conn("blood", path) as c:
        c.do("exec", "CREATE TABLE late(n INTEGER PRIMARY KEY, body TEXT); WITH RECURSIVE s(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM s WHERE n < 200) INSERT INTO late SELECT n, hex(zeroblob(900)) FROM s")
        end = c.ask("query", "INSERT INTO late VALUES (7, '')")[1]
        check("a broken constraint", end == "error 1555 UNIQUE constraint failed: late.n", end)
        page = c.rows("PRAGMA page_size")[0][0]
    raw = bytearray(open(path, "rb").read()); raw[-20 * page:] = b"\x5a" * (20 * page); open(path, "wb").write(raw)
    for how in ("open", "readonly"):
        with Conn("blood", path, how) as c:
            rows, end = c.ask("query", "SELECT n FROM late ORDER BY n")
            check(f"damage found after the first rows, {how}", code(end) == 11 and 0 < len(rows) < 200, (len(rows), end))

    for how in ("open", "readonly"):
        path = folder(f"missing {how}")
        c = Conn("blood", path, how)
        check(f"missing, {how}", not c.opened and c.error.startswith("error 14 ") and os.listdir(os.path.dirname(path)) == [], (c.opened, c.error))
        c.close()


def values():
    "Text and other values come back from each program exactly as from the other."
    rng = random.Random(18)
    cases = [("t", b""), ("t", b"\0"), ("t", b"a\0b"), ("t", b"\0\0x"), ("t", b"\xff"), ("t", b"\xed\xa0\x80"), ("t", b"\xf4\x90\x80\x80"), ("t", b"caf\xc3"), ("t", "é世🙂\u202e".encode()),
             ("b", b""), ("b", b"\0"), ("b", b"\xff\0"), None, 0, -1, 2**63 - 1, -2**63, 0.0, -0.5, 0.1, 1e300, 5e-324, 3.0]
    cases += [(rng.choice("tb"), rng.randbytes(rng.choice((1, 7, 40, 5000)))) for _ in range(200)]
    for writer in ("go", "blood"):
        path = folder(f"values-{writer}")
        with Conn(writer, path, "create") as c:
            c.do("exec", "CREATE TABLE t(v)")
            for v in cases: c.rows("INSERT INTO t VALUES (?)", v)
        got = {}
        for reader in ("go", "blood"):
            with Conn(reader, path) as c: got[reader] = c.rows("SELECT v, typeof(v), length(v), hex(v) FROM t ORDER BY rowid")
        check(f"{writer} wrote, both read alike", got["go"] == got["blood"], [p for p in zip(cases, got["go"], got["blood"]) if p[1] != p[2]][:3])
        check(f"{writer} wrote, nothing changed", [r[0] for r in got["blood"]] == cases)


# Capitals that Unicode 18 added, which Blood 0.0.21 knows and Go 1.27 does not.
# A search folds both sides, so it finds one more spelling of these.
NEWER = {0xA7DD, 0xA7E2, 0xAB6C, 0xAB6D, 0x1DF40, 0x1DF48, 0x1DF4A, 0x1DF4D, 0x1DF51, 0x1DF68,
         0x1DF6A, 0x1DF6C, 0x1DF6E, 0x1DF72, 0x1DF74, 0x1DF76, 0x1DF78, 0x1DF7A, 0x1DF7C, 0x1DF7E}


def folds():
    "tincan_fold gives what the notes agent's own function gives."
    rng = random.Random(81)
    with Conn("go", folder("fold-go")) as g, Conn("blood", folder("fold-blood"), "create") as b:
        b.do("fold")
        one = "SELECT tincan_fold(?), typeof(tincan_fold(?1))"
        differ = []
        scalars = [c for c in range(0x110000) if not 0xD800 <= c < 0xE000]
        for at in range(0, len(scalars), 4096):
            part = "".join(map(chr, scalars[at:at + 4096])).replace("\0", "")
            x, y = (c.rows(one, part)[0][0][1].decode() for c in (g, b))
            differ += [(hex(ord(c)), hex(ord(p)), hex(ord(q))) for c, p, q in zip(part, x, y) if p != q]
        check("every character", {int(c, 16) for c, _, _ in differ} == NEWER, (len(differ), differ[:60]))
        cases = ["", "ÀÉÎÕÜ Ñandú ÅNGSTRÖM", "e\u0301E\u0301", "STRASSE ẞ ß", "ΣΑΣ ς", "İIıi", "ДЖ ЉЊ", "ǅǄǆ", "K Å", "A\0B", ("t", b"\0A"), ("b", b"A\0B"), ("b", b""), None, 7, 1.5]
        cases += [("t", rng.choice((b"AB", b"\xc3\x89", b"\xe2\x82", b"\xf0\x9f\x99", b"")) .join(bytes([rng.choice(b"Az\xc3\x89\xe2\x82\xac\xf0\x9f\xff\xed\xa0\xc0\x80")]) for _ in range(rng.randint(1, 12)))) for _ in range(1500)]
        cases += [("b", c[1]) for c in cases[-300:]]
        bad = [(v, p, q) for v in cases for p, q in [(g.rows(one, v), b.rows(one, v))] if p != q]
        check("accents, invalid text, zero bytes and other types", not bad, (len(bad), bad[:4]))
        for c in (g, b):
            c.do("exec", "CREATE TABLE note(title TEXT); INSERT INTO note VALUES ('CAFÉ Ünder'), ('cafe'), (NULL), ('Δοκιμή ΌΛΑ')")
        search = "SELECT title FROM note WHERE instr(tincan_fold(title), tincan_fold(?)) > 0"
        for q in ("Café ü", "όλα", "CAFE", "none"):
            check(f"a search for {q}", g.rows(search, q) == b.rows(search, q), (g.rows(search, q), b.rows(search, q)))


source = folder("relay")
go_run("relay", source)
same_library()
values()
folds()
readonly(source)
refused(source)
killed(source)
turns(source)
backups(source)
print(f"sqlite: {checks - failures}/{checks} match")
sys.exit(1 if failures else 0)
