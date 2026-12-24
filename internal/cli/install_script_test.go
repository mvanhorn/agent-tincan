package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRelease serves a GitHub-shaped releases/latest API and download tree
// for site/install.sh.
type fakeRelease struct {
	tag       string
	asset     string
	binary    []byte
	checksums string
	apiStatus int
	apiHits   atomic.Int32
	extra     map[string][]byte // further assets, by name
	// noPage makes the release page redirect to the list, as GitHub does
	// when there is no stable release.
	noPage bool
}

func (f *fakeRelease) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/releases/latest":
		f.apiHits.Add(1)
		if f.apiStatus != 0 {
			http.Error(w, `{"message":"Not Found"}`, f.apiStatus)
			return
		}
		// Pretty-printed like the real API (one release object), with a
		// comma inside a string to make sure the parser copes.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\n  \"url\": \"x\",\n  \"name\": \"stable, latest\",\n  \"tag_name\": \"" + f.tag + "\",\n  \"prerelease\": false\n}\n"))
	case "/releases/latest":
		if f.noPage {
			http.Redirect(w, r, "/releases", http.StatusFound)
			return
		}
		http.Redirect(w, r, "/releases/tag/"+f.tag, http.StatusFound)
	case "/releases", "/releases/tag/" + f.tag:
		_, _ = w.Write([]byte("<html>a page</html>"))
	case "/download/" + f.tag + "/" + f.asset:
		_, _ = w.Write(f.binary)
	case "/download/" + f.tag + "/checksums.txt":
		_, _ = w.Write([]byte(f.checksums))
	default:
		if body, ok := f.extra[strings.TrimPrefix(r.URL.Path, "/download/"+f.tag+"/")]; ok {
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}
}

func installScriptAsset(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is POSIX sh; not supported on Windows")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		t.Skipf("install.sh has no build for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return "tincan_" + runtime.GOOS + "_" + runtime.GOARCH
}

func newFakeRelease(t *testing.T, tag, version string) *fakeRelease {
	asset := installScriptAsset(t)
	bin := []byte("#!/bin/sh\necho \"tincan " + version + "\"\n")
	sum := sha256.Sum256(bin)
	return &fakeRelease{
		tag:    tag,
		asset:  asset,
		binary: bin,
		checksums: "0000000000000000000000000000000000000000000000000000000000000000  tincan_other_arch\n" +
			hex.EncodeToString(sum[:]) + "  " + asset + "\n",
	}
}

// runInstallScript runs site/install.sh against srv with extra env, returning
// the install dir, combined output and the exit error.
func runInstallScript(t *testing.T, srv *httptest.Server, env ...string) (string, string, error) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "site", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "bin")
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(),
		"HOME="+t.TempDir(),
		"TINCAN_VERSION=",
		"TINCAN_RELEASES_API="+srv.URL+"/api/releases/latest",
		"TINCAN_RELEASES_PAGE="+srv.URL+"/releases/latest",
		"TINCAN_DOWNLOAD_BASE="+srv.URL+"/download",
		"TINCAN_INSTALL_DIR="+dir,
	)
	cmd.Env = append(cmd.Env, env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	return dir, out.String(), err
}

func TestInstallScriptInstallsNewestRelease(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	srv := httptest.NewServer(f)
	defer srv.Close()

	dir, out, err := runInstallScript(t, srv)
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(dir, "tincan"))
	if err != nil {
		t.Fatalf("tincan not installed: %v\n%s", err, out)
	}
	if !bytes.Equal(got, f.binary) {
		t.Fatalf("installed binary differs from the release asset")
	}
	st, _ := os.Stat(filepath.Join(dir, "tincan"))
	if st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("tincan is not executable: %v", st.Mode())
	}
	for _, want := range []string{
		"Installing tincan v9.9.9 (" + f.asset + ")",
		"tincan 9.9.9",
		"is not on your PATH",
		"https://agenttincan.com",
		"docs/quickstart.md",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := f.apiHits.Load(); n != 1 {
		t.Errorf("releases API hit %d times, want 1", n)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("install dir holds %d entries, want only tincan: %v", len(entries), entries)
	}
}

// With no TINCAN_VERSION the installer asks GitHub for the latest release,
// which is the newest non-prerelease, non-draft one. The releases list
// would hand a newer rc (this project publishes many per release) to every
// new user of the one-liner.
func TestInstallScriptDefaultsToLatestStableRelease(t *testing.T) {
	installScriptAsset(t)
	script, err := os.ReadFile(filepath.Join("..", "..", "site", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	want := `RELEASES_API="${TINCAN_RELEASES_API:-https://api.github.com/repos/mvanhorn/agent-tincan/releases/latest}"`
	if !strings.Contains(string(script), want) {
		t.Fatalf("install.sh does not default to the releases/latest endpoint:\n%s", want)
	}
	if strings.Contains(string(script), "releases?per_page") {
		t.Fatal("install.sh still lists releases, which puts prereleases first")
	}
}

// A prerelease is installed only when TINCAN_VERSION names it.
func TestInstallScriptPrereleaseNeedsExplicitVersion(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9-rc1", "9.9.9-rc1")
	srv := httptest.NewServer(f)
	defer srv.Close()

	dir, out, err := runInstallScript(t, srv, "TINCAN_VERSION=v9.9.9-rc1")
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tincan")); err != nil {
		t.Fatalf("tincan not installed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Installing tincan v9.9.9-rc1") {
		t.Errorf("output lacks the prerelease tag:\n%s", out)
	}
	if n := f.apiHits.Load(); n != 0 {
		t.Errorf("releases API hit %d times with TINCAN_VERSION set, want 0", n)
	}
}

func TestInstallScriptVersionOverride(t *testing.T) {
	f := newFakeRelease(t, "v1.2.3", "1.2.3")
	srv := httptest.NewServer(f)
	defer srv.Close()

	// A bare number gets the v prefix the tags carry.
	dir, out, err := runInstallScript(t, srv, "TINCAN_VERSION=1.2.3")
	if err != nil {
		t.Fatalf("install.sh failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tincan")); err != nil {
		t.Fatalf("tincan not installed: %v\n%s", err, out)
	}
	if n := f.apiHits.Load(); n != 0 {
		t.Errorf("releases API hit %d times with TINCAN_VERSION set, want 0", n)
	}
}

func TestInstallScriptChecksumMismatchAborts(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.binary = append(f.binary, []byte("# tampered\n")...)
	srv := httptest.NewServer(f)
	defer srv.Close()

	dir, out, err := runInstallScript(t, srv)
	if err == nil {
		t.Fatalf("install.sh succeeded with a bad checksum:\n%s", out)
	}
	if !strings.Contains(out, "checksum mismatch") {
		t.Errorf("output lacks the checksum error:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tincan")); !os.IsNotExist(err) {
		t.Errorf("tincan was installed despite the mismatch (stat err %v)", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("install dir not empty after abort: %v", entries)
	}
}

// GitHub refuses the API to an address that has used up its hourly calls,
// which one busy office network can do for everybody on it. The release page
// still names the tag.
func TestInstallScriptSurvivesAPILimit(t *testing.T) {
	for _, tool := range []string{"curl", "wget"} {
		t.Run(tool, func(t *testing.T) {
			f := newFakeRelease(t, "v9.9.9", "9.9.9")
			f.apiStatus = http.StatusForbidden
			srv := httptest.NewServer(f)
			defer srv.Close()

			var env []string
			if tool == "wget" {
				if _, err := exec.LookPath("wget"); err != nil {
					t.Skip("no wget")
				}
				env = append(env, "PATH="+pathWithout(t, "curl"))
			}
			dir, out, err := runInstallScript(t, srv, env...)
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(filepath.Join(dir, "tincan"))
			if err != nil || !bytes.Equal(got, f.binary) {
				t.Fatalf("tincan not installed (%v):\n%s", err, out)
			}
			if strings.Contains(out, "403") {
				t.Errorf("output shows the refused call:\n%s", out)
			}
			if n := f.apiHits.Load(); n != 1 {
				t.Errorf("releases API hit %d times, want 1", n)
			}
		})
	}
}

func TestInstallScriptNeedsADownloader(t *testing.T) {
	srv := httptest.NewServer(newFakeRelease(t, "v9.9.9", "9.9.9"))
	defer srv.Close()

	_, out, err := runInstallScript(t, srv, "PATH="+pathWithout(t, "curl", "wget"))
	if err == nil || !strings.Contains(out, "curl or wget is required") {
		t.Fatalf("install.sh did not say what is missing (%v):\n%s", err, out)
	}
}

// pathWithout returns a PATH holding every program of the current one except
// the named ones.
func pathWithout(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, from := range filepath.SplitList(os.Getenv("PATH")) {
		entries, _ := os.ReadDir(from)
		for _, e := range entries {
			if !slices.Contains(names, e.Name()) {
				_ = os.Symlink(filepath.Join(from, e.Name()), filepath.Join(dir, e.Name()))
			}
		}
	}
	return dir
}

func TestInstallScriptNoStableRelease(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.apiStatus = http.StatusNotFound
	f.noPage = true
	srv := httptest.NewServer(f)
	defer srv.Close()

	dir, out, err := runInstallScript(t, srv)
	if err == nil {
		t.Fatalf("install.sh succeeded against a 404:\n%s", out)
	}
	if !strings.Contains(strings.ReplaceAll(out, "\n", " "), "set TINCAN_VERSION to its tag") {
		t.Errorf("output lacks the prerelease hint:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "tincan")); !os.IsNotExist(err) {
		t.Errorf("tincan was installed after a 404 (stat err %v)", err)
	}
}

// A missing TINCAN_VERSION tag must not suggest setting TINCAN_VERSION; the
// no-stable-release hint belongs to the releases API fetch only.
func TestInstallScriptMissingVersionHint(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	srv := httptest.NewServer(f)
	defer srv.Close()

	dir, out, err := runInstallScript(t, srv, "TINCAN_VERSION=v0.0.1")
	if err == nil {
		t.Fatalf("install.sh succeeded for a missing tag:\n%s", out)
	}
	if !strings.Contains(out, "Check that release v0.0.1 exists") {
		t.Errorf("output lacks the missing-release hint:\n%s", out)
	}
	for _, bad := range []string{"stable release", "set TINCAN_VERSION"} {
		if strings.Contains(out, bad) {
			t.Errorf("output mentions %q with TINCAN_VERSION set:\n%s", bad, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tincan")); !os.IsNotExist(err) {
		t.Errorf("tincan was installed for a missing tag (stat err %v)", err)
	}
}

// addBlood adds a Blood client that runs script to the release.
func (f *fakeRelease) addBlood(t *testing.T, script string) string {
	t.Helper()
	name := bloodAsset(runtime.GOOS, runtime.GOARCH)
	if name == "" {
		t.Skip("Blood has no build for this platform")
	}
	body := []byte("#!/bin/sh\n" + script + "\n")
	f.extra = map[string][]byte{name: body}
	f.checksums += sha(body) + "  " + name + "\n"
	return string(body)
}

// A release with a Blood client installs both programs where the client
// runs, and the Go program alone everywhere else.
func TestInstallScriptInstallsThePair(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		env          []string
		before       map[string]string
		pair         bool
		says         string
	}{
		{name: "runs", script: "echo 9.9.9", pair: true, says: "with the Go program beside it"},
		{name: "over a Go install", script: "echo 9.9.9", before: map[string]string{"tincan": "old"}, pair: true},
		{name: "does not start", script: "exit 127", says: "it does not start here"},
		{name: "another version", script: "echo 9.9.8", says: "it says it is 9.9.8"},
		{name: "does not start over a pair", script: "exit 127", before: map[string]string{"tincan": "old", "tincan-go": "old"}, says: "installing the Go client"},
		{name: "Go asked for", script: "echo 9.9.9", env: []string{"TINCAN_ENGINE=go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRelease(t, "v9.9.9", "9.9.9")
			blood := f.addBlood(t, tc.script)
			srv := httptest.NewServer(f)
			defer srv.Close()
			dir := t.TempDir()
			for name, body := range tc.before {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			_, out, err := runInstallScript(t, srv, append(tc.env, "TINCAN_INSTALL_DIR="+dir)...)
			if err != nil {
				t.Fatalf("install.sh failed: %v\n%s", err, out)
			}
			want := map[string]string{"tincan": string(f.binary)}
			if tc.pair {
				want = map[string]string{"tincan": blood, "tincan-go": string(f.binary)}
			} else if _, ok := tc.before["tincan-go"]; ok {
				want["tincan-go"] = string(f.binary)
			}
			for name, body := range tc.before {
				want[name+".previous"] = body
			}
			assertPrograms(t, dir, want)
			if !strings.Contains(out, tc.says) {
				t.Errorf("output lacks %q:\n%s", tc.says, out)
			}
		})
	}
}

func TestInstallScriptBadBloodChecksumAborts(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.addBlood(t, "echo 9.9.9")
	for name := range f.extra {
		f.extra[name] = append(f.extra[name], "# tampered"...)
	}
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir, out, err := runInstallScript(t, srv)
	if err == nil || !strings.Contains(out, "checksum mismatch for tincan-blood_") {
		t.Fatalf("err = %v, want a checksum mismatch:\n%s", err, out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("install dir not empty after abort: %v", entries)
	}
}

// When only one of the pair can be replaced, both stay as they were.
func TestInstallScriptPutsBothInPlaceOrNeither(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.addBlood(t, "echo 9.9.9")
	srv := httptest.NewServer(f)
	defer srv.Close()
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Skip(err)
	}
	dir, bin := t.TempDir(), t.TempDir()
	shim := "#!/bin/sh\ncase \"$3\" in */tincan) exit 1 ;; esac\nexec " + mv + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tincan", "tincan-go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, out, err := runInstallScript(t, srv, "TINCAN_INSTALL_DIR="+dir, "PATH="+bin+":"+os.Getenv("PATH"))
	if err == nil || !strings.Contains(out, "Nothing was installed") {
		t.Fatalf("err = %v:\n%s", err, out)
	}
	for _, name := range []string{"tincan", "tincan-go"} {
		if got, _ := os.ReadFile(filepath.Join(dir, name)); string(got) != "old "+name {
			t.Errorf("%s = %q", name, got)
		}
	}
}

// mv would put a program inside a directory of its name and call it done.
func TestInstallScriptRefusesADirectoryInTheWay(t *testing.T) {
	for _, name := range []string{"tincan", "tincan-go"} {
		f := newFakeRelease(t, "v9.9.9", "9.9.9")
		f.addBlood(t, "echo 9.9.9")
		srv := httptest.NewServer(f)
		defer srv.Close()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		_, out, err := runInstallScript(t, srv, "TINCAN_INSTALL_DIR="+dir)
		if err == nil || !strings.Contains(out, name+" is a directory") {
			t.Fatalf("%s: err = %v:\n%s", name, err, out)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 1 {
			t.Errorf("%s: something was installed: %v", name, entries)
		}
	}
}

// Another install can move its own Go program in between this one's two.
func TestInstallScriptLeavesAMatchingPairBesideAnotherInstall(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.addBlood(t, "echo 9.9.9")
	srv := httptest.NewServer(f)
	defer srv.Close()
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Skip(err)
	}
	dir, bin := t.TempDir(), t.TempDir()
	// The first tincan to arrive finds the other install's tincan-go there.
	shim := "#!/bin/sh\ncase \"$3\" in */tincan) [ -f " + bin + "/once ] || { echo other >\"$3-go\"; : >" + bin + "/once; } ;; esac\nexec " + mv + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, out, err := runInstallScript(t, srv, "TINCAN_INSTALL_DIR="+dir, "PATH="+bin+":"+os.Getenv("PATH")); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "tincan-go")); !bytes.Equal(got, f.binary) {
		t.Errorf("tincan-go is not this release's: %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("install dir holds %v, want the two programs", entries)
	}
}

// An install that fails halfway does not undo another that was done meanwhile.
func TestInstallScriptFailureKeepsAnotherInstall(t *testing.T) {
	f := newFakeRelease(t, "v9.9.9", "9.9.9")
	f.addBlood(t, "echo 9.9.9")
	srv := httptest.NewServer(f)
	defer srv.Close()
	mv, err := exec.LookPath("mv")
	if err != nil {
		t.Skip(err)
	}
	dir, bin := t.TempDir(), t.TempDir()
	shim := "#!/bin/sh\ncase \"$3\" in */tincan) echo theirs >\"$3\"; exit 1 ;; esac\nexec " + mv + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mv"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tincan", "tincan-go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old "+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, out, err := runInstallScript(t, srv, "TINCAN_INSTALL_DIR="+dir, "PATH="+bin+":"+os.Getenv("PATH")); err == nil {
		t.Fatalf("it said it was done:\n%s", out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "tincan-go")); !bytes.Equal(got, f.binary) {
		t.Errorf("tincan-go went back to %q beside the other install's tincan", got)
	}
}
