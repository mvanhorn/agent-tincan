package cli

import (
	"context"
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

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/macapp"
	"github.com/mvanhorn/agent-tincan/internal/selfexe"
)

// bloodAsset names the release file of the client written in Blood, or ""
// where Blood has no build.
func bloodAsset(goos, goarch string) string {
	switch goos + "_" + goarch {
	case "darwin_arm64", "linux_amd64", "linux_arm64":
		return "tincan-blood_" + goos + "_" + goarch
	}
	return ""
}

// programs is where an install keeps tincan and, when it has two programs,
// the Go companion beside it.
type programs struct {
	public, companion string
	pair              bool // both are there
}

// installAt describes the install exe belongs to, whichever of its programs
// exe is. ok is false for a program under another name, which is always a
// single Go program: services and the hand-off find the two by name.
func installAt(exe string) (p programs, ok bool) {
	dir, base := filepath.Dir(exe), filepath.Base(exe)
	if base != selfexe.Public && base != selfexe.Companion {
		return programs{}, false
	}
	p = programs{public: filepath.Join(dir, selfexe.Public), companion: filepath.Join(dir, selfexe.Companion)}
	p.pair = isRegular(p.public) && isRegular(p.companion)
	return p, p.pair || base == selfexe.Public
}

func isRegular(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// programVersion asks the tincan at path for its version. Tests replace it.
var programVersion = func(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	// Without this the off switch would have the companion answer.
	cmd.Env = append(os.Environ(), "TINCAN_ENGINE=")
	raw, err := cmd.Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			// The loader names a missing library or glibc version here.
			if why := strings.TrimSpace(string(exit.Stderr)); why != "" {
				return "", fmt.Errorf("it does not start: %w: %.300q", err, why)
			}
		}
		return "", fmt.Errorf("it does not start: %w", err)
	}
	return strings.TrimPrefix(strings.TrimSpace(string(raw)), "v"), nil
}

// newestVersion is the newest release among this process, on build current,
// and the programs at paths. An upgrade that ran meanwhile, or that moved
// only one of two programs, can leave a newer one on disk. A program that
// does not say its version does not count.
func newestVersion(ctx context.Context, current string, paths ...string) string {
	newest := strings.TrimPrefix(current, "v")
	for _, path := range paths {
		v, err := programVersion(ctx, path)
		if err != nil || !isRelease(v) {
			continue
		}
		if !isRelease(newest) || client.Ahead(v, newest) {
			newest = v
		}
	}
	return newest
}

// isRelease reports whether v is a release build, not a development one.
func isRelease(v string) bool { return client.AtLeast(v, "0.0.0") }

// paths are the programs of p that exist.
func (p programs) paths() []string {
	if p.pair {
		return []string{p.public, p.companion}
	}
	return []string{p.public}
}

// start reports whether every program at paths runs.
func start(ctx context.Context, paths []string) bool {
	for _, path := range paths {
		if _, err := programVersion(ctx, path); err != nil {
			return false
		}
	}
	return true
}

// bloodUsable reports why the Blood client at path cannot take the place of
// the tincan at public: it does not start here (an older glibc, or musl),
// macOS is older than it supports, it is not the named release, or the Mac
// app that starts tincan's services accepts the current program and would
// refuse this one.
func bloodUsable(ctx context.Context, path, public, version string) error {
	if runtime.GOOS == "darwin" {
		mac, err := macOSVersion(ctx)
		if err != nil {
			return fmt.Errorf("read the macOS version: %w", err)
		}
		major, _, _ := strings.Cut(mac, ".")
		if n, err := strconv.Atoi(major); err != nil || n < 15 {
			return fmt.Errorf("it needs macOS 15 or newer, and this is %s", mac)
		}
		if verifySigned(public) == nil {
			if err := verifySigned(path); err != nil {
				return fmt.Errorf("the app that starts tincan's services would refuse it: %w", err)
			}
		}
	}
	got, err := programVersion(ctx, path)
	if err != nil {
		return err
	}
	if want := strings.TrimPrefix(version, "v"); got != want {
		return fmt.Errorf("it says it is %q, not %s", got, want)
	}
	return nil
}

// macOSVersion is this Mac's system version. Tests replace it.
var macOSVersion = func(ctx context.Context) (string, error) {
	raw, err := exec.CommandContext(ctx, "/usr/bin/sw_vers", "-productVersion").Output()
	return strings.TrimSpace(string(raw)), err
}

// verifySigned is the launcher app's own check. Tests replace it.
var verifySigned = macapp.VerifyTincan

// stager puts a checked copy of a release file next to the programs it will
// replace and returns its path.
type stager func(name, want string) (string, error)

// release is what an upgrade installs: the Go program and, when it has one,
// the Blood client, each with its checksum.
type release struct {
	version          string
	goAsset, goWant  string
	blood, bloodWant string // "" when the release has no Blood client here
}

// installed is what install did.
type installed struct {
	blood     bool  // tincan is now the Blood client
	skipped   error // why the release's Blood client was not used
	unchanged bool  // the install already had the only program it can use
}

// install replaces the programs of p with rel, all or none. With a usable
// Blood client that is the pair; otherwise it is the Go program, under both
// names if the install already has two. force replaces even programs that
// already match. The caller holds the install directory's lock.
func (p programs) install(ctx context.Context, rel release, force bool, stage stager) (o installed, err error) {
	bloodTmp := ""
	if rel.bloodWant != "" {
		if bloodTmp, err = stage(rel.blood, rel.bloodWant); err != nil {
			return o, err
		}
		defer os.Remove(bloodTmp) // gone once it is renamed into place
		o.skipped = bloodUsable(ctx, bloodTmp, p.public, rel.version)
		o.blood = o.skipped == nil
	}
	if !o.blood && !force && p.isGo(ctx, rel) {
		o.unchanged = true
		return o, nil
	}
	goTmp, err := stage(rel.goAsset, rel.goWant)
	if err != nil {
		return o, err
	}
	defer os.Remove(goTmp)
	if o.blood {
		// Companion first: until tincan is replaced, the old one still
		// handles every command or hands it to a newer companion.
		return o, replaceAll([]stagedFile{{goTmp, p.companion}, {bloodTmp, p.public}})
	}
	files := []stagedFile{{goTmp, p.public}}
	if isRegular(p.companion) {
		// Sessions already running the Blood client still need a companion.
		// tincan goes first: the Go program works beside any companion, but
		// a Blood client may not work with an older one.
		second, err := copyBeside(goTmp)
		if err != nil {
			return o, err
		}
		defer os.Remove(second)
		files = append(files, stagedFile{second, p.companion})
	}
	return o, replaceAll(files)
}

// current reports whether the programs of p already are rel and work here.
func (p programs) current(ctx context.Context, rel release) bool {
	if rel.bloodWant != "" && hasSHA256(p.public, rel.bloodWant) {
		return hasSHA256(p.companion, rel.goWant) && start(ctx, []string{p.companion}) && bloodUsable(ctx, p.public, p.public, rel.version) == nil
	}
	return rel.bloodWant == "" && p.isGo(ctx, rel)
}

// isGo reports whether every program of p is rel's Go program and starts.
func (p programs) isGo(ctx context.Context, rel release) bool {
	for _, path := range p.paths() {
		if !hasSHA256(path, rel.goWant) {
			return false
		}
	}
	return start(ctx, p.paths())
}

// upgradePrograms is upgrade for an install that has, or can have, the Blood
// client. The caller holds the install directory's lock unless check is set.
func upgradePrograms(ctx context.Context, r *client.Relay, p programs, rel release, check, force bool, out io.Writer) error {
	available := strings.TrimPrefix(rel.version, "v")
	if available == "" {
		available = "unknown version"
	}
	installed := newestVersion(ctx, Version, p.paths()...)
	files := rel.goAsset
	if rel.bloodWant != "" {
		files = rel.blood + " where it runs, and " + rel.goAsset
	}
	if !force && p.current(ctx, rel) {
		fmt.Fprintf(out, "tincan %s is up to date (matches the relay's build of %s: %s).\n", installed, available, files)
		return nil
	}
	if ahead := client.Ahead(installed, rel.version); ahead && check {
		fmt.Fprintf(out, "tincan %s at %s is newer than the relay's release %s; installing it would downgrade.\n%s\n", installed, p.public, available, relayBehindAdvice(installed))
		return nil
	} else if ahead && !force {
		fmt.Fprintf(out, "tincan %s at %s is newer than the relay's release %s; not replacing it with the older build.\n%s\nTo install the relay's %s anyway, run tincan upgrade --force.\n",
			installed, p.public, available, relayBehindAdvice(installed), available)
		return nil
	}
	if check {
		if client.Newer(rel.version, installed) {
			fmt.Fprintf(out, "A newer tincan release is available: %s.\n", rel.version)
		}
		fmt.Fprintf(out, "Current: tincan %s at %s\nAvailable from the relay: %s (%s)\nRun tincan upgrade to install it.\n", installed, p.public, available, files)
		return nil
	}
	o, err := p.install(ctx, rel, force, func(name, want string) (string, error) {
		return stageDist(ctx, r, name, want, p.public)
	})
	if o.skipped != nil {
		fmt.Fprintf(out, "The Blood client cannot be used on this machine (%v); using the Go client.\n", o.skipped)
	}
	if err != nil {
		return err
	}
	if o.unchanged {
		fmt.Fprintf(out, "tincan %s is up to date (matches the relay's %s build of %s).\n", installed, rel.goAsset, available)
		return nil
	}
	what := "the Go client"
	if o.blood {
		what = "the Blood client, with the Go program beside it as " + selfexe.Companion
	}
	fmt.Fprintf(out, "Upgraded %s from tincan %s to %s: %s.\n", p.public, installed, available, what)
	afterUpgrade(p.public, available, out)
	return nil
}

// stagedFile is a checked file and the program it replaces.
type stagedFile struct{ tmp, dst string }

// replaceAll renames every staged file into place, or none: a failure puts
// back what was there. Each program replaced is kept as <name>.previous. The
// caller holds the install directory's lock.
func replaceAll(files []stagedFile) error {
	type replaced struct {
		dst string
		had bool // dst existed before
	}
	var done []replaced
	restore := func(cause error) error {
		for _, f := range done {
			var err error
			if f.had {
				err = os.Rename(f.dst+previousSuffix, f.dst)
			} else {
				err = os.Remove(f.dst)
			}
			if err != nil {
				cause = fmt.Errorf("%w; putting back %s also failed: %v", cause, f.dst, err)
			}
		}
		return cause
	}
	for _, f := range files {
		previous := f.dst + previousSuffix
		_, err := os.Lstat(f.dst)
		had := err == nil
		if had {
			err = keepBackup(f.dst, previous)
		} else if err = os.Remove(previous); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
		if err != nil {
			return restore(fmt.Errorf("keep the old program as %s: %w", previous, err))
		}
		if err := renameProgram(f.tmp, f.dst); err != nil {
			return restore(fmt.Errorf("replace %s: %w", f.dst, err))
		}
		done = append(done, replaced{f.dst, had})
	}
	return nil
}

const previousSuffix = ".previous"

// renameProgram moves one staged program into place. A var so tests can make
// a move fail.
var renameProgram = os.Rename

// copyBeside gives a staged file a second name next to it.
func copyBeside(path string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tincan-upgrade-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	tmp.Close()
	if err := keepBackup(path, name); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

func hasSHA256(path, want string) bool {
	got, err := fileSHA256(path)
	return err == nil && got == want
}

// engineCheck says which program answers tincan when two are installed. ok
// is false for an install of the Go program alone.
func engineCheck(ctx context.Context, exe string) (c check, ok bool) {
	p, _ := installAt(exe)
	if exe == "" || !p.pair {
		return check{}, false
	}
	if os.Getenv("TINCAN_ENGINE") == "go" {
		return check{"engine", "warn", "TINCAN_ENGINE=go: the Go program handles every command", "Unset TINCAN_ENGINE to use the Blood client again."}, true
	}
	got, err := programVersion(ctx, p.public)
	if err != nil {
		err = fmt.Errorf("%s: %w", p.public, err)
	} else if other, oerr := programVersion(ctx, p.companion); oerr != nil {
		err = fmt.Errorf("%s: %w", p.companion, oerr)
	} else if other != got {
		err = fmt.Errorf("they are tincan %s and %s", got, other)
	}
	if err != nil {
		return check{"engine", "fail", fmt.Sprintf("%s and %s do not belong together: %v", p.public, p.companion, err), "Run " + exe + " upgrade --force to install both again."}, true
	}
	return check{"engine", "ok", fmt.Sprintf("%s and %s are both tincan %s", p.public, p.companion, got), ""}, true
}
