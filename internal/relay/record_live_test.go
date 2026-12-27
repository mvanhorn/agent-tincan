//go:build tincan_record

package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/store"
)

// These tests are about what the recorder does to the relay it is in, and
// about what strangers and other servers can do to the recorder.

// soon fails when fn has not returned within a few seconds.
func soon(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s had to wait", what)
	}
}

// stalledFile writes to a file until it is stalled.
type stalledFile struct {
	io.WriteCloser
	wait func()
}

func (f stalledFile) Write(p []byte) (int, error) { f.wait(); return f.WriteCloser.Write(p) }

// peerResolver answers with a long list, new each time.
type peerResolver struct{ nodeResolver }

func (peerResolver) Peers(context.Context) ([]identity.Peer, error) {
	ps := make([]identity.Peer, 500)
	for i := range ps {
		ps[i].ID, ps[i].DNSName = "n", strings.Repeat("x", 100)
	}
	return ps, nil
}

// Lists of peers that wait for the disk count toward what may wait.
func TestRecordingCountsWaitingPeers(t *testing.T) {
	release := make(chan struct{})
	r := openRecording(t, RecordOptions{StateDir: recordState(t, nil), MaxQueued: 1 << 20, CloseWait: 100 * time.Millisecond})
	t.Cleanup(func() { close(release) })
	r.settle()
	r.record(0, func() { <-release })
	who := r.Resolver(peerResolver{}).(identity.PeerLister)
	n := 0
	for ; r.on.Load() && n < 100; n++ {
		if ps, err := who.Peers(t.Context()); err != nil || len(ps) != 500 {
			t.Fatalf("%d peers, %v", len(ps), err)
		}
	}
	// Each holds 100 bytes of name for each of 500 peers, and more.
	if n > 1<<20/(500*100) {
		t.Errorf("%d lists were taken for a bound of 1 MiB", n)
	}
}

// A disk that stops answering holds up no request, no lookup and no
// shutdown. What piles up is bounded, and reaching the bound ends the
// recording.
func TestRecordingNeverWaitsForTheDisk(t *testing.T) {
	for _, where := range []string{"free space", "write"} {
		t.Run(where, func(t *testing.T) {
			stalled, release := make(chan bool, 1), make(chan struct{})
			t.Cleanup(func() { close(release) })
			wait := func(at string) {
				if at == where && len(stalled) > 0 {
					<-release
				}
			}
			r := openRecording(t, RecordOptions{StateDir: recordState(t, nil), MaxQueued: 200 << 10, CloseWait: 100 * time.Millisecond,
				FreeBytes: func(string) (int64, error) { wait("free space"); return 1 << 40, nil },
				Create: func(path string) (io.WriteCloser, error) {
					f, err := os.Create(path)
					return stalledFile{f, func() { wait("write") }}, err
				}})
			h := r.Handler("tailnet", "", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				io.Copy(io.Discard, req.Body)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"code":"ABCD-EFGH"}`)
			}))
			r.settle()
			stalled <- true
			ask := func() {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/send", strings.NewReader(`{"body":"`+strings.Repeat("x", 10<<10)+`"}`)))
				if w.Body.String() != `{"code":"ABCD-EFGH"}` {
					t.Errorf("answered %q", w.Body)
				}
			}
			soon(t, "a request", ask)
			soon(t, "a lookup", func() { r.Resolver(nodeResolver{identity.Node{ID: "n1"}}).WhoIs(t.Context(), "100.64.0.1:1") })
			soon(t, "timed work", func() { r.Timed("sweep") })
			soon(t, "a send", func() {
				c := r.Client("wake", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
				})})
				resp, err := c.Post("https://hooks.example.com/x", "application/json", strings.NewReader("{}"))
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
			})
			if !r.on.Load() {
				t.Fatal("stopped before the queue was full")
			}
			soon(t, "a full queue", func() {
				for range 40 {
					ask()
				}
			})
			if r.on.Load() {
				t.Fatal("still recording with a full queue")
			}
			r.mu.Lock()
			if r.queued > r.maxQueued {
				t.Errorf("%d bytes wait, the bound is %d", r.queued, r.maxQueued)
			}
			r.mu.Unlock()
			soon(t, "the shutdown", func() { r.Stopping(); r.Close() })

			// The disk comes back: what was taken is written in order, each
			// secret before the line with its stand-in, and then the reason.
			release <- struct{}{}
			<-stalled
			for range 200 {
				select {
				case release <- struct{}{}:
				case <-r.done:
				}
			}
			lines := recordedLines(t, r)
			if last := lines[len(lines)-1]; last["reason"] != "queue full" {
				t.Fatalf("last line %v", last)
			}
			introduced, used := map[any]bool{}, 0
			for _, l := range lines {
				if l["type"] == "secret" {
					introduced[l["stand_in"]] = true
				}
				if l["type"] == "request" {
					code := l["answer"].(map[string]any)["json"].(map[string]any)["code"]
					if used++; !introduced[code] {
						t.Errorf("%v is used before its secret line", code)
					}
				}
			}
			if used < 10 {
				t.Errorf("only %d requests were written", used)
			}
		})
	}
}

// Shutdown gives a slow disk its time and no more.
func TestRecordingCloseIsBounded(t *testing.T) {
	release := make(chan struct{})
	var stall atomic.Bool
	r := openRecording(t, RecordOptions{StateDir: recordState(t, nil), CloseWait: 50 * time.Millisecond, FreeBytes: func(string) (int64, error) {
		if stall.Load() {
			<-release
		}
		return 1 << 40, nil
	}})
	stall.Store(true)
	r.Timed("sweep")
	soon(t, "the shutdown", r.Close)
	close(release)
	<-r.done
	if lines := recordedLines(t, r); lines[len(lines)-1]["reason"] != "stopped" {
		t.Fatalf("last line %v", lines[len(lines)-1])
	}
}

// slowBody gives its text and then nothing until it is closed.
type slowBody struct {
	io.Reader
	closed chan struct{}
}

func (b *slowBody) Read(p []byte) (int, error) {
	if n, err := b.Reader.Read(p); err == nil {
		return n, nil
	}
	<-b.closed
	return 0, errors.New("closed")
}
func (b *slowBody) Close() error { close(b.closed); return nil }

// The relay gets an answer's headers when they come, and the recording has
// what the relay then read: nothing, a part, or all of it.
func TestRecordingFollowsTheRelaysReading(t *testing.T) {
	r := openRecording(t, RecordOptions{StateDir: recordState(t, nil)})
	client := func(body io.ReadCloser) *http.Client {
		return r.Client("wake", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 202, Header: http.Header{"Content-Type": {"application/json"}}, Body: body}, nil
		})})
	}
	get := func(name string, body io.ReadCloser) *http.Response {
		resp, err := client(body).Get("https://hooks.example.com/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	soon(t, "a caller that wants no body", func() { get("none", &slowBody{strings.NewReader(`{"id":"x"}`), make(chan struct{})}).Body.Close() })
	soon(t, "a caller that wants the first part", func() {
		resp := get("part", &slowBody{strings.NewReader(`{"id":"x"}`), make(chan struct{})})
		io.ReadFull(resp.Body, make([]byte, 10))
		resp.Body.Close()
	})
	// The AgentMail client takes up to 8 MiB.
	long := `{"text":"` + strings.Repeat("m", 7<<20) + `"}`
	if got, err := io.ReadAll(get("long", io.NopCloser(strings.NewReader(long))).Body); err != nil || string(got) != long {
		t.Fatalf("a long answer: %d bytes, %v", len(got), err)
	}
	failed := errors.New("reset by peer")
	if _, err := io.ReadAll(get("broken", io.NopCloser(io.MultiReader(strings.NewReader(`{"id":"x"}`), errReader{failed}))).Body); !errors.Is(err, failed) {
		t.Fatalf("a broken answer: %v", err)
	}
	r.Close()
	body := io.NopCloser(strings.NewReader("x"))
	if resp := get("after", body); resp.Body != body {
		t.Error("the recorder still wraps answers after the recording ended")
	}

	var got []string
	for _, l := range recordedLines(t, r) {
		if l["type"] == "send" {
			raw, _ := json.Marshal(l["answer"])
			got = append(got, fmt.Sprintf("%v %.30s %d %v", l["status"], raw, len(raw), l["error"]))
		}
	}
	want := []string{`202 null 4 <nil>`, `202 {"json":{"id":"x"}} 19 <nil>`, fmt.Sprintf(`202 {"json":{"text":"mmmmmmmmmmmmm %d <nil>`, 7<<20+20), `202 {"json":{"id":"x"}} 19 failed`}
	if !slices.Equal(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// watchedContext runs check each time the copy asks whether to go on, which
// database/sql also does from goroutines of its own.
type watchedContext struct {
	context.Context
	mu    *sync.Mutex
	check func()
}

func (c watchedContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.check()
	return c.Context.Err()
}

// A start that is cut short leaves nothing that is taken for a recording,
// and the next start removes what is left. The wake settings are never on
// the disk with their secrets, not even for a moment.
func TestUnfinishedStateCopy(t *testing.T) {
	dir := recordState(t, map[string]string{
		"attachments/0123456789abcdef0123": "x",
		"wake.json":                        `{"hook":{"method":"webhook","url":"https://hooks.example.com/PLANTED","bearer_token":"PLANTED-token"}}`,
	})
	all := filepath.Join(dir, RecordingsDir)
	keep := filepath.Join(all, "20200101T000000.000000000Z")
	os.MkdirAll(keep, 0o700)

	// The relay is told to stop at each step of the copy in turn. Before it
	// cleans up, the directory is what a kill would have left.
	left := ""
	for step := 1; ; step++ {
		n := 0
		ctx, stop := context.WithCancel(t.Context())
		r, err := OpenRecording(watchedContext{ctx, &sync.Mutex{}, func() {
			dirs, _ := filepath.Glob(filepath.Join(all, "*"))
			for _, d := range dirs {
				if _, err := os.Stat(filepath.Join(d, "recording.jsonl")); err != nil && d != keep && !strings.HasSuffix(d, partialSuffix) {
					t.Errorf("%s has the name of a finished copy", d)
				}
			}
			filepath.WalkDir(all, func(p string, _ os.DirEntry, _ error) error {
				if raw, _ := os.ReadFile(p); bytes.Contains(raw, []byte("PLANTED")) {
					t.Errorf("%s holds a wake secret during the copy", p)
				}
				return nil
			})
			if n++; n == step {
				stop()
			}
		}}, RecordOptions{StateDir: dir})
		stop()
		if err == nil {
			r.Close()
			if step < 4 {
				t.Fatalf("the copy asked only %d times whether to go on", step-1)
			}
			left = r.Dir()
			break
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if dirs, _ := os.ReadDir(all); len(dirs) != 1 {
			t.Fatalf("step %d left %v", step, dirs)
		}
	}
	cut := filepath.Join(all, "20200102T000000.000000000Z"+partialSuffix)
	if err := os.CopyFS(cut, os.DirFS(left)); err != nil {
		t.Fatal(err)
	}
	openRecording(t, RecordOptions{StateDir: dir}).Close()
	if _, err := os.Stat(cut); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the next start left the unfinished copy: %v", err)
	}
	for _, d := range []string{keep, left} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("the next start removed a finished recording: %v", err)
		}
	}
}

// Whatever the relay keeps out of its own logs when a webhook repeats it is
// kept out of the recording too.
func TestRecordingHidesWhatIsEchoed(t *testing.T) {
	for _, tc := range []struct {
		name, header, value string
		echo                []string
	}{
		{"decoded signing key", "", "", []string{"PLANTED/decoded\"key"}},
		{"encoded signing key", "", "", []string{base64.StdEncoding.EncodeToString([]byte("PLANTED/decoded\"key"))}},
		{"standard signature", "Webhook-Signature", "v1,PLANTEDsig/a+b= v1,PLANTEDtwo/a+b=", []string{"v1,PLANTEDsig/a+b=", "PLANTEDsig/a+b=", "PLANTEDtwo/a+b="}},
		{"HMAC signature", "X-Hub-Signature-256", "sha256=PLANTED0123abcdef", []string{"PLANTED0123abcdef"}},
		{"push signature", "Authorization", "vapid t=PLANTED.jwt.sig, k=public", []string{"PLANTED.jwt.sig"}},
		{"query value", "", "", []string{"PLANTEDquery"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := openRecording(t, RecordOptions{StateDir: recordState(t, map[string]string{
				"wake.json": `{"hook":{"method":"webhook","format":"standard-webhooks","url":"https://hooks.example.com/hook?k=PLANTEDquery","signing_secret":"whsec_` + base64.StdEncoding.EncodeToString([]byte("PLANTED/decoded\"key")) + `"}}`})})
			c := r.Client("wake", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
				raw, _ := json.Marshal(map[string]any{"message": strings.Join(tc.echo, " and ")})
				raw = append(raw[:len(raw)-1], []byte(`,"note":"`+strings.ReplaceAll(strings.ReplaceAll(tc.echo[0], `"`, `\"`), "/", `\/`)+`"}`)...)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
			})})
			for range 2 { // the second answer repeats what the first request had
				req, _ := http.NewRequest("POST", "https://hooks.example.com/hook?k=PLANTEDquery", strings.NewReader("{}"))
				if tc.header != "" {
					req.Header.Set(tc.header, tc.value)
					tc.header = ""
				}
				resp, err := c.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
			r.Close()
			for name, raw := range filesUnder(t, r.Dir()) {
				if bytes.Contains(raw, []byte("PLANTED")) {
					t.Errorf("%s holds it: %s", name, raw[bytes.Index(raw, []byte("PLANTED")):][:40])
				}
			}
		})
	}
}

// Where a send is redirected to is a secret like the address it went to, and
// has the stand-in of the request that follows.
func TestRecordingHidesRedirects(t *testing.T) {
	for _, location := range []string{"https://new.example.org/PLANTED/path", "/PLANTED/path"} {
		r := openRecording(t, RecordOptions{StateDir: recordState(t, nil)})
		n := 0
		c := r.Client("wake", &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
			if n++; n == 1 {
				return &http.Response{StatusCode: 307, Header: http.Header{"Location": {location}}, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
		})})
		resp, err := c.Post("https://hooks.example.com/first", "application/json", strings.NewReader(`{"message":"hi"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		r.Close()
		var to, then any
		for _, l := range recordedLines(t, r) {
			if l["type"] == "send" && l["status"] == 307.0 {
				to = l["answer_headers"].(map[string]any)["Location"].([]any)[0]
			} else if l["type"] == "send" {
				then = l["url"]
			}
		}
		if to == nil || to != then {
			t.Errorf("redirected to %v, then sent to %v", to, then)
		}
		for name, raw := range filesUnder(t, r.Dir()) {
			if bytes.Contains(raw, []byte("PLANTED")) || bytes.Contains(raw, []byte("new.example.org")) {
				t.Errorf("%s holds the address of %s", name, location)
			}
		}
	}
}

// What the recording replaces is replaced in the state too, also in deleted
// rows, so a replayed sign-in still matches its client. Invite codes from
// before they were hashed are gone, as they are from the relay's database.
func TestStateCopyAgreesWithTheRecording(t *testing.T) {
	dir := recordState(t, nil)
	st, err := store.Open(filepath.Join(dir, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	hash := strings.Repeat("ab", 32)
	const plain, secret = "https://app.example.com/cb", "https://app.example.com/cb?k=PLANTED-query"
	for _, q := range []string{
		`CREATE TABLE gw_clients (client_id TEXT, redirect_uris TEXT)`,
		`CREATE TABLE gw_codes (hash TEXT, redirect TEXT, challenge TEXT)`,
		`INSERT INTO gw_clients VALUES ('c', '` + plain + "\n" + secret + `'), ('gone', 'https://app.example.com/?PLANTED-deleted')`,
		`DELETE FROM gw_clients WHERE client_id = 'gone'`,
		`INSERT INTO gw_codes VALUES ('h', '` + secret + `', ''), ('gone', '` + secret + `-deleted', '')`,
		`DELETE FROM gw_codes WHERE hash = 'gone'`,
		`INSERT INTO invites (code, name, expires) VALUES ('PLANTED1', 'old', 1), ('PLANTED2', 'deleted', 1), ('` + hash + `', 'new', 1)`,
		`DELETE FROM invites WHERE name = 'deleted'`,
		`INSERT INTO join_requests (id, node_id, node_key, node_name, code, status, filed_at, expires_at) VALUES ('j', 'n', '', 'mac', 'PLA-NTD', 'pending', 1, 1)`,
	} {
		if _, err := st.DB().Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	st.Close()
	r := openRecording(t, RecordOptions{StateDir: dir})
	h := r.Handler("gateway", "", http.NotFoundHandler())
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/authorize?"+url.Values{"redirect_uri": {secret}}.Encode(), nil))
	r.Handler("admin", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `[{"id":"j","code":"PLA-NTD"}]`)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/admin/join-requests", nil))
	r.Close()
	for name, raw := range filesUnder(t, r.Dir()) {
		for _, s := range []string{"PLANTED", "PLA-NTD"} {
			if bytes.Contains(raw, []byte(s)) {
				t.Errorf("%s holds %.60q", name, raw[bytes.Index(raw, []byte(s)):])
			}
		}
	}
	var redirect, code string
	for _, l := range recordedLines(t, r) {
		if q, ok := l["query"].(map[string]any); ok {
			redirect = q["redirect_uri"].([]any)[0].(string)
		}
		if a, ok := l["answer"].(map[string]any); ok && a["json"] != nil {
			code = a["json"].([]any)[0].(map[string]any)["code"].(string)
		}
		if l["stored"] != nil {
			t.Errorf("a code nobody typed is introduced: %v", l)
		}
	}
	copied, err := store.Open(filepath.Join(r.Dir(), "state", "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	for q, want := range map[string]string{
		`SELECT redirect_uris FROM gw_clients`:   plain + "\n" + redirect,
		`SELECT redirect FROM gw_codes`:          redirect,
		`SELECT group_concat(code) FROM invites`: hash,
		`SELECT code FROM join_requests`:         code,
	} {
		var got string
		if err := copied.DB().QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %q, %v; the recording has %q", q, got, err, want)
		}
	}
}

// Strangers can reach the public gateway. What they send costs the recorder
// bounded memory and little time, and pushes out none of the relay's own
// secrets.
func TestRecordingBoundsStrangers(t *testing.T) {
	r := openRecording(t, RecordOptions{StateDir: recordState(t, map[string]string{
		"wake.json": `{"hook":{"method":"webhook","url":"https://hooks.example.com/hook","bearer_token":"PLANTED-token"}}`})})
	h := r.Handler("gateway", "", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	post := func(path string, form url.Values, bearer string) {
		req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	start := time.Now()
	for i := range 30 {
		post("/token", url.Values{"refresh_token": {strings.Repeat("a", 1<<20-100) + fmt.Sprint(i)}}, "")
		r.settle()
	}
	many := url.Values{}
	for range 20000 {
		many.Add("login_code", fmt.Sprintf("%016x", rand.Uint64()))
		many.Add("redirect_uri", fmt.Sprintf("https://h%x.example.com/v1/poll?x=%x", rand.Uint64(), rand.Uint64()))
		many.Add(fmt.Sprintf("unlisted-%x", rand.Uint64()), "x")
	}
	for range 3 {
		post("/authorize", many, "")
		r.settle()
	}
	for i := range 2000 {
		post("/mcp", nil, fmt.Sprintf("wrong-token-%d", i))
	}
	r.settle()
	if took := time.Since(start); took > 60*time.Second {
		t.Errorf("took %s", took)
	}
	b := r.secrets
	if b.guests.Len() > maxGuests || b.guestBytes > maxGuestBytes || len(b.secrets) > 2*maxGuests || len(b.hosts) > maxGuests+1 || len(b.find.all) > 10*maxGuests {
		t.Errorf("the book holds %d guests in %d bytes, %d secrets, %d hosts and %d strings", b.guests.Len(), b.guestBytes, len(b.secrets), len(b.hosts), len(b.find.all))
	}
	r.Handler("tailnet", "", http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/poll", nil))
	r.Handler("admin", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "sent PLANTED-token")
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	r.Close()
	raw, _ := os.ReadFile(filepath.Join(r.Dir(), "recording.jsonl"))
	if bytes.Contains(raw, []byte("PLANTED")) {
		t.Error("the flood pushed out a wake secret")
	}
	if !bytes.Contains(raw, []byte(`"path":"/v1/poll"`)) {
		t.Error("a stranger's address changed one of the relay's own paths")
	}
	if len(b.find.heads) > len(b.find.all) {
		t.Errorf("%d beginnings for %d strings", len(b.find.heads), len(b.find.all))
	}
}

// Text made to be slow to search is not searched, and then not written.
func TestFinderGivesUp(t *testing.T) {
	var f finder
	for n := 8; n < 2000; n++ {
		f.add(strings.Repeat("a", n)+"b", "x")
	}
	effort := 1 << 20
	if got, ok := f.replace(strings.Repeat("a", 1<<20), &effort); ok {
		t.Fatalf("went through it all: %d bytes", len(got))
	}
}

// The finder replaces what trying every string at every place would.
func TestFinderAgainstTheSlowWay(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	word := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = "ab"[rnd.IntN(2)]
		}
		return string(b)
	}
	var f finder
	have := map[string]string{}
	for i := range 3000 {
		w := word(8 + rnd.IntN(6))
		if with, ok := have[w]; ok && rnd.IntN(2) == 0 {
			f.remove(w)
			delete(have, w)
			_ = with
		} else if !ok {
			have[w] = fmt.Sprintf("<%d>", i)
			f.add(w, have[w])
		}
		text, want := word(60), ""
		for rest := text; rest != ""; {
			best := ""
			for w := range have {
				if len(w) > len(best) && strings.HasPrefix(rest, w) {
					best = w
				}
			}
			if best == "" {
				want, rest = want+rest[:1], rest[1:]
			} else {
				want, rest = want+have[best], rest[len(best):]
			}
		}
		effort := 1 << 30
		if got, ok := f.replace(text, &effort); !ok || got != want {
			t.Fatalf("%s: got %s, want %s", text, got, want)
		}
	}
	for w := range have {
		f.remove(w)
	}
	if len(f.all) != 0 || len(f.heads) != 0 {
		t.Fatalf("%d strings and %d beginnings left", len(f.all), len(f.heads))
	}
}
