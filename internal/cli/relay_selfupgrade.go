package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/pflag"
)

// latestReleaseURL is GitHub's newest stable release of this project.
// releases/latest skips prereleases and drafts. Tests replace it.
var latestReleaseURL = "https://api.github.com/repos/mvanhorn/agent-tincan/releases/latest"

// applySelfUpgrade is tincan relay install --self-upgrade: it sets --dist to
// <state-dir>/dist and --release-url to this project's releases, keeping
// either one the operator gave, and creates the dist folder. The service
// then carries the same explicit flags an operator could write by hand.
func applySelfUpgrade(fs *pflag.FlagSet, stateDir string) error {
	// The state folder holds every message, so a missing one is made 0700,
	// as the relay itself makes it, before a dist folder that may sit in it.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if !fs.Changed("dist") {
		if err := fs.Set("dist", filepath.Join(stateDir, "dist")); err != nil {
			return err
		}
	}
	if !fs.Changed("release-url") {
		if err := fs.Set("release-url", GitHubReleaseURL); err != nil {
			return err
		}
	}
	return os.MkdirAll(fs.Lookup("dist").Value.String(), 0o755)
}

func selfUpgradeOffer() string {
	return "Self-upgrade is off: tincan relay-upgrade cannot update this relay, and agents cannot get new releases from it with tincan upgrade. " +
		"To turn it on, run this install again with --self-upgrade (it adds --dist <state-dir>/dist and --release-url " + GitHubReleaseURL + "). " +
		"The relay still downloads only a release an admin names with tincan relay-upgrade.\n"
}

// selfUpgradeWarning says why tincan relay-upgrade would fail on this relay:
// its user cannot replace its binary, or cannot write the dist folder that
// --from-github downloads into. A read-only dist folder only stops
// downloads: a release staged there by hand still installs, so that case
// gets its own, narrower warning. Empty when nothing is wrong.
func selfUpgradeWarning(exe, dist string) string {
	var msgs []string
	if err := writable(exe); err != nil {
		msgs = append(msgs, "warning: tincan relay-upgrade will fail on this relay until this is fixed: "+err.Error())
	}
	if dist != "" {
		if err := dirWritable(dist); err != nil {
			msgs = append(msgs, fmt.Sprintf("warning: the dist folder %s is not writable by the relay user (%v), so tincan relay-upgrade --from-github and --latest cannot download into it; a release staged there by hand still installs", dist, err))
		}
	}
	var open []string
	for _, p := range []string{dist, filepath.Dir(exe)} {
		if p == "" {
			continue
		}
		for _, o := range writableByOthers(p) {
			if !slices.Contains(open, o) {
				open = append(open, o)
			}
		}
	}
	if dist != "" {
		for _, f := range writableReleaseFiles(dist) {
			if !slices.Contains(open, f) {
				open = append(open, f)
			}
		}
	}
	if len(open) > 0 {
		msgs = append(msgs, "warning: "+strings.Join(open, " and ")+" can be written by other users, and anyone who can write there can run code as the relay at the next tincan relay-upgrade; keep it writable only by the relay user (chmod go-w)")
	}
	return strings.Join(msgs, "\n")
}

// writableReleaseFiles lists the staged release files in dist (VERSION,
// checksums.txt and the tincan binaries) that a group or other user can
// write. Safe folders do not protect a file that is itself writable: its
// owner's group can change a binary and its checksum in place, and the next
// plain upgrade accepts them. A symlinked file is checked at its target.
func writableReleaseFiles(dist string) []string {
	entries, err := os.ReadDir(dist)
	if err != nil {
		return nil
	}
	var open []string
	for _, e := range entries {
		name := e.Name()
		if name != "VERSION" && name != "checksums.txt" && !strings.HasPrefix(name, "tincan_") && !strings.HasPrefix(name, "tincan-blood_") {
			continue
		}
		p := filepath.Join(dist, name)
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o022 != 0 {
			open = append(open, p)
		}
	}
	return open
}

// writableByOthers lists dir and each folder above it that a group or other
// user can write. Whoever can write one of them can replace what the relay
// upgrades from, and so run code as the relay at the next upgrade
// (docs/trust-model.md). A relative dir is made absolute first, so the walk
// does not stop at ".". When dir is or runs through a symlink, the folders
// above its target are checked too: whoever can write those can swap the
// files the link leads to. A sticky folder such as /tmp is left out: others
// there cannot rename or remove what they do not own.
func writableByOthers(dir string) []string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = filepath.Clean(dir)
	}
	paths := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		paths = append(paths, real)
	}
	var open []string
	for _, start := range paths {
		for p := start; ; p = filepath.Dir(p) {
			if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o022 != 0 && fi.Mode()&os.ModeSticky == 0 && !slices.Contains(open, p) {
				open = append(open, p)
			}
			if parent := filepath.Dir(p); parent == p {
				break
			}
		}
	}
	return open
}

// latestReleaseTag asks GitHub for the newest stable release's tag, on the
// machine running tincan relay-upgrade, so the relay itself never picks a
// release. The tag must look like a release tag before it is used.
func latestReleaseTag(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("look up the latest release: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("look up the latest release: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("look up the latest release: GitHub answered %s", resp.Status)
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", fmt.Errorf("look up the latest release: %w", err)
	}
	if !releaseTag.MatchString(rel.Tag) {
		return "", fmt.Errorf("the latest release has tag %q, which is not a release tag such as v0.8.0; pass --from-github with the tag you want", rel.Tag)
	}
	return rel.Tag, nil
}
