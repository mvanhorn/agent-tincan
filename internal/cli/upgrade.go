package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
)

func upgradeCmd() *cobra.Command {
	var relayURL string
	var check, force bool
	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Replace this tincan binary with the release the relay serves",
		Long: `Download the tincan build for this platform from the relay (tincan relay
--dist), verify its sha256 against the relay's manifest, and replace the
running binary. Agents without GitHub access update this way.

The new binary is written next to the old one and renamed over it, so the old
file is never modified in place. Windows will not replace a running exe, so
there the old one is first renamed to tincan.old-<timestamp>, and later runs
delete it once nothing holds it open. Long-running tincan processes (wait or listen
loops, MCP servers) keep running the old build until they are restarted; the
output names each running tincan mcp on the old build and how its app
reloads it.

A client newer than the relay's release is left in place, since installing
the relay's build would downgrade it; pass --force to install it anyway.

A release can also carry the client written in Blood. Where that runs, it is
installed as tincan, with the Go program beside it as tincan-go for the
commands Blood does not handle yet; set TINCAN_ENGINE=go to have Go handle
everything. Both are checked before either is replaced, and the programs they
replace are kept as tincan.previous and tincan-go.previous.

With --check, only report the current and available versions.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, _ := client.LoadConfig()
			if relayURL != "" {
				cfg.Relay = relayURL
			}
			if cfg.Relay == "" {
				return errors.New("no relay configured: pass --relay http://tincan-relay or join first")
			}
			r, err := client.NewRelayFor(cfg)
			if err != nil {
				return err
			}
			exe, err := os.Executable()
			if err != nil {
				return fmt.Errorf("find the running tincan binary: %w", err)
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return fmt.Errorf("resolve the running tincan binary: %w", err)
			}
			return upgrade(cmd.Context(), r, exe, check, force, cmd.OutOrStdout())
		},
	}
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL (default: saved config)")
	cmd.Flags().BoolVar(&check, "check", false, "only report the current and available versions; change nothing")
	cmd.Flags().BoolVar(&force, "force", false, "install the relay's build even when it is older than this one")
	return cmd
}

// upgrade replaces the binary at exe with the relay's build for this
// platform. The binary is untouched unless the download matches the
// manifest's sha256. check reports without writing anything. A relay
// release older than this client is not installed unless force is set.
func upgrade(ctx context.Context, r *client.Relay, exe string, check, force bool, out io.Writer) error {
	m, err := r.Dist(ctx)
	if err != nil {
		if client.IsStatus(err, 404) {
			return fmt.Errorf("the relay does not serve upgrades; its operator must start tincan relay with --dist <dir>: %w", err)
		}
		return err
	}
	name := releaseAsset(runtime.GOOS, runtime.GOARCH)
	want := m.SHA256Of(name)
	available := m.Version
	if available == "" {
		available = "unknown version"
	}
	if want == "" {
		return fmt.Errorf("the relay has no %s build (release %s); ask the relay operator to add %s to its dist directory", name, available, name)
	}
	if !check {
		// Held from the first look at what is installed until it is
		// replaced, so another upgrade cannot change it in between.
		unlock, err := lockInstallDir(filepath.Dir(exe))
		if err != nil {
			return err
		}
		defer unlock()
	}
	have, err := fileSHA256(exe)
	if err != nil {
		return fmt.Errorf("read the running tincan binary: %w", err)
	}
	blood := m.SHA256Of(bloodAsset(runtime.GOOS, runtime.GOARCH))
	if p, ok := installAt(exe); ok && (p.pair || blood != "") {
		rel := release{version: m.Version, goAsset: name, goWant: want, blood: bloodAsset(runtime.GOOS, runtime.GOARCH), bloodWant: blood}
		return upgradePrograms(ctx, r, p, rel, check, force, out)
	}
	current := newestVersion(ctx, Version, exe)
	if have == want {
		fmt.Fprintf(out, "tincan %s is up to date (matches the relay's %s build of %s).\n", current, name, available)
		return nil
	}
	if !force && client.Ahead(current, m.Version) {
		fmt.Fprintf(out, "tincan %s at %s is newer than the relay's release %s; not replacing it with the older build.\n%s\nTo install the relay's %s anyway, run tincan upgrade --force.\n",
			current, exe, strings.TrimPrefix(m.Version, "v"), relayBehindAdvice(current), strings.TrimPrefix(m.Version, "v"))
		return nil
	}
	if check {
		if client.Ahead(current, m.Version) {
			fmt.Fprintf(out, "tincan %s at %s is newer than the relay's release %s; installing it would downgrade.\n%s\n", current, exe, strings.TrimPrefix(m.Version, "v"), relayBehindAdvice(current))
			return nil
		}
		if client.Newer(m.Version, current) {
			fmt.Fprintf(out, "A newer tincan release is available: %s.\n", m.Version)
		}
		fmt.Fprintf(out, "Current: tincan %s at %s\nAvailable from the relay: %s (%s)\nRun tincan upgrade to install it.\n", current, exe, available, name)
		return nil
	}

	tmp, err := stageDist(ctx, r, name, want, exe)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // gone once it is renamed into place
	if err := replaceBinary(runtime.GOOS, tmp, exe); err != nil {
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	fmt.Fprintf(out, "Upgraded %s from tincan %s to %s.\n", exe, current, available)
	afterUpgrade(exe, available, out)
	return nil
}

// stageDist downloads the release file name next to exe, checks it against
// want and flushes it to disk, so a crash cannot leave a program pointing at
// a partly written file. It returns the staged file's path.
func stageDist(ctx context.Context, r *client.Relay, name, want, exe string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".tincan-upgrade-*")
	if err != nil {
		return "", fmt.Errorf("write next to %s: %w", exe, err)
	}
	staged := false
	defer func() {
		if !staged {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	h := sha256.New()
	if err := r.DownloadDist(ctx, name, io.MultiWriter(tmp, h)); err != nil {
		return "", fmt.Errorf("download %s: %w", name, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("checksum mismatch for %s: got sha256 %s, the relay's manifest says %s; %s was not changed", name, got, want, exe)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	staged = true
	return tmp.Name(), nil
}

// afterUpgrade moves services and wake scripts to the new build at exe and
// says what else must restart.
func afterUpgrade(exe, available string, out io.Writer) {
	msg, err := postUpgradeRefresh(exe)
	fmt.Fprint(out, msg)
	if err != nil {
		fmt.Fprintf(out, "tincan services refresh did not finish (%v); run it again to update the macOS services.\n", err)
	}
	wmsg, werr := postUpgradeWakeRefresh(exe)
	fmt.Fprint(out, wmsg)
	if werr != nil {
		fmt.Fprintf(out, "updating the installed wake scripts did not finish (%v); run tincan listen install --wake <wake> again for each listener.\n", werr)
	}
	fmt.Fprint(out, reloadAdvice(mcpserver.ReadLaunches(mcpserver.LaunchDir(client.ConfigPath())), available, mcpserver.LaunchRunning))
}

// releaseAsset names the release binary for a platform.
func releaseAsset(goos, goarch string) string {
	name := "tincan_" + goos + "_" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// oldBinaryPrefix starts the name of a binary moved aside on Windows.
const oldBinaryPrefix = "tincan.old-"

// replaceBinary moves the new file at tmp to exe. Rename gives the path a new
// inode: overwriting a signed binary in place gets it killed on macOS.
//
// Windows refuses that rename while exe runs, but lets a running exe be
// renamed, so exe first moves to a name of its own. The name is unique
// because a running tincan mcp can hold an earlier one open.
func replaceBinary(goos, tmp, exe string) error {
	if goos != "windows" {
		return os.Rename(tmp, exe)
	}
	aside := oldBinaryPath(filepath.Dir(exe))
	if err := os.Rename(exe, aside); err != nil {
		return err
	}
	if err := os.Rename(tmp, exe); err != nil {
		if rerr := os.Rename(aside, exe); rerr != nil {
			return fmt.Errorf("%w; the old binary is now %s (%v)", err, aside, rerr)
		}
		return err
	}
	return nil
}

// oldBinaryPath picks an unused tincan.old-<timestamp> name in dir.
func oldBinaryPath(dir string) string {
	for t := time.Now().UnixNano(); ; t++ {
		p := filepath.Join(dir, oldBinaryPrefix+strconv.FormatInt(t, 10))
		if _, err := os.Lstat(p); err != nil {
			return p
		}
	}
}

// removeOldBinaries deletes the moved-aside binaries in dir that it can. One
// still running or held open stays until a later run.
func removeOldBinaries(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), oldBinaryPrefix) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// RemoveOldBinaries clears what earlier upgrades moved aside on Windows. It
// runs on every start and never fails the command.
func RemoveOldBinaries() {
	if runtime.GOOS != "windows" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return
	}
	removeOldBinaries(filepath.Dir(exe))
}

// postUpgradeRefresh runs the new binary's services refresh on macOS, so the
// LaunchAgents start through the new build's Agent Tincan.app and restart on
// the new binary. Tests replace it.
var postUpgradeRefresh = func(exe string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", nil
	}
	out, err := exec.Command(exe, "services", "refresh", "--restart").CombinedOutput()
	return string(out), err
}

// postUpgradeWakeRefresh runs the new binary's wake-script refresh, since
// only the new binary carries the new release's scripts. It updates the
// scripts installed by tincan listen install that nobody edited and names
// the ones it left. Machines with no installed listener skip it. Tests
// replace it.
var postUpgradeWakeRefresh = func(exe string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || len(listenServiceFiles(home, runtime.GOOS)) == 0 {
		return "", nil
	}
	out, err := exec.Command(exe, "listen", "refresh").CombinedOutput()
	return string(out), err
}

// relayBehindAdvice says how to bring a relay up to clientVersion. A bare
// tincan relay-upgrade installs the relay's own dist release, which is the
// older one, so the release is fetched from GitHub by tag.
func relayBehindAdvice(clientVersion string) string {
	return fmt.Sprintf("To upgrade the relay, ask the owner to run `tincan relay-upgrade --from-github v%s` from an admin device.", strings.TrimPrefix(clientVersion, "v"))
}

// reloadAdvice tells the agent how to get its long-running tincan processes
// onto the new build. Each app reloads tincan mcp its own way, so running
// servers on another build are named with their app's step; with none
// recorded, the step for every app is listed.
func reloadAdvice(ls []mcpserver.Launch, newVersion string, running func(mcpserver.Launch) bool) string {
	var b strings.Builder
	b.WriteString("Restart any long-running tincan processes (tincan wait or listen loops, tincan mcp servers) so they run the new build.\n")
	newVersion = strings.TrimPrefix(newVersion, "v")
	var stale []string
	for _, l := range ls {
		if !l.Ended.IsZero() || l.Version == "" || strings.TrimPrefix(l.Version, "v") == newVersion || !running(l) {
			continue
		}
		who := l.Client
		if who == "" {
			who = "an app"
		}
		kind := mcpserver.HostKind(l.Client)
		stale = append(stale, fmt.Sprintf("  %s (pid %d, tincan %s): %s\n", who, l.PID, l.Version, mcpserver.ReloadStep(kind)))
	}
	if len(stale) > 0 {
		b.WriteString("These tincan mcp servers still run the build they started with:\n")
		for _, s := range stale {
			b.WriteString(s)
		}
		return b.String()
	}
	b.WriteString("To reload tincan mcp in an app:\n")
	for _, kind := range []string{mcpserver.HostClaudeCode, mcpserver.HostCodex, mcpserver.HostCursor, mcpserver.HostGeneric} {
		fmt.Fprintf(&b, "  %s: %s\n", hostLabel(kind), mcpserver.ReloadStep(kind))
	}
	return b.String()
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
