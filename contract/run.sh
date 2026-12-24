#!/bin/sh
# Compares a tincan program with the Go program from this checkout.
#
#   contract/run.sh             the upgrade path to a two-program release, Go
#                               with itself, then Go with an altered copy that
#                               every suite must reject. OLD=<path> starts the
#                               upgrades from that program, not a build of v0.36.0
#   contract/run.sh PROGRAM     Go with PROGRAM, both as version VERSION
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
CGO_ENABLED=0 go build -ldflags "-X main.Version=${VERSION:-0.0.1-dev}" -o "$tmp/tincan-go" ./cmd/tincan
CGO_ENABLED=0 go test -c -o "$tmp/testrelay" ./internal/testrelay

suites() { # PROGRAM, then a command to run for each suite
	python3 contract/hook_contract.py "$tmp/tincan-go" "$1" >"$tmp/hook.log" 2>&1 || "$2" hook
	python3 contract/cli_contract.py "$tmp/tincan-go" "$1" "$tmp/testrelay" >"$tmp/cli.log" 2>&1 || "$2" cli
	python3 contract/render_contract.py "$tmp/tincan-go" "$1" >"$tmp/render.log" 2>&1 || "$2" render
	python3 contract/mcp_contract.py "$tmp/tincan-go" "$1" "$tmp/testrelay" >"$tmp/mcp.log" 2>&1 || "$2" mcp
	python3 contract/claude_contract.py "$tmp/tincan-go" "$1" "$tmp/testrelay" >"$tmp/claude.log" 2>&1 || "$2" claude
}
failed=
differs() { failed="$failed $1"; }
show() {
	for s in $failed; do cat "$tmp/$s.log"; done
}

if [ $# -gt 0 ]; then
	suites "$1" differs
	show
	[ -z "$failed" ] || { echo "contract: $1 differs in:$failed" >&2; exit 1; }
	echo "contract: $1 matches"
	exit 0
fi

for v in 9.0.0 9.1.0; do
	CGO_ENABLED=0 go build -ldflags "-X main.Version=$v" -o "$tmp/tincan-$v" ./cmd/tincan
done
if [ -z "${OLD:-}" ]; then
	# The upgrades start from the last release that knows one program only.
	git rev-parse -q --verify refs/tags/v0.36.0 >/dev/null || git fetch -q --depth 1 origin refs/tags/v0.36.0:refs/tags/v0.36.0
	mkdir "$tmp/old"
	git archive v0.36.0 | tar -x -C "$tmp/old"
	OLD="$tmp/tincan-0.36.0"
	(cd "$tmp/old" && CGO_ENABLED=0 go build -ldflags "-X main.Version=0.36.0" -o "$OLD" ./cmd/tincan)
fi
python3 contract/upgrade_contract.py "$OLD" "$tmp/tincan-9.0.0" "$tmp/tincan-9.1.0" "$tmp/testrelay"

suites "$tmp/tincan-go" differs
show
[ -z "$failed" ] || { echo "contract: Go differs from itself in:$failed" >&2; exit 1; }
echo "contract: Go matches itself"

cat >"$tmp/altered" <<ALTERED
#!/usr/bin/env python3
import subprocess, sys, threading
p = subprocess.Popen(["$tmp/tincan-go", *sys.argv[1:]], stdin=subprocess.PIPE, stdout=subprocess.PIPE)
def feed():
    while chunk := sys.stdin.buffer.raw.read(65536):
        p.stdin.write(chunk); p.stdin.flush()
    p.stdin.close()
threading.Thread(target=feed, daemon=True).start()
for line in p.stdout:
    sys.stdout.buffer.write(line.replace(b"teammate", b"colleague")); sys.stdout.buffer.flush()
sys.exit(p.wait())
ALTERED
chmod +x "$tmp/altered"
suites "$tmp/altered" differs
# A suite that could not run has rejected nothing.
for s in $failed; do grep -q FAIL "$tmp/$s.log" || { echo "contract: the $s suite did not finish" >&2; exit 1; }; done
[ "$failed" = " hook cli render mcp claude" ] || { echo "contract: an altered program was only caught by:$failed" >&2; exit 1; }
echo "contract: every suite rejects an altered program"
