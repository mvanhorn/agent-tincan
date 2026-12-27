# agent-tincan Makefile
#
#   make build   - static build of ./cmd/tincan -> ./tincan
#   make test    - go test -race -timeout 40m ./...
#   make vet     - go vet ./...
#   make lint    - golangci-lint run
#   make spike   - cross-compile the U1 spike binaries into spike/bin/
#   make extension      - package extension/ into dist/tincan-history-extension.zip
#   make extension-test - node --test for the extension's worker code
#   make store   - Chrome Web Store upload zip (no manifest "key") in
#                  dist/tincan-history-extension-store.zip, with its sha256
#   make dist    - every release asset in dist/: tincan_<os>_<arch> for the
#                  six release targets (.exe on Windows), checksums.txt, and
#                  the extension zip
#   make sign-mac     - codesign dist/tincan_darwin_* with the Developer ID
#                       identity (hardened runtime, timestamp), then rewrite
#                       checksums.txt
#   make notarize-mac - submit each signed dist/tincan_darwin_* to Apple's
#                       notary service and wait for the verdict
#   make release-mac  - mac-app + dist MACAPP=1 + sign-mac + notarize-mac, checksums regenerated
#                       after signing
#   make release VERSION=x.y.z NOTES=<file> - the whole release: checks, local
#                       tag, dist, sign, notarize, verified checksums, store
#                       zip, then push the tag, the GitHub release and the
#                       Chrome Web Store upload. DRY_RUN=1 prints the steps.

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//')
LDFLAGS := -X main.Version=$(VERSION)

.PHONY: build test vet lint contract blood blood-sqlite blood-sqlite-source blood-test sqlite-driver sqlite-contract shared-driver shared-contract blood-linux spike extension extension-test store dist checksums sign-mac notarize-mac release-mac release mac-app macapp-zip-check

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o tincan ./cmd/tincan

test:
	go test -race -timeout 40m ./...

vet:
	go vet ./...

lint:
	golangci-lint run

spike:
	mkdir -p spike/bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o spike/bin/spike-relay-linux-amd64 ./spike/relay
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o spike/bin/spike-relay-linux-arm64 ./spike/relay
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o spike/bin/spike-poller-linux-amd64 ./spike/poller
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o spike/bin/spike-poller-linux-arm64 ./spike/poller
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o spike/bin/spike-poller-darwin-arm64 ./spike/poller

# The zip holds only what Chrome loads; tests and package.json stay out.
EXTENSION_FILES := manifest.json background.js ops.js send.js options.html options.js icon16.png icon48.png icon128.png

extension:
	mkdir -p dist
	rm -f dist/tincan-history-extension.zip
	cd extension && zip -X -q ../dist/tincan-history-extension.zip $(EXTENSION_FILES)

# The Web Store rejects a manifest with a "key" (the store assigns the id),
# so the store zip carries a copy of the manifest without it;
# extension/manifest.json and the release zip keep the key, so the
# unpacked install keeps its fixed id.
STORE_ZIP ?= dist/tincan-history-extension-store.zip

store:
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for f in $(EXTENSION_FILES); do cp "extension/$$f" "$$tmp/$$f"; done; \
	node -e 'const fs=require("fs");const f=process.argv[1];const m=JSON.parse(fs.readFileSync(f,"utf8"));delete m.key;fs.writeFileSync(f,JSON.stringify(m,null,2)+"\n")' "$$tmp/manifest.json"; \
	mkdir -p "$$(dirname "$(STORE_ZIP)")"; out=$$(cd "$$(dirname "$(STORE_ZIP)")" && pwd)/$$(basename "$(STORE_ZIP)"); \
	rm -f "$$out"; (cd "$$tmp" && zip -X -q "$$out" $(EXTENSION_FILES)); \
	shasum -a 256 "$(STORE_ZIP)"

extension-test:
	node --test 'extension/test/*.test.js'

# Release targets: the raw binaries the release page and the relay's --dist
# directory carry, stripped (-s -w) like the published releases.
# checksums.txt covers the binaries and unpacked extension zip.
RELEASE_TARGETS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64

# MACAPP=1 builds the darwin binaries with the Agent Tincan.app zip that
# `make mac-app` wrote (build tag macapp); release sets it when signing.
dist: extension
	@if [ "$(MACAPP)" = 1 ]; then $(MAKE) -s macapp-zip-check; fi
	mkdir -p dist
	rm -f dist/tincan_* dist/tincan-blood_* dist/checksums.txt
	for t in $(RELEASE_TARGETS); do \
		tags=; if [ "$(MACAPP)" = 1 ] && [ "$${t%/*}" = darwin ]; then tags="-tags macapp"; fi; \
		ext=; if [ "$${t%/*}" = windows ]; then ext=.exe; fi; \
		CGO_ENABLED=0 GOOS=$${t%/*} GOARCH=$${t#*/} go build $$tags -ldflags "-s -w $(LDFLAGS)" -o dist/tincan_$${t%/*}_$${t#*/}$$ext ./cmd/tincan || exit 1; \
	done
	$(MAKE) checksums

# blood builds the client written in Blood for this machine into
# dist/tincan-blood_<os>_<arch>. BLOOD names the compiler; package.blood's
# lock file pins its packages.
BLOOD ?= blood
BLOOD_PLATFORM = $(shell go env GOOS)_$(shell go env GOARCH)

blood:
	$(MAKE) blood-sqlite
	mkdir -p dist
	@set -e; cp blood/build.blood dist/.build.blood; trap 'mv dist/.build.blood blood/build.blood' EXIT; \
	printf 'namespace tincan\n\nconst VERSION: str = "%s"\nconst PLATFORM: str = "%s"\n' "$(VERSION)" "$(BLOOD_PLATFORM)" > blood/build.blood; \
	(cd blood && BLOOD_CPU=generic $(BLOOD) build -o ../dist/tincan-blood_$(BLOOD_PLATFORM))

# blood-sqlite builds the official SQLite library, with blood/sqlite/readonly.c
# beside it, which every build and test in blood/ links. It is the version the
# Go program uses (modernc.org/sqlite in go.mod), and SQLite's release page
# lists the SHA3-256 of its sqlite3.c.
# LIKE_DOESNT_MATCH_BLOBS is there because Go's build has it.
SQLITE_YEAR := 2026
SQLITE_VERSION := 3530400
SQLITE_SHA256 := 0e9483900e92cd5de8fd48d16bf9200145a61f7fd5be542a5ac81d8a9516eb9c
SQLITE_NAME := sqlite-autoconf-$(SQLITE_VERSION)
SQLITE_SOURCE := dist/sqlite/$(SQLITE_NAME)/sqlite3.c
SQLITE_FLAGS := -O2 -fPIC -DSQLITE_ENABLE_FTS5 -DSQLITE_LIKE_DOESNT_MATCH_BLOBS -DSQLITE_OMIT_LOAD_EXTENSION
ifeq ($(shell uname -s),Darwin)
SQLITE_FLAGS += -mmacosx-version-min=15.0
else
# DISABLE_LFS keeps SQLite off fcntl64, which needs glibc 2.28. It is for
# 32-bit systems: file offsets have 64 bits on these either way.
SQLITE_FLAGS += -DSQLITE_DISABLE_LFS -include blood/sqlite/linux.h
endif
# One for each system, so a Linux container and its Mac can share a checkout.
SQLITE_LIB := dist/sqlite/$(shell uname -s)-$(shell uname -m)-$(SQLITE_VERSION).a

$(SQLITE_SOURCE):
	mkdir -p dist/sqlite
	curl -fsSL -o dist/sqlite/$(SQLITE_NAME).tar.gz https://sqlite.org/$(SQLITE_YEAR)/$(SQLITE_NAME).tar.gz
	echo "$(SQLITE_SHA256)  dist/sqlite/$(SQLITE_NAME).tar.gz" | shasum -a 256 -c -
	tar -xzmf dist/sqlite/$(SQLITE_NAME).tar.gz -C dist/sqlite

$(SQLITE_LIB:.a=.o): $(SQLITE_SOURCE) blood/sqlite/linux.h Makefile
	clang $(SQLITE_FLAGS) -c -o $@ $(SQLITE_SOURCE)

$(SQLITE_LIB): $(SQLITE_LIB:.a=.o) blood/sqlite/readonly.c
	clang $(SQLITE_FLAGS) -Wall -Wextra -Wno-unused-parameter -I$(dir $(SQLITE_SOURCE)) -c -o $(@:.a=-readonly.o) blood/sqlite/readonly.c
	rm -f $@
	ar rcs $@ $(@:.a=.o) $(@:.a=-readonly.o)

blood-sqlite-source: $(SQLITE_SOURCE)

blood-sqlite: $(SQLITE_LIB)
	mkdir -p blood/sqlite/build
	cp $(SQLITE_LIB) blood/sqlite/build/libtincansqlite.a

blood-test: blood-sqlite
	cd blood && $(BLOOD) test

# sqlite-contract compares Blood's SQLite adapter with the Go program's. Blood
# gives C access only to a package's own main, so the test program is a package
# of its own with a copy of the adapter.
SQLITE_DRIVER := dist/sqlite/driver

sqlite-driver: blood-sqlite
	rm -rf $(SQLITE_DRIVER)
	mkdir -p $(SQLITE_DRIVER)
	cp contract/sqlite_driver/*.blood $(SQLITE_DRIVER)/
	cp -R blood/sqlite $(SQLITE_DRIVER)/sqlite
	cd $(SQLITE_DRIVER) && BLOOD_CPU=generic $(BLOOD) build -o driver

sqlite-contract: sqlite-driver
	CGO_ENABLED=0 go test -c -o dist/sqlite/go.test ./contract
	python3 contract/sqlite_contract.py dist/sqlite/go.test $(SQLITE_DRIVER)/driver

# shared-contract compares the helpers several parts of the Blood program use
# (blood/policy and its neighbours) with the Go program's packages. The test
# program is the whole of blood/ with a main of its own, for the same reason.
SHARED_DRIVER := dist/shared/driver

shared-driver: blood-sqlite
	rm -rf $(SHARED_DRIVER)
	mkdir -p $(SHARED_DRIVER)
	cp -R blood/. $(SHARED_DRIVER)/
	mkdir $(SHARED_DRIVER)/jobs
	cp contract/shared_driver/*.blood $(SHARED_DRIVER)/jobs/
	sed -e 's/"tincan"/"driver"/' -e 's/"tincan\.main"/"driver.main"/' blood/package.blood >$(SHARED_DRIVER)/package.blood
	cd $(SHARED_DRIVER) && BLOOD_CPU=generic $(BLOOD) build -o driver

shared-contract: shared-driver
	CGO_ENABLED=0 go test -c -o dist/shared/go.test ./contract
	CGO_ENABLED=0 go test -c -o dist/shared/services.test ./internal/cli
	CGO_ENABLED=0 go build -o dist/shared/tincan ./cmd/tincan
	python3 contract/shared_contract.py dist/shared $(SHARED_DRIVER)/driver

# blood-linux puts the Linux Blood clients of VERSION in dist/, and the Mac one
# when this machine cannot build it. They are built
# and tested by the blood workflow on GitHub, from RELEASE_BRANCH, which must
# be at HEAD. A failed call to GitHub is tried again: it only gives up after 20 in
# a row while waiting (ten minutes), or 5 for one download.
BLOOD_FETCH = linux_amd64 linux_arm64 $(if $(filter darwin_arm64,$(BLOOD_PLATFORM)),,darwin_arm64)

blood-linux:
	@set -e; \
	head=$$(git rev-parse HEAD); \
	request=$$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n'); \
	gh workflow run blood.yml --repo "$(RELEASE_REPO)" --ref "$(RELEASE_BRANCH)" -f version="$(VERSION)" -f request="$$request"; \
	run=; for i in 1 2 3 4 5 6 7 8 9 10 11 12; do \
		sleep 5; \
		run=$$(gh run list --repo "$(RELEASE_REPO)" --workflow blood.yml --event workflow_dispatch --commit "$$head" --json databaseId,displayTitle --jq ".[] | select(.displayTitle == \"blood $(VERSION) $$request\") | .databaseId") || run=; \
		[ -z "$$run" ] || break; \
	done; \
	[ -n "$$run" ] || { echo "make blood-linux: no workflow run for $$head; is $(RELEASE_BRANCH) at HEAD?" >&2; exit 1; }; \
	echo "waiting for https://github.com/$(RELEASE_REPO)/actions/runs/$$run"; \
	missed=0; while :; do \
		if state=$$(gh run view "$$run" --repo "$(RELEASE_REPO)" --json status,conclusion --jq '.status + " " + .conclusion'); then \
			missed=0; \
			case "$$state" in \
			"completed success") break ;; \
			"completed "*) echo "make blood-linux: the run ended with $${state#completed }" >&2; exit 1 ;; \
			esac; \
		else \
			missed=$$((missed + 1)); \
			[ "$$missed" -lt 20 ] || { echo "make blood-linux: GitHub did not answer 20 times in a row" >&2; exit 1; }; \
		fi; \
		sleep 30; \
	done; \
	mkdir -p dist; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for p in $(BLOOD_FETCH); do \
		rm -f "dist/tincan-blood_$$p"; \
		missed=0; while :; do \
			into="$$tmp/$$p.$$missed"; mkdir "$$into"; \
			! gh run download "$$run" --repo "$(RELEASE_REPO)" --name "tincan-blood_$$p-$(VERSION)" --dir "$$into" || break; \
			missed=$$((missed + 1)); \
			[ "$$missed" -lt 5 ] || { echo "make blood-linux: could not download tincan-blood_$$p" >&2; exit 1; }; \
			sleep 10; \
		done; \
		mv "$$into/tincan-blood_$$p" dist/; \
		chmod +x "dist/tincan-blood_$$p"; \
	done

# contract compares tincan programs through the suites in contract/: Go with
# itself, or with PROGRAM=<path>.
contract:
	contract/run.sh $(PROGRAM)

macapp-zip-check:
	@[ -f "$(MACAPP_ZIP)" ] || { echo "make dist: MACAPP=1 needs $(MACAPP_ZIP); run make mac-app first" >&2; exit 1; }

checksums:
	cd dist && shasum -a 256 $$(ls | grep -E '^tincan(-blood)?_') tincan-history-extension.zip > checksums.txt

# macOS signing and notarization (optional; make dist works without a
# certificate). Signing changes the binaries' bytes, so sign-mac rewrites
# checksums.txt. Bare Mach-O binaries cannot be stapled: notarize-mac zips
# each one for submission, and Gatekeeper finds the ticket online at first
# launch. One-time notarytool setup:
#   xcrun notarytool store-credentials <profile> --apple-id <id> --team-id <team>
TINCAN_SIGN_IDENTITY ?= Developer ID Application: Matthew Charles Van Horn (NM8VT393AR)
TINCAN_NOTARY_PROFILE ?= AgentNotesNotary

sign-mac:
	@set -e; ls dist/tincan_darwin_* >/dev/null 2>&1 || { echo "make sign-mac: no dist/tincan_darwin_* binaries; run make dist first" >&2; exit 1; }; \
	security find-identity -v -p codesigning | grep -qF "$(TINCAN_SIGN_IDENTITY)" || { echo "make sign-mac: codesign identity not found: $(TINCAN_SIGN_IDENTITY) (set TINCAN_SIGN_IDENTITY)" >&2; exit 1; }; \
	for f in $$(ls dist/tincan_darwin_* dist/tincan-blood_darwin_* 2>/dev/null); do \
		echo "signing $$f"; \
		id=; case "$$f" in *-blood_*) id="--identifier com.agenttincan.tincan";; esac; \
		codesign --force --options runtime --timestamp $$id --sign "$(TINCAN_SIGN_IDENTITY)" "$$f"; \
		codesign --verify --strict --verbose=2 "$$f"; \
	done
	$(MAKE) checksums

notarize-mac:
	@set -e; ls dist/tincan_darwin_* >/dev/null 2>&1 || { echo "make notarize-mac: no dist/tincan_darwin_* binaries; run make dist sign-mac first" >&2; exit 1; }; \
	tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for f in $$(ls dist/tincan_darwin_* dist/tincan-blood_darwin_* 2>/dev/null); do \
		codesign -dv "$$f" 2>&1 | grep -q 'flags=.*runtime' || { echo "make notarize-mac: $$f is not signed with the hardened runtime; run make sign-mac" >&2; exit 1; }; \
		zip="$$tmp/$$(basename "$$f").zip"; \
		ditto -c -k --keepParent "$$f" "$$zip"; \
		echo "notarizing $$f (waiting for Apple)"; \
		xcrun notarytool submit "$$zip" --keychain-profile "$(TINCAN_NOTARY_PROFILE)" --wait --output-format json > "$$tmp/result.json" || { cat "$$tmp/result.json" >&2; exit 1; }; \
		cat "$$tmp/result.json"; echo; \
		grep -q '"status": *"Accepted"' "$$tmp/result.json" || { echo "make notarize-mac: $$f was not accepted; see xcrun notarytool log <id> --keychain-profile $(TINCAN_NOTARY_PROFILE)" >&2; exit 1; }; \
		codesign -dvv "$$f" 2>&1 | grep -E 'Authority=Developer ID Application|TeamIdentifier'; \
		spctl -a -vv -t install "$$f" 2>&1 | grep -q 'source=Notarized Developer ID' && echo "$$f: Gatekeeper source=Notarized Developer ID" || \
			echo "make notarize-mac: warning: spctl does not report $$f as notarized yet (the ticket can take a few minutes to propagate)" >&2; \
	done

# mac-app builds Agent Tincan.app, the bundle every tincan LaunchAgent starts
# through so macOS lists it in Login Items as "Agent Tincan" instead of the
# signer's name. It holds only cmd/agent-tincan-app (universal), Info.plist
# and the icon; it is signed, notarized and stapled, then zipped to
# internal/macapp/embedded/AgentTincan.zip, which `-tags macapp` builds of
# tincan embed. MACAPP_NOTARIZE=0 skips notarization for local testing.
MACAPP_DIR := dist/macapp
MACAPP_ICON ?= site/icon-192.png
MACAPP_NOTARIZE ?= 1
MACAPP_ZIP := internal/macapp/embedded/AgentTincan.zip

mac-app:
	@set -e; \
	app="$(MACAPP_DIR)/Agent Tincan.app"; \
	rm -rf "$(MACAPP_DIR)"; mkdir -p "$$app/Contents/MacOS" "$$app/Contents/Resources"; \
	for a in arm64 amd64; do \
		CGO_ENABLED=0 GOOS=darwin GOARCH=$$a go build -trimpath -ldflags "-s -w" -o "$(MACAPP_DIR)/agent-tincan_$$a" ./cmd/agent-tincan-app; \
	done; \
	lipo -create -output "$$app/Contents/MacOS/agent-tincan" "$(MACAPP_DIR)/agent-tincan_arm64" "$(MACAPP_DIR)/agent-tincan_amd64"; \
	sed 's/__VERSION__/$(VERSION)/' internal/macapp/Info.plist.tmpl > "$$app/Contents/Info.plist"; \
	plutil -lint "$$app/Contents/Info.plist" >/dev/null; \
	iconset="$(MACAPP_DIR)/AppIcon.iconset"; mkdir -p "$$iconset"; \
	for s in 16 32 128 256 512; do \
		sips -z $$s $$s "$(MACAPP_ICON)" --out "$$iconset/icon_$${s}x$${s}.png" >/dev/null; \
		d=$$((s * 2)); sips -z $$d $$d "$(MACAPP_ICON)" --out "$$iconset/icon_$${s}x$${s}@2x.png" >/dev/null; \
	done; \
	iconutil -c icns -o "$$app/Contents/Resources/AppIcon.icns" "$$iconset"; \
	security find-identity -v -p codesigning | grep -qF "$(TINCAN_SIGN_IDENTITY)" || { echo "make mac-app: codesign identity not found: $(TINCAN_SIGN_IDENTITY) (set TINCAN_SIGN_IDENTITY)" >&2; exit 1; }; \
	codesign --force --options runtime --timestamp --sign "$(TINCAN_SIGN_IDENTITY)" "$$app/Contents/MacOS/agent-tincan"; \
	codesign --force --options runtime --timestamp --sign "$(TINCAN_SIGN_IDENTITY)" "$$app"; \
	codesign --verify --strict --verbose=2 "$$app"; \
	if [ "$(MACAPP_NOTARIZE)" != 0 ]; then \
		zip="$(MACAPP_DIR)/notarize.zip"; ditto -c -k --keepParent "$$app" "$$zip"; \
		echo "notarizing $$app (waiting for Apple)"; \
		xcrun notarytool submit "$$zip" --keychain-profile "$(TINCAN_NOTARY_PROFILE)" --wait --output-format json > "$(MACAPP_DIR)/result.json" || { cat "$(MACAPP_DIR)/result.json" >&2; exit 1; }; \
		grep -q '"status": *"Accepted"' "$(MACAPP_DIR)/result.json" || { cat "$(MACAPP_DIR)/result.json" >&2; echo "make mac-app: the app was not accepted" >&2; exit 1; }; \
		xcrun stapler staple "$$app"; \
		xcrun stapler validate "$$app"; \
	fi; \
	mkdir -p "$$(dirname $(MACAPP_ZIP))"; rm -f "$(MACAPP_ZIP)"; \
	ditto -c -k --norsrc --noextattr --keepParent "$$app" "$(MACAPP_ZIP)"; \
	if unzip -Z1 "$(MACAPP_ZIP)" | grep -qE '(^|/)(\._|__MACOSX)'; then echo "make mac-app: $(MACAPP_ZIP) holds AppleDouble entries, which would break the app's seal when unpacked" >&2; exit 1; fi; \
	echo "make mac-app: wrote $(MACAPP_ZIP)"

release-mac:
	$(MAKE) mac-app
	$(MAKE) dist MACAPP=1
	$(MAKE) sign-mac notarize-mac
	$(MAKE) checksums
	cd dist && shasum -a 256 -c checksums.txt

# make release VERSION=x.y.z NOTES=<file> runs the whole release from a clean
# checkout of the remote's main. Nothing public happens until every asset is
# built, signed, notarized and verified: the tag is created locally first
# (and deleted again if a later step fails before the push), then pushed,
# then the GitHub release and the Chrome Web Store upload follow. The store
# upload is skipped, not failed, when extension/manifest.json is not newer
# than the store's version. DRY_RUN=1 runs the read-only checks, reports any
# that would stop the release, prints every step without running it, and
# exits non-zero when a check failed.
#
#   RELEASE_REMOTE  where the tag goes and main is compared (default origin;
#                   a URL works)
#   RELEASE_BRANCH  HEAD must equal this branch on RELEASE_REMOTE (default
#                   main; empty skips the check)
#   RELEASE_REPO    the GitHub repo for gh release create
#   SIGN=0          skip sign-mac and notarize-mac (no Mac certificate)
#   CWS=0           skip the Chrome Web Store upload
#   WITH_BLOOD=0    release the Go programs only
#   RELEASE_TINCAN  how to run the release tools (default go run ./cmd/tincan)
RELEASE_REMOTE ?= origin
RELEASE_BRANCH ?= main
RELEASE_REPO ?= mvanhorn/agent-tincan
RELEASE_TINCAN ?= go run ./cmd/tincan
RELEASE_ASSETS := dist/checksums.txt dist/tincan-history-extension.zip dist/tincan_darwin_amd64 dist/tincan_darwin_arm64 dist/tincan_linux_amd64 dist/tincan_linux_arm64 dist/tincan_windows_amd64.exe dist/tincan_windows_arm64.exe
BLOOD_ASSETS := dist/tincan-blood_darwin_arm64 dist/tincan-blood_linux_amd64 dist/tincan-blood_linux_arm64
SIGN ?= 1
CWS ?= 1
WITH_BLOOD ?= 1
DRY_RUN ?=

release:
	@set -e; \
	dry='$(filter-out 0,$(DRY_RUN))'; \
	if [ "$(origin VERSION)" != "command line" ]; then echo "make release: VERSION=x.y.z is required" >&2; exit 1; fi; \
	v='$(VERSION)'; \
	echo "$$v" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$$' || { echo "make release: VERSION must be x.y.z or x.y.z-pre, without a leading v (got $$v)" >&2; exit 1; }; \
	tag="v$$v"; \
	blocked=; \
	fail() { if [ -n "$$dry" ]; then blocked=1; echo "make release: dry run, the release would stop here: $$*" >&2; else echo "make release: $$*" >&2; exit 1; fi; }; \
	run() { echo "+ $$*"; if [ -z "$$dry" ]; then "$$@"; fi; }; \
	[ -n "$(NOTES)" ] || fail "NOTES=<file> is required (the release notes)"; \
	[ -z "$(NOTES)" ] || [ -f "$(NOTES)" ] || fail "notes file $(NOTES) does not exist"; \
	[ -z "$$(git status --porcelain)" ] || fail "the working tree is not clean"; \
	if [ -n "$(RELEASE_BRANCH)" ]; then \
		remote_head=$$(git ls-remote "$(RELEASE_REMOTE)" "refs/heads/$(RELEASE_BRANCH)" | cut -f1); \
		[ "$$(git rev-parse HEAD)" = "$$remote_head" ] || fail "HEAD is not $(RELEASE_BRANCH) on $(RELEASE_REMOTE) ($${remote_head:-unreadable}); check it out, or set RELEASE_BRANCH= to release this commit"; \
	fi; \
	if git rev-parse -q --verify "refs/tags/$$tag" >/dev/null; then fail "tag $$tag already exists locally"; fi; \
	remote_tag=$$(git ls-remote --tags "$(RELEASE_REMOTE)" "refs/tags/$$tag") || fail "cannot read the tags on $(RELEASE_REMOTE)"; \
	[ -z "$$remote_tag" ] || fail "tag $$tag already exists on $(RELEASE_REMOTE)"; \
	if [ -z "$$dry" ]; then command -v gh >/dev/null || fail "gh is not on PATH"; fi; \
	pre=; case "$$v" in *-*) pre=--prerelease;; esac; \
	pushed=; \
	cleanup() { if [ -z "$$dry" ] && [ -z "$$pushed" ] && git rev-parse -q --verify "refs/tags/$$tag" >/dev/null; then echo "make release: stopped before the tag was pushed; deleting the local tag $$tag" >&2; git tag -d "$$tag" >/dev/null; fi; }; \
	trap cleanup EXIT; \
	run git tag -a "$$tag" -m "$$tag"; \
	if [ "$(SIGN)" != 0 ]; then run $(MAKE) mac-app VERSION=$$v; run $(MAKE) dist VERSION=$$v MACAPP=1; else run $(MAKE) dist VERSION=$$v; fi; \
	assets='$(RELEASE_ASSETS)'; \
	if [ "$(WITH_BLOOD)" != 0 ]; then run $(MAKE) blood blood-linux VERSION=$$v; assets="$$assets $(BLOOD_ASSETS)"; fi; \
	if [ "$(SIGN)" != 0 ]; then run $(MAKE) sign-mac notarize-mac VERSION=$$v; fi; \
	run $(MAKE) checksums; \
	run sh -c 'cd dist && shasum -a 256 -c checksums.txt'; \
	run $(MAKE) store; \
	if [ "$(CWS)" != 0 ]; then run $(RELEASE_TINCAN) release-tools cws-upload --dry-run $(STORE_ZIP); fi; \
	if [ -z "$$dry" ]; then for f in $$assets; do [ -f "$$f" ] || fail "$$f was not built, so the tag was not pushed"; done; fi; \
	run git push "$(RELEASE_REMOTE)" "refs/tags/$$tag"; \
	pushed=1; \
	run gh release create "$$tag" --repo "$(RELEASE_REPO)" --verify-tag --title "$$tag" --notes-file "$(NOTES)" $$pre $$assets; \
	if [ "$(CWS)" != 0 ]; then run $(RELEASE_TINCAN) release-tools cws-upload --publish $(STORE_ZIP); fi; \
	if [ -z "$$dry" ]; then echo "make release: released $$tag"; \
	elif [ -n "$$blocked" ]; then echo "make release: dry run; nothing was run, and a check above would stop the release" >&2; exit 1; \
	else echo "make release: dry run; nothing was run"; fi
