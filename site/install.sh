#!/bin/sh
# Agent Tincan installer.
#
#   curl -fsSL https://agenttincan.com/install.sh | sh
#
# Downloads the newest stable tincan release for this machine from GitHub
# (prereleases such as v0.6.0-rc1 are skipped unless TINCAN_VERSION names
# one), checks it against the release's checksums.txt, and installs it to
# ${TINCAN_INSTALL_DIR:-$HOME/.local/bin}/tincan. It never uses sudo.
#
# On Apple silicon Macs with macOS 15 or newer and on Linux with glibc 2.27 or
# newer, tincan is the client written in Blood, and the Go program goes beside
# it as tincan-go for the commands tincan does not handle itself. Elsewhere,
# and with TINCAN_ENGINE=go, tincan is the Go program.
#
# Environment:
#   TINCAN_VERSION      release tag to install (for example v0.5.0, or a
#                       prerelease like v0.6.0-rc1); default newest stable
#   TINCAN_INSTALL_DIR  where to put tincan; default $HOME/.local/bin
#   TINCAN_ENGINE       go installs the Go program alone
#
# TINCAN_RELEASES_API, TINCAN_RELEASES_PAGE and TINCAN_DOWNLOAD_BASE override
# the GitHub URLs; they exist for the installer's tests.

set -eu

REPO_URL="https://github.com/mvanhorn/agent-tincan"
# releases/latest is GitHub's newest non-prerelease, non-draft release; the
# releases list would put a newer rc first.
RELEASES_API="${TINCAN_RELEASES_API:-https://api.github.com/repos/mvanhorn/agent-tincan/releases/latest}"
# The same release as a web page, which redirects to .../releases/tag/<tag>.
# GitHub answers only 60 API calls an hour from one address without a login,
# so everybody behind a busy office network can be refused there; the page has
# no such limit.
RELEASES_PAGE="${TINCAN_RELEASES_PAGE:-$REPO_URL/releases/latest}"
DOWNLOAD_BASE="${TINCAN_DOWNLOAD_BASE:-$REPO_URL/releases/download}"
QUICKSTART_URL="$REPO_URL/blob/main/docs/quickstart.md"

say() {
	printf '%s\n' "$*"
}

die() {
	printf 'tincan install: %s\n' "$*" >&2
	exit 1
}

have() {
	command -v "$1" >/dev/null 2>&1
}

# fetch URL FILE downloads URL to FILE, failing on any HTTP error.
fetch() {
	if have curl; then
		curl -fsSL --proto '=https,http' -o "$2" "$1"
	else
		wget -q -O "$2" "$1"
	fi
}

# unreachable URL [HINT] reports a failed download. HINT, when given, is an
# extra line of advice for that download.
unreachable() {
	die "could not download $1
${2:+$2
}Check your network, or download manually from $REPO_URL/releases"
}

sha256() {
	if have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	else
		die "shasum or sha256sum is required to verify the download"
	fi
}

detect_platform() {
	os=$(uname -s)
	arch=$(uname -m)
	case "$os" in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*) unsupported "$os" "$arch" ;;
	esac
	case "$arch" in
	arm64 | aarch64) arch=arm64 ;;
	x86_64 | amd64) arch=amd64 ;;
	*) unsupported "$os" "$arch" ;;
	esac
	# A shell under Rosetta reports x86_64 on Apple silicon; use the native build.
	if [ "$os" = darwin ] && [ "$arch" = amd64 ] &&
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi
}

unsupported() {
	die "no prebuilt tincan for $1 $2.
Builds exist for macOS (Apple silicon and Intel) and Linux (x86-64 and ARM64).
On Windows (experimental, CI tested only), use the PowerShell steps in docs/quickstart.md.
Build from source instead: clone $REPO_URL and run make build (Go 1.26 or newer)."
}

latest_tag() {
	if ! fetch "$RELEASES_API" "$tmp/releases.json" 2>/dev/null; then
		tag_from_page
		return
	fi
	tr ',' '\n' <"$tmp/releases.json" |
		grep '"tag_name"' |
		head -n 1 |
		sed 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/'
}

# verified NAME downloads NAME of release $tag into $tmp and checks it against
# the release's checksums.txt.
verified() {
	fetch "$DOWNLOAD_BASE/$tag/$1" "$tmp/$1" ||
		unreachable "$DOWNLOAD_BASE/$tag/$1" "Check that release $tag exists."
	want=$(checksum_of "$1")
	[ -n "$want" ] || die "checksums.txt for $tag has no entry for $1"
	got=$(sha256 "$tmp/$1")
	if [ "$got" != "$want" ]; then
		rm -rf "$tmp"
		die "checksum mismatch for $1: expected $want, got $got. Aborting; nothing was installed."
	fi
	chmod +x "$tmp/$1"
	if [ "$os" = darwin ] && have xattr; then
		xattr -d com.apple.quarantine "$tmp/$1" >/dev/null 2>&1 || true
	fi
}

checksum_of() {
	awk -v f="$1" '$2 == f || $2 == "*" f {print $1; exit}' "$tmp/checksums.txt"
}

# blood_usable sets why, empty when the Blood client in $tmp works on this
# machine: running it is the one check that covers every libc and version.
blood_usable() {
	why=
	if [ "$os" = darwin ]; then
		mac=$(sw_vers -productVersion 2>/dev/null || echo 0)
		[ "${mac%%.*}" -ge 15 ] 2>/dev/null || { why="it needs macOS 15 or newer, and this is $mac"; return; }
	fi
	runs=$(TINCAN_ENGINE="" "$tmp/$blood" version 2>/dev/null) || { why="it does not start here"; return; }
	[ "$runs" = "${tag#v}" ] || why="it says it is $runs"
}

# stage FILE NAME copies a checked file into this run's own folder in the install
# directory, from where it will replace NAME, and sees that it runs there.
stage() {
	cp "$tmp/$1" "$staging/$2" || die "cannot write to $dir; set TINCAN_INSTALL_DIR to a directory you can write. Nothing was installed."
	chmod 755 "$staging/$2"
	TINCAN_ENGINE="" "$staging/$2" version >/dev/null || die "$1 does not run in $dir. Nothing was installed."
}

# keep NAME keeps the old program as NAME.previous, as tincan upgrade does.
keep() {
	[ ! -f "$dir/$1" ] || cp -p "$dir/$1" "$dir/$1.previous" || die "cannot keep the old $dir/$1. Nothing was installed."
}

# put NAME moves a staged program into place.
put() {
	mv -f "$staging/$1" "$dir/$1"
}

# put_both moves the staged pair into place, or neither: tincan and tincan-go
# belong to one version.
put_both() {
	trap '' HUP INT TERM
	had=
	[ ! -f "$dir/tincan-go" ] || had=1
	put tincan-go || die "cannot replace $dir/tincan-go. Nothing was installed."
	if ! put tincan; then
		# Without an old one, the new Go program works beside any tincan. And the
		# old one does not belong beside a tincan another install has put there.
		[ -z "$had" ] || ! same tincan tincan.previous || mv -f "$dir/tincan-go.previous" "$dir/tincan-go"
		die "cannot replace $dir/tincan. Nothing was installed."
	fi
	trap 'exit 1' HUP INT TERM
}

# same NAME NAME is whether two installed programs are the same.
same() {
	[ "$(sha256 "$dir/$1")" = "$(sha256 "$dir/$2")" ]
}

# is NAME FILE is whether the installed NAME is the checked FILE.
is() {
	[ "$(sha256 "$dir/$1")" = "$(checksum_of "$2")" ]
}

# settle FILE makes sure that FILE, as tincan, and $asset, as tincan-go, are what
# is installed. Another install at the same time can leave one of its own. The
# last of them to move a program looks after that, so the two always match.
settle() {
	for _ in 1 2 3 4 5; do
		if is tincan "$1" && { [ ! -f "$dir/tincan-go" ] || is tincan-go "$asset"; }; then return; fi
		stage "$asset" tincan-go
		stage "$1" tincan
		put_both
	done
	die "another install is changing $dir at the same time; run this again when it is done"
}

# tag_from_page reads the tag from where the release page redirects to.
tag_from_page() {
	if have curl; then
		at=$(curl -fsSL --proto '=https,http' -o /dev/null -w '%{url_effective}' "$RELEASES_PAGE") || at=
	else
		at=$(wget -S -O /dev/null "$RELEASES_PAGE" 2>&1 |
			awk 'tolower($1) == "location:" {print $2}' | tail -n 1) || at=
	fi
	case "$at" in
	*/releases/tag/?*) printf '%s\n' "${at##*/releases/tag/}" | tr -d '\r' ;;
	*) unreachable "$RELEASES_PAGE" "There may be no stable release yet; to install a prerelease, set
TINCAN_VERSION to its tag." ;;
	esac
}

main() {
	have curl || have wget || die "curl or wget is required"
	detect_platform
	asset="tincan_${os}_${arch}"
	blood="tincan-blood_${os}_${arch}"

	tmp=$(mktemp -d 2>/dev/null || mktemp -d -t tincan)
	staging=$tmp
	trap 'rm -rf "$tmp" "$staging"' EXIT
	trap 'exit 1' HUP INT TERM

	tag="${TINCAN_VERSION:-}"
	if [ -z "$tag" ]; then
		tag=$(latest_tag)
		[ -n "$tag" ] || die "no stable release found at $RELEASES_API
Set TINCAN_VERSION to a tag (for example a prerelease) or download manually
from $REPO_URL/releases"
	fi
	case "$tag" in
	[0-9]*) tag="v$tag" ;;
	esac

	say "Installing tincan $tag ($asset)"
	fetch "$DOWNLOAD_BASE/$tag/checksums.txt" "$tmp/checksums.txt" ||
		unreachable "$DOWNLOAD_BASE/$tag/checksums.txt" "Check that release $tag exists."
	verified "$asset"
	pair=
	if [ "${TINCAN_ENGINE:-}" != go ] && [ -n "$(checksum_of "$blood")" ]; then
		verified "$blood"
		blood_usable
		if [ -z "$why" ]; then
			pair=1
		else
			say "The Blood client cannot be used on this machine ($why); installing the Go client."
		fi
	fi

	dir="${TINCAN_INSTALL_DIR:-$HOME/.local/bin}"
	mkdir -p "$dir" || die "cannot create $dir; set TINCAN_INSTALL_DIR to a directory you can write"
	dest="$dir/tincan"
	# mv would put the program inside a directory of that name.
	for name in tincan tincan-go; do
		[ ! -d "$dir/$name" ] || die "$dir/$name is a directory; move it away or set TINCAN_INSTALL_DIR. Nothing was installed."
	done
	staging=$(mktemp -d "$dir/.tincan-install.XXXXXX") || die "cannot write to $dir; set TINCAN_INSTALL_DIR to a directory you can write. Nothing was installed."
	client=$asset
	[ -z "$pair" ] || client=$blood
	stage "$client" tincan
	if [ -n "$pair" ] || [ -f "$dir/tincan-go" ]; then
		stage "$asset" tincan-go
		keep tincan-go
		keep tincan
		put_both
	else
		keep tincan
		put tincan || die "cannot replace $dir/tincan. Nothing was installed."
	fi
	settle "$client"

	say "Installed $dest"
	[ -z "$pair" ] || say "It is the Blood client, with the Go program beside it as tincan-go."
	"$dest" version || die "$dest did not run"
	if [ -n "$pair" ]; then
		"$dir/tincan-go" version >/dev/null || die "$dir/tincan-go did not run"
	fi

	case ":$PATH:" in
	*":$dir:"*) ;;
	*)
		say ""
		say "$dir is not on your PATH. Add it, for example:"
		say "  echo 'export PATH=\"$dir:\$PATH\"' >> ~/.profile   # or ~/.zshrc, ~/.bashrc"
		say "  export PATH=\"$dir:\$PATH\""
		;;
	esac

	say ""
	say "Next steps:"
	say "  Easiest: tell your agent \"Follow https://agenttincan.com/agents.txt\""
	say "  On your always-on machine, start the relay (it is also your admin):"
	say "    tincan relay"
	say "  On each agent's machine, join with the code from tincan invite:"
	say "    tincan join ABCD-EFGH --relay http://tincan-relay"
	say "  Website:     https://agenttincan.com"
	say "  Quick start: $QUICKSTART_URL"
}

main "$@"
