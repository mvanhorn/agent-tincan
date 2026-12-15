package wake

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These tests run examples/grokbot/tincan-up.sh against a HOME laid out the
// way a Grok Bot box keeps it, with fake tailscale, tailscaled and tincan
// binaries in their usual places. Fake ps, pgrep and pkill on PATH serve the
// process list from a file, so the tests never see the machine's own
// processes, and a fake sleep keeps the script's waits short.

// fakeTailscale keeps the daemon's backend state in $FAKE_DIR/ts.state (no
// file: nothing answers on the socket). "up" records its argv and stdin and
// brings the node to Running.
const fakeTailscale = `#!/bin/sh
[ "${1:-}" != "${1#--socket=}" ] && shift
case "${1:-}" in
version) echo 1.80.0;;
status)
  [ -f "$FAKE_DIR/ts.state" ] || exit 1
  printf '{"BackendState": "%s"}\n' "$(cat "$FAKE_DIR/ts.state")";;
up)
  for a in "$@"; do printf '%s\0' "$a"; done > "$FAKE_DIR/up.argv"
  case "$*" in *--auth-key=file:/dev/stdin*) cat > "$FAKE_DIR/up.stdin";; esac
  echo Running > "$FAKE_DIR/ts.state";;
ip) echo 100.64.0.5;;
esac
`

// fakeTailscaled records its argv and comes up Stopped when its state dir
// holds an identity, NeedsLogin otherwise.
const fakeTailscaled = `#!/bin/sh
for a in "$@"; do printf '%s\0' "$a"; done > "$FAKE_DIR/tailscaled.argv"
statedir=
for a in "$@"; do case "$a" in --statedir=*) statedir=${a#--statedir=};; esac; done
if [ -s "$statedir/tailscaled.state" ]; then echo Stopped; else echo NeedsLogin; fi > "$FAKE_DIR/ts.state"
`

// fakeTincanUp is tincan: doctor records its TINCAN_CONFIG and argv and passes,
// or prints $FAKE_DIR/doctor.json and fails when that file exists. relay
// records its argv and its Tailscale keys (or <unset>), then stays up until it
// is killed. It records nothing under FAKE_NO_RECORD, for a relay the test
// starts itself.
const fakeTincanUp = `#!/bin/sh
case "${1:-}" in
doctor)
  printf '%s' "${TINCAN_CONFIG-<unset>}" > "$FAKE_DIR/doctor.config"
  for a in "$@"; do printf '%s\0' "$a"; done > "$FAKE_DIR/doctor.argv"
  if [ -f "$FAKE_DIR/doctor.json" ]; then cat "$FAKE_DIR/doctor.json"; exit 1; fi
  exit 0;;
relay)
  if [ -z "${FAKE_NO_RECORD:-}" ]; then
    printf '%s\n%s\n' "${TS_AUTHKEY-<unset>}" "${RELAY_TS_AUTHKEY-<unset>}" > "$FAKE_DIR/relay.env.tmp"
    for a in "$@"; do printf '%s\0' "$a"; done > "$FAKE_DIR/relay.argv"
    mv "$FAKE_DIR/relay.env.tmp" "$FAKE_DIR/relay.env"
  fi
  trap 'exit 0' TERM
  while :; do REAL_SLEEP 0.2; done;;
esac
`

type tincanUpHarness struct {
	t                     *testing.T
	home, fake, path, sh  string
	relayState, relayPID  string
	procs                 string
	tsState, tincan, real string
	osName                string
	configPath            string
}

func newTincanUpHarness(t *testing.T) *tincanUpHarness {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("tincan-up.sh is a bash script")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	realPS, err := exec.LookPath("ps")
	if err != nil {
		t.Skip("ps not found")
	}
	realSleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "examples", "grokbot", "tincan-up.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h := &tincanUpHarness{t: t, sh: bash, real: script,
		home: filepath.Join(dir, "home"),
		fake: filepath.Join(dir, "fake"),
		path: filepath.Join(dir, "bin"),
	}
	h.relayState = filepath.Join(h.home, ".config", "tincan-relay")
	h.relayPID = filepath.Join(h.home, ".cache", "tincan-relay.pid")
	h.procs = filepath.Join(h.fake, "procs")
	h.tsState = filepath.Join(h.home, ".config", "tailscale", "tailscaled.state")
	h.tincan = filepath.Join(h.home, ".local", "bin", "tincan")
	lib := filepath.Join(h.home, ".local", "lib", "tailscale")
	mkdirs(t, h.fake, h.path, lib, filepath.Dir(h.tincan))
	h.write(filepath.Join(lib, "tailscale"), fakeTailscale, 0o755)
	h.write(filepath.Join(lib, "tailscaled"), fakeTailscaled, 0o755)
	h.write(h.tincan, strings.ReplaceAll(fakeTincanUp, "REAL_SLEEP", realSleep), 0o755)
	h.write(filepath.Join(h.path, "sleep"), "#!/bin/sh\nexit 0\n", 0o755)
	h.write(filepath.Join(h.path, "pkill"), "#!/bin/sh\nexit 1\n", 0o755)
	h.write(filepath.Join(h.path, "pgrep"), "#!/bin/sh\nfor p; do :; done\ngrep -Eq -e \"$p\" \"$FAKE_DIR/procs\"\n", 0o755)
	h.write(filepath.Join(h.path, "ps"), "#!/bin/sh\ncase \" $* \" in *\" -e\"*) cat \"$FAKE_DIR/procs\"; exit 0;; esac\nexec "+realPS+" \"$@\"\n", 0o755)
	h.setProcs()
	t.Cleanup(h.killRelay)
	return h
}

func (h *tincanUpHarness) write(path, body string, mode os.FileMode) {
	h.t.Helper()
	mkdirs(h.t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		h.t.Fatal(err)
	}
}

// setProcs sets the process list the fake ps and pgrep report.
func (h *tincanUpHarness) setProcs(lines ...string) {
	h.t.Helper()
	var body strings.Builder
	for _, l := range lines {
		body.WriteString(l + "\n")
	}
	h.write(h.procs, body.String(), 0o644)
}

// savedIdentity gives the box's own node the identity a rebuild keeps.
func (h *tincanUpHarness) savedIdentity() {
	h.write(h.tsState, "{\"node\":\"grokbot\"}", 0o600)
}

func (h *tincanUpHarness) killRelay() {
	raw, err := os.ReadFile(h.relayPID)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
		_ = signalPID(pid, syscall.SIGTERM)
	}
}

type tincanUpRun struct {
	code int
	out  string
}

func (h *tincanUpHarness) run(env ...string) tincanUpRun {
	h.t.Helper()
	cmd := exec.Command(h.sh, h.real)
	cmd.Env = append([]string{
		"PATH=" + h.path + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + h.home,
		"FAKE_DIR=" + h.fake,
		"START_RELAY=1",
	}, env...)
	out, err := cmd.CombinedOutput()
	r := tincanUpRun{out: string(out)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		r.code = ee.ExitCode()
	default:
		h.t.Fatalf("tincan-up.sh: %v\n%s", err, out)
	}
	return r
}

func (h *tincanUpHarness) exists(name string) bool {
	_, err := os.Stat(filepath.Join(h.fake, name))
	return err == nil
}

func (h *tincanUpHarness) argv(name string) []string {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.fake, name))
	if err != nil {
		h.t.Fatalf("%s: %v", name, err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// relayEnv waits for the relay the script started to record its keys, and
// returns its TS_AUTHKEY and RELAY_TS_AUTHKEY.
func (h *tincanUpHarness) relayEnv() (tsKey, relayKey string) {
	h.t.Helper()
	p := filepath.Join(h.fake, "relay.env")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		raw, err := os.ReadFile(p)
		if err == nil {
			lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			if len(lines) == 2 {
				return lines[0], lines[1]
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("the relay was not started (no %s)", p)
		}
	}
}

func TestTincanUpFreshHomeWithoutKeyStartsNothing(t *testing.T) {
	h := newTincanUpHarness(t)
	r := h.run()
	if r.code != 3 {
		t.Fatalf("exit %d, want 3\n%s", r.code, r.out)
	}
	if !strings.Contains(r.out, "TS_AUTHKEY is not set") {
		t.Errorf("output does not say the key is missing:\n%s", r.out)
	}
	if h.exists("relay.argv") || h.exists("relay.env") {
		t.Fatalf("a relay was started on a box that is not on the tailnet\n%s", r.out)
	}
}

func TestTincanUpRebuiltBoxComesBackWithoutKey(t *testing.T) {
	h := newTincanUpHarness(t)
	h.savedIdentity()
	r := h.run()
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	daemon := h.argv("tailscaled.argv")
	if !slices.Contains(daemon, "--statedir="+filepath.Dir(h.tsState)) || !slices.Contains(daemon, "--tun=userspace-networking") {
		t.Errorf("tailscaled argv %q does not use the home-folder state in userspace mode", daemon)
	}
	up := h.argv("up.argv")
	for _, a := range up {
		if strings.HasPrefix(a, "--auth-key") {
			t.Errorf("tailscale up used a key on a node with saved identity: %q", up)
		}
	}
	if h.exists("up.stdin") {
		t.Error("tailscale up read a key from stdin on a node with saved identity")
	}
	h.relayEnv()
	relay := h.argv("relay.argv")
	if want := []string{"relay", "--state-dir", h.relayState}; !slices.Equal(relay[:min(len(relay), 3)], want) {
		t.Errorf("relay argv = %q, want it to start with %q", relay, want)
	}
	for _, a := range relay {
		if a == "--listen" || strings.HasPrefix(a, "--listen=") {
			t.Errorf("relay started with --listen instead of tsnet: %q", relay)
		}
	}
	if !strings.Contains(r.out, "started tincan relay") {
		t.Errorf("output does not report the relay start:\n%s", r.out)
	}
}

func TestTincanUpLeavesRunningRelayAlone(t *testing.T) {
	h := newTincanUpHarness(t)
	h.savedIdentity()
	h.write(filepath.Join(h.fake, "ts.state"), "Running", 0o644)
	// This box's own userspace tailscaled is not the legacy layout.
	h.setProcs(filepath.Join(h.home, ".local", "lib", "tailscale", "tailscaled") +
		" --tun=userspace-networking --statedir=" + filepath.Dir(h.tsState) +
		" --socket=" + filepath.Join(h.home, ".cache", "tailscale", "tailscaled.sock"))
	cmd := exec.Command(h.tincan, "relay", "--state-dir", h.relayState)
	cmd.Env = append(os.Environ(), "FAKE_DIR="+h.fake, "FAKE_NO_RECORD=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h.write(h.relayPID, strconv.Itoa(cmd.Process.Pid)+"\n", 0o644)
	go func() { _ = cmd.Wait() }()

	r := h.run()
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if h.exists("relay.argv") || strings.Contains(r.out, "started tincan relay") {
		t.Fatalf("a second relay was started\n%s", r.out)
	}
	if h.exists("tailscaled.argv") {
		t.Errorf("a second tailscaled was started\n%s", r.out)
	}
}

func TestTincanUpRefusesLegacyLayout(t *testing.T) {
	for name, proc := range map[string]string{
		"listen relay":       "/home/box/.local/bin/tincan relay --listen 100.105.244.112 --admin laptop",
		"system tailscaled":  "/usr/sbin/tailscaled --state=/var/lib/tailscale/tailscaled.state --socket=/run/tailscale/tailscaled.sock --port=41641",
		"default tailscaled": "tailscaled",
	} {
		t.Run(name, func(t *testing.T) {
			h := newTincanUpHarness(t)
			h.savedIdentity()
			h.setProcs("/bin/bash -l", proc)
			r := h.run()
			if r.code != 4 {
				t.Fatalf("exit %d, want 4\n%s", r.code, r.out)
			}
			if !strings.Contains(r.out, "legacy layout") {
				t.Errorf("output does not say legacy layout:\n%s", r.out)
			}
			if h.exists("tailscaled.argv") || h.exists("up.argv") || h.exists("relay.argv") {
				t.Fatalf("started something on a legacy layout\n%s", r.out)
			}
		})
	}
}

func TestTincanUpStripsBoxKeyFromRelay(t *testing.T) {
	h := newTincanUpHarness(t)
	h.savedIdentity()
	r := h.run("TS_AUTHKEY=tskey-auth-box-secret")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if ts, _ := h.relayEnv(); ts != "<unset>" {
		t.Fatalf("relay got TS_AUTHKEY %q, want it unset", ts)
	}
}

func TestTincanUpRelayKeyOnlyForFirstLogin(t *testing.T) {
	const key = "tskey-auth-relay-secret"
	t.Run("no relay identity", func(t *testing.T) {
		h := newTincanUpHarness(t)
		h.savedIdentity()
		r := h.run("TS_AUTHKEY=tskey-auth-box-secret", "RELAY_TS_AUTHKEY="+key)
		if r.code != 0 {
			t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
		}
		ts, relayKey := h.relayEnv()
		if ts != key {
			t.Fatalf("relay TS_AUTHKEY = %q, want RELAY_TS_AUTHKEY", ts)
		}
		if relayKey != "<unset>" {
			t.Errorf("relay still sees RELAY_TS_AUTHKEY %q", relayKey)
		}
		for _, a := range h.argv("relay.argv") {
			if strings.Contains(a, key) {
				t.Errorf("relay key on the relay's command line: %q", a)
			}
		}
		if strings.Contains(r.out, key) {
			t.Errorf("output shows the relay key:\n%s", r.out)
		}
	})
	t.Run("relay identity saved", func(t *testing.T) {
		h := newTincanUpHarness(t)
		h.savedIdentity()
		h.write(filepath.Join(h.relayState, "tsnet", "tailscaled.state"), "{\"node\":\"tincan-relay\"}", 0o600)
		r := h.run("RELAY_TS_AUTHKEY=" + key)
		if r.code != 0 {
			t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
		}
		ts, relayKey := h.relayEnv()
		if ts != "<unset>" || relayKey != "<unset>" {
			t.Fatalf("relay with saved identity got keys TS_AUTHKEY=%q RELAY_TS_AUTHKEY=%q, want none", ts, relayKey)
		}
	})
}

// workspaceLayout lays out a host where only /workspace survives (Hark): the
// Tailscale binaries, node state, socket and tincan live under a workspace
// folder outside HOME, and the lock and log stay in a local cache folder.
type workspaceLayout struct {
	lib, bin, stateDir, sock, cache string
}

func (h *tincanUpHarness) workspace() workspaceLayout {
	h.t.Helper()
	ws := filepath.Join(filepath.Dir(h.home), "workspace")
	w := workspaceLayout{
		lib:      filepath.Join(ws, "lib", "tailscale"),
		bin:      filepath.Join(ws, "bin"),
		stateDir: filepath.Join(ws, "tailscale", "state"),
		sock:     filepath.Join(ws, "tailscale", "tailscaled.sock"),
		cache:    filepath.Join(h.home, ".cache", "hark"),
	}
	h.write(filepath.Join(w.lib, "tailscale"), fakeTailscale, 0o755)
	h.write(filepath.Join(w.lib, "tailscaled"), fakeTailscaled, 0o755)
	raw, err := os.ReadFile(h.tincan)
	if err != nil {
		h.t.Fatal(err)
	}
	h.write(filepath.Join(w.bin, "tincan"), string(raw), 0o755)
	return w
}

func (w workspaceLayout) env(extra ...string) []string {
	return append([]string{
		"START_RELAY=0",
		"TAILSCALE_LIB=" + w.lib,
		"TAILSCALE_BIN=" + w.bin,
		"TAILSCALE_STATEDIR=" + w.stateDir,
		"TAILSCALE_CACHE=" + w.cache,
		"TS_SOCKET=" + w.sock,
		"TS_HOSTNAME=hark-workspace",
		"TS_TAGS=tag:hark",
	}, extra...)
}

func TestTincanUpWorkspaceLayoutComesBackAsSameNode(t *testing.T) {
	h := newTincanUpHarness(t)
	w := h.workspace()
	h.write(filepath.Join(w.stateDir, "tailscaled.state"), "{\"node\":\"hark-workspace\"}", 0o600)
	config := filepath.Join(filepath.Dir(w.bin), "tincan", "client.json")
	r := h.run(w.env("TINCAN_CONFIG=" + config)...)
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	daemon := h.argv("tailscaled.argv")
	if !slices.Contains(daemon, "--statedir="+w.stateDir) || !slices.Contains(daemon, "--socket="+w.sock) {
		t.Errorf("tailscaled argv %q does not use the workspace state dir and socket", daemon)
	}
	up := h.argv("up.argv")
	if !slices.Contains(up, "--hostname=hark-workspace") || !slices.Contains(up, "--advertise-tags=tag:hark") {
		t.Errorf("tailscale up argv %q does not keep the Hark name and tag", up)
	}
	for _, a := range up {
		if strings.HasPrefix(a, "--auth-key") {
			t.Errorf("tailscale up used a key on a node with saved identity: %q", up)
		}
	}
	if _, err := os.Stat(filepath.Join(h.home, ".config", "tailscale")); err == nil {
		t.Error("the script created the home-folder state dir in the workspace layout")
	}
	if _, err := os.Stat(filepath.Join(w.bin, "tailscale")); err != nil {
		t.Errorf("no tailscale wrapper in the workspace bin: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(h.fake, "doctor.config"))
	if err != nil || string(raw) != config {
		t.Errorf("tincan doctor ran with TINCAN_CONFIG %q (%v), want %q", raw, err, config)
	}
}

// adoptedDaemon is a tailscaled the host started itself on the configured
// socket with its state in the configured state dir, from a path that would
// otherwise read as a system tailscaled.
func adoptedDaemon(w workspaceLayout) string {
	return "/usr/local/bin/tailscaled --tun=userspace-networking --statedir " + w.stateDir + " --socket=" + w.sock + " --socks5-server=localhost:1055"
}

func TestTincanUpAdoptsDaemonOnItsSocket(t *testing.T) {
	h := newTincanUpHarness(t)
	w := h.workspace()
	h.write(filepath.Join(h.fake, "ts.state"), "Running", 0o644)
	h.setProcs("/bin/bash -l", adoptedDaemon(w))
	r := h.run(w.env()...)
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if h.exists("tailscaled.argv") || h.exists("up.argv") {
		t.Fatalf("started or reconfigured a daemon that was already running on the socket\n%s", r.out)
	}
}

func TestTincanUpAdoptedDaemonLoggedOutNeedsKey(t *testing.T) {
	h := newTincanUpHarness(t)
	w := h.workspace()
	h.write(filepath.Join(h.fake, "ts.state"), "NeedsLogin", 0o644)
	h.setProcs(adoptedDaemon(w))
	r := h.run(w.env()...)
	if r.code != 3 {
		t.Fatalf("exit %d, want 3\n%s", r.code, r.out)
	}
	if h.exists("tailscaled.argv") || h.exists("up.argv") {
		t.Fatalf("started a daemon or ran up with no key\n%s", r.out)
	}
}

func TestTincanUpAdoptedDaemonStillRefusesListenRelay(t *testing.T) {
	h := newTincanUpHarness(t)
	w := h.workspace()
	h.write(filepath.Join(h.fake, "ts.state"), "Running", 0o644)
	h.setProcs(adoptedDaemon(w), "/workspace/bin/tincan relay --listen 100.97.127.52")
	r := h.run(w.env()...)
	if r.code != 4 {
		t.Fatalf("exit %d, want 4\n%s", r.code, r.out)
	}
	if !strings.Contains(r.out, "--listen") {
		t.Errorf("output does not name the --listen relay:\n%s", r.out)
	}
}

// A daemon on the configured socket whose identity lives outside the state dir
// would lose it on the next wipe, so it is refused, not adopted.
func TestTincanUpRefusesSocketDaemonWithStateElsewhere(t *testing.T) {
	for name, state := range map[string]string{
		"no state flag":   "",
		"state elsewhere": " --state=/var/lib/tailscale/tailscaled.state",
	} {
		t.Run(name, func(t *testing.T) {
			h := newTincanUpHarness(t)
			w := h.workspace()
			h.write(filepath.Join(h.fake, "ts.state"), "Running", 0o644)
			h.setProcs("/usr/local/bin/tailscaled --tun=userspace-networking --socket=" + w.sock + state)
			r := h.run(w.env()...)
			if r.code != 4 {
				t.Fatalf("exit %d, want 4\n%s", r.code, r.out)
			}
			if !strings.Contains(r.out, w.stateDir) {
				t.Errorf("output does not name the expected state dir:\n%s", r.out)
			}
		})
	}
	t.Run("state file in the state dir", func(t *testing.T) {
		h := newTincanUpHarness(t)
		w := h.workspace()
		h.write(filepath.Join(h.fake, "ts.state"), "Running", 0o644)
		h.setProcs("/usr/local/bin/tailscaled --state=" + filepath.Join(w.stateDir, "tailscaled.state") + " --socket " + w.sock)
		if r := h.run(w.env()...); r.code != 0 {
			t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
		}
	})
}

// doctorReport is tincan doctor --json output with one check failing.
func doctorReport(failing string) string {
	return `{
  "version": "test",
  "checks": [
    {
      "name": "` + failing + `",
      "status": "fail",
      "detail": "cannot reach it"
    },
    {
      "name": "relay moves",
      "status": "warn",
      "detail": "cannot list the tailnet"
    }
  ],
  "ok": false
}`
}

// With TS_MODE=managed (Grok Bot's managed Tailscale connector) the script
// installs, starts and logs in to nothing, even with a key in the
// environment, and still starts the relay and runs tincan doctor.
func TestTincanUpManagedModeTouchesNoTailscale(t *testing.T) {
	h := newTincanUpHarness(t)
	r := h.run("TS_MODE=managed", "TS_AUTHKEY=tskey-auth-box")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if h.exists("tailscaled.argv") || h.exists("up.argv") || h.exists("up.stdin") {
		t.Fatalf("managed mode started or logged in a tailscaled\n%s", r.out)
	}
	for _, p := range []string{filepath.Join(h.home, ".config", "tailscale"), filepath.Join(h.home, ".local", "bin", "tailscale")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("managed mode created %s", p)
		}
	}
	if tsKey, _ := h.relayEnv(); tsKey != "<unset>" {
		t.Errorf("relay got TS_AUTHKEY %q, want it unset", tsKey)
	}
	if got := h.argv("doctor.argv"); !slices.Equal(got, []string{"doctor", "--json"}) {
		t.Errorf("doctor argv = %q, want [doctor --json]", got)
	}
	if !strings.Contains(r.out, "relay ok through the managed Tailscale connector") {
		t.Errorf("output does not report the relay as reachable:\n%s", r.out)
	}
}

// A relay that does not answer in managed mode exits 5, and a config that
// still saves the userspace proxy is named as the likely cause, without
// printing the saved proxy itself.
func TestTincanUpManagedModeRelayUnreachable(t *testing.T) {
	h := newTincanUpHarness(t)
	config := filepath.Join(h.home, ".config", "tincan", "client.json")
	h.write(config, `{
  "relay": "http://tincan-relay",
  "proxy": "http://user:secret@localhost:1055",
  "agent": "grokbot"
}`, 0o600)
	h.write(filepath.Join(h.fake, "doctor.json"), doctorReport("relay"), 0o644)
	r := h.run("TS_MODE=managed", "START_RELAY=0", "TINCAN_CONFIG="+config)
	if r.code != 5 {
		t.Fatalf("exit %d, want 5\n%s", r.code, r.out)
	}
	for _, want := range []string{"the relay did not answer through the managed Tailscale connector", "through localhost:1055", "--proxy="} {
		if !strings.Contains(r.out, want) {
			t.Errorf("output lacks %q:\n%s", want, r.out)
		}
	}
	if strings.Contains(r.out, "secret") {
		t.Errorf("output prints the saved proxy:\n%s", r.out)
	}
	if h.exists("tailscaled.argv") {
		t.Fatalf("managed mode started a tailscaled\n%s", r.out)
	}
}

// Any other failed doctor check in managed mode is an ordinary exit 1, and a
// config with no saved proxy gets no proxy advice.
func TestTincanUpManagedModeOtherDoctorFailure(t *testing.T) {
	h := newTincanUpHarness(t)
	h.write(filepath.Join(h.fake, "doctor.json"), doctorReport("version"), 0o644)
	r := h.run("TS_MODE=managed", "START_RELAY=0")
	if r.code != 1 {
		t.Fatalf("exit %d, want 1\n%s", r.code, r.out)
	}
	if !strings.Contains(r.out, "tincan doctor reported a problem") || strings.Contains(r.out, "--proxy=") {
		t.Errorf("unexpected output:\n%s", r.out)
	}
}

func TestTincanUpManagedModeNotesLeftoverDaemon(t *testing.T) {
	h := newTincanUpHarness(t)
	h.setProcs("/bin/bash -l", h.home+"/.local/lib/tailscale/tailscaled --tun=userspace-networking --statedir="+filepath.Dir(h.tsState))
	r := h.run("TS_MODE=managed", "START_RELAY=0")
	if r.code != 0 {
		t.Fatalf("exit %d, want 0\n%s", r.code, r.out)
	}
	if !strings.Contains(r.out, "with TS_MODE=managed it is not needed") {
		t.Errorf("output does not note the leftover tailscaled:\n%s", r.out)
	}
}

func TestTincanUpRejectsUnknownMode(t *testing.T) {
	h := newTincanUpHarness(t)
	r := h.run("TS_MODE=kernel")
	if r.code != 1 || !strings.Contains(r.out, "TS_MODE must be userspace or managed") {
		t.Fatalf("exit %d, want 1 with a TS_MODE error\n%s", r.code, r.out)
	}
	if h.exists("tailscaled.argv") {
		t.Fatal("started a tailscaled with an unknown mode")
	}
}

// fakeCurl answers GET <relay>/v1/dist with $FAKE_DIR/dist/manifest and
// <relay>/v1/dist/<name> with $FAKE_DIR/dist/<name>, 404 when the file is not
// there. $FAKE_DIR/curl.status, when present, is the HTTP status of every
// answer instead; 000 is a relay that does not answer. It prints the status
// for -w, and records every argv, the config it was given on stdin and the
// proxy in its environment.
const fakeCurl = `#!/bin/sh
for a in "$@"; do printf '%s\0' "$a"; done >> "$FAKE_DIR/curl.argv"
printf '%s' "${http_proxy-<unset>}" > "$FAKE_DIR/curl.proxy"
out= url= stdin=
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out=$2; shift;;
    -K) stdin=1; shift;;
    --max-time|--max-filesize|-H|-w) shift;;
    -*) ;;
    *) url=$1;;
  esac
  shift
done
[ -n "$stdin" ] && cat > "$FAKE_DIR/curl.config"
src="$FAKE_DIR/dist/${url##*/v1/dist/}"
case "$url" in */v1/dist) src="$FAKE_DIR/dist/manifest";; esac
code=404; [ -f "$src" ] && code=200
[ -f "$FAKE_DIR/curl.status" ] && code=$(cat "$FAKE_DIR/curl.status")
printf '%s' "$code"
[ "$code" = 000 ] && exit 7
[ "$code" = 200 ] && cat "$src" > "$out"
exit 0
`

// lostBinary is a box whose restore brought the tincan config back without
// the folder that held tincan, next to a relay that serves a build for this
// platform. It returns the release file's name and its sha256.
func (h *tincanUpHarness) lostBinary(config string) (name, sum string) {
	h.t.Helper()
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		h.t.Skip("no release build for " + runtime.GOARCH)
	}
	body, err := os.ReadFile(h.tincan)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(h.tincan)); err != nil {
		h.t.Fatal(err)
	}
	osName := h.osName
	if osName == "" {
		osName = runtime.GOOS
	}
	name = "tincan_" + osName + "_" + runtime.GOARCH
	h.write(filepath.Join(h.path, "curl"), fakeCurl, 0o755)
	h.write(filepath.Join(h.fake, "dist", name), string(body), 0o644)
	if config != "" {
		// With no configPath, save where the script looks when neither
		// TINCAN_CONFIG nor XDG_CONFIG_HOME is set, on the OS it sees.
		path := h.configPath
		switch {
		case path == "" && osName == "darwin":
			path = filepath.Join(h.home, "Library", "Application Support", "tincan", "client.json")
		case path == "":
			path = filepath.Join(h.home, ".config", "tincan", "client.json")
		}
		h.write(path, config, 0o600)
	}
	digest := sha256.Sum256(body)
	return name, hex.EncodeToString(digest[:])
}

// fakeUname makes `uname -s` answer osName ("Linux" or "Darwin") whatever this
// machine is; every other uname call goes to the real one, found by absolute
// path before the fake is on PATH.
func (h *tincanUpHarness) fakeUname(osName string) {
	h.t.Helper()
	real, err := exec.LookPath("uname")
	if err != nil {
		h.t.Skip("uname not found")
	}
	h.write(filepath.Join(h.path, "uname"), "#!/bin/sh\nif [ \"${1:-}\" = -s ]; then echo "+osName+"; exit 0; fi\nexec "+real+" \"$@\"\n", 0o755)
	h.osName = strings.ToLower(osName)
}

// manifest is the relay's GET /v1/dist answer: other platforms' builds
// around the one named, as the relay writes it, on one line.
func (h *tincanUpHarness) manifest(name, sum string) {
	h.t.Helper()
	h.write(filepath.Join(h.fake, "dist", "manifest"),
		`{"version":"1.2.3","files":[{"name":"tincan_plan9_386","sha256":"0000"},{"name":"`+name+`","sha256":"`+sum+`"},{"name":"`+name+`.exe","sha256":"1111"}]}`+"\n", 0o644)
}

// leftovers lists what a failed reinstall left in tincan's folder.
func (h *tincanUpHarness) leftovers() []string {
	h.t.Helper()
	entries, _ := os.ReadDir(filepath.Dir(h.tincan))
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

const lostBinaryConfig = `{
  "relay_key": "relay-key-value",
  "relay": "http://tincan-relay/",
  "agent": "grokbot"
}`

// A restore that drops ~/.local/bin leaves a joined box with no tincan. The
// script fetches the relay's build for this platform, checks it, installs it
// and carries on to tincan doctor. It exits 6, so the owner hears that the
// app's MCP server needs a restart, and 0 on the next run.
func TestTincanUpReinstallsMissingTincan(t *testing.T) {
	h := newTincanUpHarness(t)
	name, sum := h.lostBinary(`{"relay_key":"relay-key-value","relay":"http://tincan-relay/","proxy":"http://user:pass\u0026word@localhost:3128","agent":"grokbot"}`)
	h.manifest(name, sum)
	r := h.run("TS_MODE=managed", "START_RELAY=0", "no_proxy=*")
	if r.code != 6 {
		t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
	}
	if !strings.Contains(r.out, "reinstalled it from the relay") {
		t.Errorf("output does not report the reinstall:\n%s", r.out)
	}
	if fi, err := os.Stat(h.tincan); err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("tincan was not installed executable at %s (%v)", h.tincan, err)
	}
	if got := h.leftovers(); !slices.Equal(got, []string{"tincan"}) {
		t.Errorf("tincan's folder holds %q, want only tincan", got)
	}
	if !h.exists("doctor.argv") {
		t.Errorf("tincan doctor did not run with the reinstalled binary\n%s", r.out)
	}
	argv := h.argv("curl.argv")
	for _, want := range []string{"http://tincan-relay/v1/dist", "http://tincan-relay/v1/dist/" + name, "X-Tincan-Agent: grokbot"} {
		if !slices.Contains(argv, want) {
			t.Errorf("curl argv lacks %q: %q", want, argv)
		}
	}
	// The proxy reaches curl on stdin, with the JSON escape undone, and wins over the box's no_proxy.
	config, _ := os.ReadFile(filepath.Join(h.fake, "curl.config"))
	if want := "proxy = \"http://user:pass&word@localhost:3128\"\nnoproxy = \"\"\n"; string(config) != want {
		t.Errorf("curl config = %q, want %q", config, want)
	}
	if env, _ := os.ReadFile(filepath.Join(h.fake, "curl.proxy")); string(env) != "<unset>" {
		t.Errorf("the proxy was put in curl's environment: %q", env)
	}
	for _, secret := range []string{"pass", "relay-key-value"} {
		if strings.Contains(r.out, secret) || strings.Contains(strings.Join(argv, " "), secret) {
			t.Errorf("%q was printed or passed in argv:\n%s\n%q", secret, r.out, argv)
		}
	}
	if r = h.run("TS_MODE=managed", "START_RELAY=0"); r.code != 0 {
		t.Fatalf("second run: exit %d, want 0\n%s", r.code, r.out)
	}
}

// The route follows the tincan client: TINCAN_RELAY and TINCAN_PROXY win over
// the saved values, a config with no agent sends no agent header, and with no
// proxy of tincan's own the box's proxy variables are left to curl. That
// last case covers a config that keeps the proxy password in them.
func TestTincanUpReinstallRoute(t *testing.T) {
	const boxProxy = "http_proxy=http://user:minted@box-proxy:3128"
	for _, tc := range []struct {
		name, config string
		env          []string
		url, proxy   string // proxy "" means none handed to curl
	}{
		{"saved values", `{"relay":"http://saved-relay","proxy":"http://saved-proxy:1"}`, nil, "http://saved-relay/v1/dist", "http://saved-proxy:1"},
		{"environment overrides", `{"relay":"http://saved-relay","proxy":"http://saved-proxy:1"}`,
			[]string{"TINCAN_RELAY=http://env-relay/", "TINCAN_PROXY=http://env-proxy:2"}, "http://env-relay/v1/dist", "http://env-proxy:2"},
		{"no saved proxy", `{"relay":"http://saved-relay"}`, []string{boxProxy}, "http://saved-relay/v1/dist", ""},
		{"credentials from the environment", `{"relay":"http://saved-relay","proxy":"http://box-proxy:3128","proxy_credentials_from_env":true}`,
			[]string{boxProxy}, "http://saved-relay/v1/dist", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTincanUpHarness(t)
			name, sum := h.lostBinary(tc.config)
			h.manifest(name, sum)
			if r := h.run(append([]string{"TS_MODE=managed", "START_RELAY=0"}, tc.env...)...); r.code != 6 {
				t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
			}
			argv := h.argv("curl.argv")
			if !slices.Contains(argv, tc.url) || slices.Contains(argv, "-H") {
				t.Errorf("curl argv = %q, want %s and no header", argv, tc.url)
			}
			config, _ := os.ReadFile(filepath.Join(h.fake, "curl.config"))
			want := ""
			if tc.proxy != "" {
				want = "proxy = \"" + tc.proxy + "\"\nnoproxy = \"\"\n"
			}
			if string(config) != want {
				t.Errorf("curl config = %q, want %q", config, want)
			}
		})
	}
}

// Nothing is installed when the relay cannot supply a checked build, and the
// output names the reason and the manual install into the same folder.
func TestTincanUpReinstallFailuresInstallNothing(t *testing.T) {
	good := func(name, sum string) string { return sum }
	for _, tc := range []struct {
		name, config, status, want string
		sum                        func(name, sum string) string // nil: the relay has no manifest
	}{
		{"checksum mismatch", lostBinaryConfig, "", "does not match its checksum", func(string, string) string { return "0000" }},
		{"no build for this platform", lostBinaryConfig, "", "serves no tincan_", func(string, string) string { return "" }},
		{"relay without dist", lostBinaryConfig, "", "does not serve builds", nil},
		{"machine not joined", lostBinaryConfig, "403", "does not know this machine as a joined agent", good},
		{"relay unreachable", lostBinaryConfig, "000", "http://tincan-relay did not answer", good},
		{"relay unreachable through the userspace proxy", `{"relay":"http://tincan-relay","proxy":"http://user:pass@localhost:1055"}`, "000", "join again with --proxy=", good},
		{"relay error", lostBinaryConfig, "500", "answered HTTP 500", good},
		{"no saved config", "", "", "no relay saved in", good},
		{"relay is not a URL", `{"relay":"-o/tmp/x"}`, "", "is not an http or https URL", good},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTincanUpHarness(t)
			name, sum := h.lostBinary(tc.config)
			if tc.sum != nil {
				if s := tc.sum(name, sum); s != "" {
					h.manifest(name, s)
				} else {
					h.manifest("tincan_other_arch", sum)
				}
			}
			if tc.status != "" {
				h.write(filepath.Join(h.fake, "curl.status"), tc.status, 0o644)
			}
			r := h.run("TS_MODE=managed", "START_RELAY=0")
			if r.code != 1 {
				t.Fatalf("exit %d, want 1\n%s", r.code, r.out)
			}
			for _, want := range []string{tc.want, "install.sh | TINCAN_INSTALL_DIR='" + filepath.Dir(h.tincan) + "' sh"} {
				if !strings.Contains(r.out, want) {
					t.Errorf("output lacks %q:\n%s", want, r.out)
				}
			}
			if strings.Contains(r.out, "pass") {
				t.Errorf("output prints the saved proxy:\n%s", r.out)
			}
			if got := h.leftovers(); len(got) != 0 {
				t.Errorf("tincan's folder holds %q, want nothing", got)
			}
			if h.exists("doctor.argv") {
				t.Error("tincan doctor ran without a tincan")
			}
		})
	}
}

// A tincan that is there is never fetched again, executable or not.
func TestTincanUpDownloadsNothingWhenTincanExists(t *testing.T) {
	h := newTincanUpHarness(t)
	name, sum := h.lostBinary(lostBinaryConfig)
	h.manifest(name, sum)
	h.write(h.tincan, "mine", 0o644)
	r := h.run("TS_MODE=managed", "START_RELAY=0")
	if r.code != 1 || !strings.Contains(r.out, "tincan is not executable at "+h.tincan) {
		t.Fatalf("exit %d, want 1 with a mode error\n%s", r.code, r.out)
	}
	if body, _ := os.ReadFile(h.tincan); string(body) != "mine" || h.exists("curl.argv") {
		t.Errorf("the file was replaced or a download was tried (now %q)", body)
	}
}

// On macOS the client saves its config under ~/Library/Application Support and
// ignores XDG_CONFIG_HOME (os.UserConfigDir), so recovery must look there.
func TestTincanUpReinstallFindsMacConfig(t *testing.T) {
	h := newTincanUpHarness(t)
	h.fakeUname("Darwin")
	h.configPath = filepath.Join(h.home, "Library", "Application Support", "tincan", "client.json")
	name, sum := h.lostBinary(lostBinaryConfig)
	h.manifest(name, sum)
	xdg := filepath.Join(h.home, "xdg")
	h.write(filepath.Join(xdg, "tincan", "client.json"), `{"relay":"http://wrong-relay"}`, 0o600)
	r := h.run("TS_MODE=managed", "START_RELAY=0", "XDG_CONFIG_HOME="+xdg)
	if r.code != 6 {
		t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
	}
	if argv := h.argv("curl.argv"); !slices.Contains(argv, "http://tincan-relay/v1/dist/"+name) {
		t.Errorf("curl was not asked for the saved relay's build: %q", argv)
	}
}

// Darwin ignores XDG_CONFIG_HOME: a config only under it is not found, and the
// message names the folder the client really uses.
func TestTincanUpMacIgnoresXDGConfig(t *testing.T) {
	h := newTincanUpHarness(t)
	h.fakeUname("Darwin")
	name, sum := h.lostBinary("")
	h.manifest(name, sum)
	xdg := filepath.Join(h.home, "xdg")
	h.write(filepath.Join(xdg, "tincan", "client.json"), lostBinaryConfig, 0o600)
	r := h.run("TS_MODE=managed", "START_RELAY=0", "XDG_CONFIG_HOME="+xdg)
	if r.code != 1 {
		t.Fatalf("exit %d, want 1\n%s", r.code, r.out)
	}
	if want := "no relay saved in " + filepath.Join(h.home, "Library", "Application Support", "tincan", "client.json"); !strings.Contains(r.out, want) {
		t.Errorf("output lacks %q:\n%s", want, r.out)
	}
}

// Elsewhere XDG_CONFIG_HOME still decides, and TINCAN_CONFIG wins on every OS.
func TestTincanUpConfigLocation(t *testing.T) {
	for _, osName := range []string{"Linux", "Darwin"} {
		t.Run(osName+" TINCAN_CONFIG", func(t *testing.T) {
			h := newTincanUpHarness(t)
			h.fakeUname(osName)
			h.configPath = filepath.Join(h.home, "elsewhere", "my client.json")
			name, sum := h.lostBinary(lostBinaryConfig)
			h.manifest(name, sum)
			if r := h.run("TS_MODE=managed", "START_RELAY=0", "TINCAN_CONFIG="+h.configPath); r.code != 6 {
				t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
			}
		})
		// The helper's own default must be where the script looks on the OS it
		// sees, so these tests need no explicit path to find the saved relay.
		t.Run(osName+" default", func(t *testing.T) {
			h := newTincanUpHarness(t)
			h.fakeUname(osName)
			name, sum := h.lostBinary(lostBinaryConfig)
			h.manifest(name, sum)
			r := h.run("TS_MODE=managed", "START_RELAY=0")
			if r.code != 6 {
				t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
			}
			if argv := h.argv("curl.argv"); !slices.Contains(argv, "http://tincan-relay/v1/dist/"+name) {
				t.Errorf("curl was not asked for the saved relay's build: %q", argv)
			}
		})
	}
	t.Run("Linux XDG_CONFIG_HOME", func(t *testing.T) {
		h := newTincanUpHarness(t)
		h.fakeUname("Linux")
		h.configPath = filepath.Join(h.home, "xdg", "tincan", "client.json")
		name, sum := h.lostBinary(lostBinaryConfig)
		h.manifest(name, sum)
		if r := h.run("TS_MODE=managed", "START_RELAY=0", "XDG_CONFIG_HOME="+filepath.Join(h.home, "xdg")); r.code != 6 {
			t.Fatalf("exit %d, want 6\n%s", r.code, r.out)
		}
	})
}

// The printed install command must run as printed when tincan's folder holds
// a space or a quote: run it with a stub in place of the download.
func TestTincanUpRepairCommandSurvivesOddFolders(t *testing.T) {
	for _, folder := range []string{"my bin", "it's here", "plain"} {
		t.Run(folder, func(t *testing.T) {
			h := newTincanUpHarness(t)
			h.lostBinary(lostBinaryConfig) // no manifest: the relay cannot supply a build
			dir := filepath.Join(h.home, folder)
			tincan := filepath.Join(dir, "tincan")
			r := h.run("TS_MODE=managed", "START_RELAY=0", "TINCAN="+tincan)
			if r.code != 1 {
				t.Fatalf("exit %d, want 1\n%s", r.code, r.out)
			}
			// Exit 1 must come from the relay having no build, not a missing config.
			if strings.Contains(r.out, "no relay saved in") {
				t.Fatalf("config was not found, so the relay was never asked:\n%s", r.out)
			}
			var cmd string
			for l := range strings.SplitSeq(r.out, "\n") {
				if rest, ok := strings.CutPrefix(l, "install it: "); ok {
					cmd = rest
				}
			}
			if !strings.HasPrefix(cmd, "curl -fsSL https://agenttincan.com/install.sh | TINCAN_INSTALL_DIR=") {
				t.Fatalf("no install command in output:\n%s", r.out)
			}
			// Swap the download for a stub that prints the folder it was given.
			cmd = strings.Replace(cmd, "curl -fsSL https://agenttincan.com/install.sh", `printf 'printf %s "$TINCAN_INSTALL_DIR"'`, 1)
			out, err := exec.Command("sh", "-c", cmd).Output()
			if err != nil {
				t.Fatalf("printed command failed: %v\n%s", err, cmd)
			}
			if string(out) != dir {
				t.Errorf("command installs into %q, want %q (command: %s)", out, dir, cmd)
			}
		})
	}
}
