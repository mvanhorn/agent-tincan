package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// pairAsset skips where Blood has no build.
func pairAsset(t *testing.T) string {
	t.Helper()
	name := bloodAsset(runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("Blood has no build for this platform")
	}
	return name
}

// setVersions replaces asking a program for its version. A program's version
// is the last word of its content; bad, when set, is why Blood clients of
// that version do not start.
func setVersions(t *testing.T, bad map[string]error) {
	t.Helper()
	prev := programVersion
	programVersion = func(_ context.Context, path string) (string, error) {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		kind, version, _ := strings.Cut(string(raw), " ")
		if fi, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && fi.Mode()&0o111 == 0 { // Windows has no mode bits
			return "", errors.New("permission denied")
		}
		if err := bad[version]; err != nil && kind == "blood" {
			return "", err
		}
		return version, nil
	}
	mac := macOSVersion
	macOSVersion = func(context.Context) (string, error) { return "15.0", nil }
	t.Cleanup(func() { programVersion, macOSVersion = prev, mac })
	setVersion(t, "0.37.0")
}

// installPrograms writes programs into a new directory: name to content.
func installPrograms(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// assertPrograms checks a directory holds exactly want.
func assertPrograms(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[e.Name()] = string(raw)
	}
	if len(got) != len(want) {
		t.Fatalf("programs = %v, want %v", got, want)
	}
	for name, body := range want {
		if got[name] != body {
			t.Fatalf("programs = %v, want %v", got, want)
		}
	}
}

func TestUpgradeInstallsThePair(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"})
	dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0"})
	var out bytes.Buffer
	r := m.Client(t, "muse")
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"tincan": "blood 1.0.0", "tincan-go": "go 1.0.0", "tincan.previous": "go 0.37.0"}
	assertPrograms(t, dir, want)

	// The next upgrade runs as the companion and finds nothing to do.
	out.Reset()
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan-go"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "up to date") {
		t.Fatalf("second upgrade said:\n%s", out.String())
	}
	assertPrograms(t, dir, want)
}

func TestUpgradeReplacesThePairTogether(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 1.1.0", blood: "blood 1.1.0", "VERSION": "1.1.0"})
	old := map[string]string{"tincan": "blood 1.0.0", "tincan-go": "go 1.0.0"}

	t.Run("both", func(t *testing.T) {
		dir := installPrograms(t, old)
		if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, false, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		assertPrograms(t, dir, map[string]string{"tincan": "blood 1.1.0", "tincan-go": "go 1.1.0", "tincan.previous": "blood 1.0.0", "tincan-go.previous": "go 1.0.0"})
	})
	t.Run("neither when the second move fails", func(t *testing.T) {
		dir := installPrograms(t, old)
		prev := renameProgram
		t.Cleanup(func() { renameProgram = prev })
		renameProgram = func(from, to string) error {
			if filepath.Base(to) == "tincan" {
				return errors.New("no room")
			}
			return os.Rename(from, to)
		}
		err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, false, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "no room") {
			t.Fatalf("err = %v, want the failed move", err)
		}
		for name, want := range old {
			if raw, _ := os.ReadFile(filepath.Join(dir, name)); string(raw) != want {
				t.Errorf("%s = %q after a failed upgrade, want %q", name, raw, want)
			}
		}
	})
}

// A machine the Blood client does not start on keeps a working Go client.
func TestUpgradeStaysOnGoWhereBloodDoesNotRun(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, map[string]error{"1.0.0": errors.New("GLIBC_2.27 not found")})
	m := meshWithDist(t, map[string]string{platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"})
	r := m.Client(t, "muse")

	dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0"})
	var out bytes.Buffer
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, map[string]string{"tincan": "go 1.0.0", "tincan.previous": "go 0.37.0"})
	if !strings.Contains(out.String(), "GLIBC_2.27 not found") {
		t.Errorf("output does not say why:\n%s", out.String())
	}

	// A pair moved to such a machine becomes Go under both names.
	dir = installPrograms(t, map[string]string{"tincan": "blood 0.9.0", "tincan-go": "go 0.9.0"})
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan-go"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, map[string]string{"tincan": "go 1.0.0", "tincan-go": "go 1.0.0", "tincan.previous": "blood 0.9.0", "tincan-go.previous": "go 0.9.0"})
}

// A pair that was copied to a machine the Blood client does not run on is
// repaired by the command doctor gives, even though both files match.
func TestUpgradeRepairsAPairThatDoesNotRun(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, map[string]error{"1.0.0": errors.New("GLIBC_2.27 not found")})
	setVersion(t, "1.0.0")
	m := meshWithDist(t, map[string]string{platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"})
	for _, force := range []bool{false, true} {
		dir := installPrograms(t, map[string]string{"tincan": "blood 1.0.0", "tincan-go": "go 1.0.0"})
		if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, force, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(filepath.Join(dir, "tincan")); string(raw) != "go 1.0.0" {
			t.Errorf("force %v: tincan = %q, want the Go program", force, raw)
		}
	}
}

// Upgrading through a companion left behind on an old build must not replace
// a newer tincan with an older release.
func TestUpgradeProtectsTheNewerOfThePair(t *testing.T) {
	pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 0.38.0", "VERSION": "0.38.0"})
	programs := map[string]string{"tincan": "go 0.39.0", "tincan-go": "go 0.37.0"}
	dir := installPrograms(t, programs)
	var out bytes.Buffer
	if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, programs)
	if !strings.Contains(out.String(), "newer than the relay's release") {
		t.Errorf("output:\n%s", out.String())
	}
	// Forced, both names move, whichever program was asked.
	if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan"), false, true, &out); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tincan", "tincan-go"} {
		if raw, _ := os.ReadFile(filepath.Join(dir, name)); string(raw) != "go 0.38.0" {
			t.Errorf("%s = %q after a forced downgrade", name, raw)
		}
	}
}

// Go under both names is not up to date when one of them cannot start.
func TestUpgradeRepairsAGoProgramThatDoesNotStart(t *testing.T) {
	pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 0.37.0", "VERSION": "0.37.0"})
	dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0", "tincan-go": "go 0.37.0"})
	public := filepath.Join(dir, "tincan")
	if err := os.Chmod(public, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(public); err != nil || fi.Mode()&0o111 == 0 {
		t.Errorf("tincan still cannot start: %v, %v", fi.Mode(), err)
	}
}

func TestNewestVersion(t *testing.T) {
	setVersions(t, nil)
	dir := installPrograms(t, map[string]string{"old": "go 1.0.0", "new": "go 1.2.0", "dev": "go 0.0.1-dev", "junk": "x"})
	at := func(name string) string { return filepath.Join(dir, name) }
	for _, tc := range []struct {
		current string
		paths   []string
		want    string
	}{
		{"v1.1.0", []string{at("old")}, "1.1.0"},
		{"1.1.0", []string{at("old"), at("new")}, "1.2.0"},
		{"0.0.1-dev", []string{at("new")}, "1.2.0"},
		{"1.1.0", []string{at("dev"), at("junk"), at("missing")}, "1.1.0"},
		{"0.0.1-dev", nil, "0.0.1-dev"},
	} {
		if got := newestVersion(t.Context(), tc.current, tc.paths...); got != tc.want {
			t.Errorf("newestVersion(%s, %v) = %s, want %s", tc.current, tc.paths, got, tc.want)
		}
	}
}

// A crash between the two moves of a downgrade to Go alone must leave a
// tincan that works by itself.
func TestDowngradeToGoReplacesTincanFirst(t *testing.T) {
	pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 0.36.0", "VERSION": "0.36.0"})
	dir := installPrograms(t, map[string]string{"tincan": "blood 1.0.0", "tincan-go": "go 1.0.0"})
	prev := renameProgram
	t.Cleanup(func() { renameProgram = prev })
	var order []string
	renameProgram = func(from, to string) error {
		order = append(order, filepath.Base(to))
		return os.Rename(from, to)
	}
	if err := upgrade(t.Context(), m.Client(t, "muse"), filepath.Join(dir, "tincan-go"), false, true, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, " ") != "tincan tincan-go" {
		t.Errorf("replaced in the order %v", order)
	}
}

func TestUpgradesDoNotOverlap(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, nil)
	for name, files := range map[string]map[string]string{
		"one program":  {platformFile: "go 1.0.0", "VERSION": "1.0.0"},
		"two programs": {platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"},
	} {
		t.Run(name, func(t *testing.T) { testNoOverlap(t, files) })
	}
}

func testNoOverlap(t *testing.T, files map[string]string) {
	m := meshWithDist(t, files)
	old := map[string]string{"tincan": "go 0.37.0"}
	dir := installPrograms(t, old)
	unlock, err := lockInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "tincan")
	err = upgrade(t.Context(), m.Client(t, "muse"), exe, false, false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "another tincan upgrade") {
		t.Fatalf("err = %v, want a refusal while another upgrade runs", err)
	}
	assertPrograms(t, dir, old)

	// The one that waited looks again: it must not undo a newer install.
	newer := map[string]string{"tincan": "go 1.1.0"}
	if err := os.WriteFile(exe, []byte(newer["tincan"]), 0o755); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := upgrade(t.Context(), m.Client(t, "muse"), exe, false, false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, newer)
	if err := os.WriteFile(exe, []byte(old["tincan"]), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := upgrade(t.Context(), m.Client(t, "muse"), exe, false, false, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

// A companion that was there before a failed upgrade is put back, never
// taken for one the upgrade added.
func TestReplaceAllRestoresWhatWasThere(t *testing.T) {
	for _, had := range []bool{true, false} {
		dir := installPrograms(t, map[string]string{"tincan": "old", "a": "new", "b": "new"})
		companion := filepath.Join(dir, "tincan-go")
		if had {
			if err := os.WriteFile(companion, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		prev := renameProgram
		renameProgram = func(from, to string) error {
			if filepath.Base(to) == "tincan" {
				return errors.New("no room")
			}
			return os.Rename(from, to)
		}
		err := replaceAll([]stagedFile{{filepath.Join(dir, "a"), companion}, {filepath.Join(dir, "b"), filepath.Join(dir, "tincan")}})
		renameProgram = prev
		if err == nil {
			t.Fatal("no error")
		}
		raw, rerr := os.ReadFile(companion)
		if had && string(raw) != "old" || !had && !errors.Is(rerr, os.ErrNotExist) {
			t.Errorf("had %v: companion = %q, %v", had, raw, rerr)
		}
	}
}

// The app that starts services refuses programs without a tincan signature,
// so a Blood client it would refuse must not replace one it accepts.
func TestBloodClientMustPassTheLauncher(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	setVersions(t, nil)
	dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0", "new": "blood 1.0.0"})
	public, blood := filepath.Join(dir, "tincan"), filepath.Join(dir, "new")
	prev := verifySigned
	t.Cleanup(func() { verifySigned = prev })
	for _, tc := range []struct {
		signed []string
		ok     bool
	}{{nil, true}, {[]string{public}, false}, {[]string{public, blood}, true}, {[]string{blood}, true}} {
		verifySigned = func(path string) error {
			if slices.Contains(tc.signed, path) {
				return nil
			}
			return errors.New("not signed")
		}
		if err := bloodUsable(t.Context(), blood, public, "1.0.0"); (err == nil) != tc.ok {
			t.Errorf("signed %v: %v", tc.signed, err)
		}
	}
}

func TestUpgradePairLeavesProgramsOnBadChecksum(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"})
	r := m.Client(t, "muse")
	for _, bad := range []string{platformFile, blood} {
		dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0"})
		dist, err := r.Dist(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		rel := release{version: "1.0.0", goAsset: platformFile, goWant: dist.SHA256Of(platformFile), blood: blood, bloodWant: dist.SHA256Of(blood)}
		if bad == blood {
			rel.bloodWant = strings.Repeat("0", 64)
		} else {
			rel.goWant = strings.Repeat("0", 64)
		}
		p, _ := installAt(filepath.Join(dir, "tincan"))
		err = upgradePrograms(t.Context(), r, p, rel, false, false, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "checksum mismatch for "+bad) {
			t.Fatalf("err = %v, want a checksum mismatch for %s", err, bad)
		}
		assertPrograms(t, dir, map[string]string{"tincan": "go 0.37.0"})
	}
}

func TestUpgradePairCheckAndCustomName(t *testing.T) {
	blood := pairAsset(t)
	setVersions(t, nil)
	m := meshWithDist(t, map[string]string{platformFile: "go 1.0.0", blood: "blood 1.0.0", "VERSION": "1.0.0"})
	r := m.Client(t, "muse")

	dir := installPrograms(t, map[string]string{"tincan": "go 0.37.0"})
	var out bytes.Buffer
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan"), true, false, &out); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, map[string]string{"tincan": "go 0.37.0"})
	if !strings.Contains(out.String(), blood) {
		t.Errorf("--check does not name %s:\n%s", blood, out.String())
	}

	// A program under another name stays a single Go program.
	dir = installPrograms(t, map[string]string{"tincan-dev": "go 0.37.0"})
	if err := upgrade(t.Context(), r, filepath.Join(dir, "tincan-dev"), false, false, &out); err != nil {
		t.Fatal(err)
	}
	assertPrograms(t, dir, map[string]string{"tincan-dev": "go 1.0.0"})
}

// A relay in a two-program install replaces both programs or neither.
func TestRelayUpgradeKeepsThePairTogether(t *testing.T) {
	blood := pairAsset(t)
	goFile := "tincan_" + runtime.GOOS + "_" + runtime.GOARCH
	old := map[string]string{"tincan": "blood 1.0.0", "tincan-go": "go 1.0.0"}
	for _, tc := range []struct {
		name       string
		exe        string
		bad        map[string]error
		noBlood    bool
		failRename bool
		want       map[string]string
	}{
		{name: "pair", exe: "tincan-go", want: map[string]string{"tincan": "blood 1.1.0", "tincan-go": "go 1.1.0"}},
		{name: "started before the pair", exe: "tincan", want: map[string]string{"tincan": "blood 1.1.0", "tincan-go": "go 1.1.0"}},
		{name: "blood does not run", exe: "tincan-go", bad: map[string]error{"1.1.0": errors.New("too old")}, want: map[string]string{"tincan": "go 1.1.0", "tincan-go": "go 1.1.0"}},
		{name: "release without blood", exe: "tincan-go", noBlood: true, want: map[string]string{"tincan": "go 1.1.0", "tincan-go": "go 1.1.0"}},
		{name: "second move fails", exe: "tincan-go", failRename: true, want: old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setVersions(t, tc.bad)
			files := map[string]string{goFile: "go 1.1.0", "VERSION": "1.1.0", "checksums.txt": sha([]byte("go 1.1.0")) + "  " + goFile + "\n"}
			if !tc.noBlood {
				files[blood] = "blood 1.1.0"
				files["checksums.txt"] += sha([]byte("blood 1.1.0")) + "  " + blood + "\n"
			}
			dist, dir := installPrograms(t, files), installPrograms(t, old)
			if tc.failRename {
				prev := renameProgram
				t.Cleanup(func() { renameProgram = prev })
				renameProgram = func(from, to string) error {
					if filepath.Base(to) == "tincan" {
						return errors.New("no room")
					}
					return os.Rename(from, to)
				}
			}
			u := &relayUpgrader{exe: filepath.Join(dir, tc.exe), current: "1.0.0", platform: goFile, stop: func() {}}
			_, err := u.Upgrade(t.Context(), dist, client.RelayUpgradeRequest{})
			if (err != nil) != tc.failRename {
				t.Fatalf("err = %v", err)
			}
			if tc.failRename && u.installed != "" {
				t.Error("a failed upgrade is waiting to restart")
			}
			for name, want := range tc.want {
				if raw, _ := os.ReadFile(filepath.Join(dir, name)); string(raw) != want {
					t.Errorf("%s = %q, want %q", name, raw, want)
				}
			}
		})
	}
}

// A relay must refuse a release older than what is installed before it
// replaces the files it offers to agents, and must not replace a program its
// owner made read-only.
func TestRelayUpgradeRefusesBeforeChangingAnything(t *testing.T) {
	pairAsset(t)
	setVersions(t, nil)
	goFile := "tincan_" + runtime.GOOS + "_" + runtime.GOARCH
	programs := map[string]string{"tincan": "go 1.2.0", "tincan-go": "go 1.0.0"}
	served := map[string]string{goFile: "go 1.2.0", "VERSION": "1.2.0"}
	dist, dir := installPrograms(t, served), installPrograms(t, programs)
	fetched := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { fetched = true }))
	defer srv.Close()
	u := &relayUpgrader{exe: filepath.Join(dir, "tincan-go"), current: "1.0.0", platform: goFile, releaseURL: srv.URL, http: srv.Client(), stop: func() {}}
	_, err := u.Upgrade(t.Context(), dist, client.RelayUpgradeRequest{FromGitHub: "v1.1.0"})
	if !errors.Is(err, relay.ErrUpgradeNotNewer) || fetched {
		t.Errorf("err = %v, fetched = %v; want a refusal before any download", err, fetched)
	}
	assertPrograms(t, dist, served)

	if os.Getuid() == 0 {
		return // root can write anything
	}
	if err := os.Chmod(filepath.Join(dir, "tincan"), 0o555); err != nil {
		t.Fatal(err)
	}
	if _, err := u.Upgrade(t.Context(), dist, client.RelayUpgradeRequest{Force: true}); !errors.Is(err, relay.ErrUpgradeNotWritable) {
		t.Errorf("err = %v, want a refusal for a read-only tincan", err)
	}
	assertPrograms(t, dir, programs)
}

// The real check runs the program, so scripts stand in for clients here.
func TestBloodUsable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Blood build for Windows")
	}
	dir := installPrograms(t, map[string]string{
		"good":  "#!/bin/sh\n[ -z \"$TINCAN_ENGINE\" ] && [ \"$1\" = version ] && echo 1.0.0\n",
		"other": "#!/bin/sh\necho 0.9.0\n",
		"fails": "#!/bin/sh\necho 'version GLIBC_2.27 not found' >&2\nexit 1\n",
	})
	t.Setenv("TINCAN_ENGINE", "go")
	public := filepath.Join(dir, "tincan")
	if err := bloodUsable(t.Context(), filepath.Join(dir, "good"), public, "v1.0.0"); err != nil {
		t.Errorf("a matching client: %v", err)
	}
	for _, name := range []string{"other", "fails", "missing"} {
		if bloodUsable(t.Context(), filepath.Join(dir, name), public, "1.0.0") == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := bloodUsable(t.Context(), filepath.Join(dir, "fails"), public, "1.0.0"); !strings.Contains(err.Error(), "GLIBC_2.27 not found") {
		t.Errorf("the reason is lost: %v", err)
	}
}

func TestEngineCheck(t *testing.T) {
	setVersions(t, map[string]error{"0.8.0": errors.New("it does not start")})
	t.Setenv("TINCAN_ENGINE", "")
	for _, tc := range []struct {
		programs map[string]string
		status   string // "" for no check
	}{
		{map[string]string{"tincan": "go 0.37.0"}, ""},
		{map[string]string{"tincan": "blood 0.37.0", "tincan-go": "go 0.37.0"}, "ok"},
		{map[string]string{"tincan": "blood 0.36.0", "tincan-go": "go 0.37.0"}, "fail"},
		{map[string]string{"tincan": "blood 0.8.0", "tincan-go": "go 0.37.0"}, "fail"},
		{map[string]string{"tincan": "go 0.37.0", "tincan-go": "go 0.38.0"}, "fail"},
	} {
		dir := installPrograms(t, tc.programs)
		c, ok := engineCheck(t.Context(), filepath.Join(dir, "tincan"))
		if ok != (tc.status != "") || c.Status != tc.status {
			t.Errorf("%v: check = %+v, %v; want %q", tc.programs, c, ok, tc.status)
		}
	}
	dir := installPrograms(t, map[string]string{"tincan": "blood 0.37.0", "tincan-go": "go 0.37.0"})
	t.Setenv("TINCAN_ENGINE", "go")
	if c, _ := engineCheck(t.Context(), filepath.Join(dir, "tincan-go")); c.Status != "warn" {
		t.Errorf("off switch = %+v", c)
	}
}
