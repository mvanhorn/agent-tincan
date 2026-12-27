#!/bin/sh
# Compares a tincan program with the Go program from this checkout.
#
#   contract/run.sh             the upgrade path to a two-program release, Go
#                               with itself, then Go with an altered copy that
#                               every suite must reject. OLD=<path> starts the
#                               upgrades from that program, not a build of v0.36.0
#   contract/run.sh PROGRAM     Go with PROGRAM, both as version VERSION
#
# AREA=<name> runs only what contract/suites/<name> lists, without the upgrade
# path. Each line there is a suite, NAME for contract/NAME_contract.py, and the
# cases of it that are the area's when it is shared.
set -eu
cd "$(dirname "$0")/.."
areas=${AREA:-$(ls contract/suites)}
for a in $areas; do
	[ -f "contract/suites/$a" ] || { echo "contract: no suites for an area $a; there are:" $(ls contract/suites) >&2; exit 2; }
done
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
CGO_ENABLED=0 go build -ldflags "-X main.Version=${VERSION:-0.0.1-dev}" -o "$tmp/tincan-go" ./cmd/tincan
CGO_ENABLED=0 go test -c -o "$tmp/testrelay" ./internal/testrelay

# suites PROGRAM leaves the suites that fail in $failed, the others in $passed,
# each as area/suite, and what they print in $tmp/log.
suites() {
	failed= passed=
	rm -rf "$tmp/log"
	for a in $areas; do
		# Each has relays, homes and logs of its own, so those of one area
		# run side by side. All areas at once would use up the machine's ports.
		while read -r s cases || [ -n "$s" ]; do
			mkdir -p "$(dirname "$tmp/log/$a/$s")"
			(
				code=0
				# $cases is one word for each case.
				python3 "contract/${s}_contract.py" "$tmp/tincan-go" "$1" "$tmp/testrelay" $cases >"$tmp/log/$a/$s" 2>&1 </dev/null || code=$?
				echo "$code" >"$tmp/log/$a/$s.code"
			) &
		done <"contract/suites/$a"
		wait
		while read -r s cases || [ -n "$s" ]; do
			if [ "$(cat "$tmp/log/$a/$s.code")" = 0 ]; then passed="$passed $a/$s"; else failed="$failed $a/$s"; fi
		done <"contract/suites/$a"
	done
}
show() {
	for s in $failed; do cat "$tmp/log/$s"; done
}

if [ $# -gt 0 ]; then
	suites "$1"
	show
	[ -z "$failed" ] || { echo "contract: $1 differs in:$failed" >&2; exit 1; }
	echo "contract: $1 matches in:$passed"
	exit 0
fi

if [ -z "${AREA:-}" ]; then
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
fi

suites "$tmp/tincan-go"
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
suites "$tmp/altered"
# A suite that could not run has rejected nothing.
for s in $failed; do grep -q FAIL "$tmp/log/$s" || { echo "contract: the $s suite did not finish" >&2; exit 1; }; done
[ -z "$passed" ] || { echo "contract: an altered program was not caught by:$passed" >&2; exit 1; }
echo "contract: every suite rejects an altered program"
