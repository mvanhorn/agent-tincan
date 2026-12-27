//go:build tincan_record

package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/store"
)

// recordState makes a state directory with a database and, by name, files.
func recordState(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func openRecording(t *testing.T, o RecordOptions) *Recording {
	t.Helper()
	r, err := OpenRecording(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

// settle waits until what was handed over so far is written.
func (r *Recording) settle() {
	done := make(chan struct{})
	r.record(0, func() { close(done) })
	<-done
}

func recordedLines(t *testing.T, r *Recording) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(r.Dir(), "recording.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var l map[string]any
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			t.Fatalf("line %d: %v", len(out)+1, err)
		}
		out = append(out, l)
	}
	return out
}

// filesUnder reads every file under dir by its path there.
func filesUnder(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[rel] = raw
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// planted makes fake secrets that can be told from anything else, and
// remembers each with its other spellings.
type planted map[string][]string

func (p planted) put(what, s string) string {
	quoted, _ := json.Marshal(s)
	p[what] = []string{s, url.QueryEscape(s), strings.Trim(string(quoted), `"`)}
	return s
}

func (p planted) token(what string) string { return p.put(what, "PLANTED"+rand.Text()) }

func (p planted) url(what string) string {
	tok := rand.Text()
	u := "https://" + strings.ToLower(rand.Text()) + ".example.com/hook/" + tok + "?key=" + rand.Text()
	p.put(what, u)
	p[what] = append(p[what], tok, u[strings.Index(u, "?key=")+5:])
	return u
}

func (p planted) find(t *testing.T, dir string) {
	t.Helper()
	for name, raw := range filesUnder(t, dir) {
		for what, forms := range p {
			for _, f := range forms {
				if bytes.Contains(raw, []byte(f)) {
					t.Errorf("%s holds the %s", name, what)
				}
			}
		}
	}
}

// Every place a secret can be is given a fake one that can be recognized.
// None may reach the recording or the state copy, except the four key files
// record.md says a replay needs.
func TestRecordingHoldsNoPlantedSecret(t *testing.T) {
	p := planted{}
	signing := func(what string) string {
		key := base64.StdEncoding.EncodeToString([]byte("PLANTED" + rand.Text()))
		p.put(what, "whsec_"+key)
		p[what] = append(p[what], key)
		return "whsec_" + key
	}
	k, _ := ecdh.P256().GenerateKey(rand.Reader)
	p256 := p.put("push key", base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()))
	auth := make([]byte, 16)
	rand.Read(auth)
	pushAuth := p.put("push auth", base64.RawURLEncoding.EncodeToString(auth))
	oldP256 := p.put("stored push key", base64.RawURLEncoding.EncodeToString(append([]byte{4}, bytes.Repeat([]byte("PLANTED!"), 8)...)))

	wakeJSON, _ := json.Marshal(map[string]any{
		"hook": map[string]any{"method": "webhook", "url": p.url("wake address"), "bearer_token": p.token("wake bearer token"), "hmac_secret": p.token("wake HMAC secret"),
			"fallback": []any{map[string]any{"method": "webhook", "url": p.url("fallback address"), "format": "standard-webhooks", "signing_secret": signing("fallback signing secret")}}},
		"mail": map[string]any{"method": "email", "email_to": "a@example.com", "agentmail_inbox": "b@example.com", "agentmail_key": p.token("mail key")},
	})
	dir := recordState(t, map[string]string{
		"wake.json":                  string(wakeJSON),
		"tsnet/tailscaled.state":     p.token("node key file"),
		"tsnet-gateway/profile.json": p.token("gateway node key file"),
		"notes.txt":                  p.token("file nobody listed"),
	})
	st, err := store.Open(filepath.Join(dir, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	storedURL := p.url("stored callback address")
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`CREATE TABLE gw_event_subscriptions (id TEXT, callback_url TEXT, signing_secret TEXT, last_error TEXT)`, nil},
		{`INSERT INTO gw_event_subscriptions VALUES ('s1', ?, ?, ?)`, []any{storedURL, signing("stored callback secret"), "Post " + storedURL[:strings.Index(storedURL, "?")] + ": refused"}},
		{`CREATE TABLE gw_codes (hash TEXT, challenge TEXT)`, nil},
		{`INSERT INTO gw_codes VALUES ('h', ?)`, []any{p.token("stored PKCE challenge")}},
		{`INSERT INTO push_subscriptions VALUES ('p1', ?, ?, 'PLAN', 'phone', 'n1', 1, 1)`, []any{p.put("stored push endpoint", "https://web.push.apple.com/"+rand.Text()), oldP256}},
		{`INSERT INTO gw_codes VALUES ('gone', ?)`, []any{p.token("PKCE challenge of a deleted code")}},
		{`DELETE FROM gw_codes WHERE hash = 'gone'`, nil},
		{`CREATE TABLE big (x)`, nil},
		{`INSERT INTO big VALUES (?)`, []any{strings.Repeat("x", 20000) + p.token("deleted overflow page")}},
		{`DROP TABLE big`, nil},
		{`INSERT INTO join_requests (id, node_id, node_key, node_name, status, filed_at, expires_at) VALUES ('j1', 'n1', ?, 'mac', 'open', 1, 1)`, []any{p.put("stored node key", "nodekey:"+rand.Text())}},
	} {
		if _, err := st.DB().Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	r := openRecording(t, RecordOptions{StateDir: dir})
	r.Handler("gateway", "https://gateway.example.net", http.NotFoundHandler())

	// The answer repeats secrets of the request in its text, and has new
	// ones of its own.
	serve := func(surface, method, target, contentType, body string, h http.Header, answerType, answer string, answerHeaders http.Header) {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header = h.Clone()
		if req.Header == nil {
			req.Header = http.Header{}
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		r.Handler(surface, "", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			io.Copy(io.Discard, req.Body)
			for k, v := range answerHeaders {
				w.Header()[k] = v
			}
			w.Header().Set("Content-Type", answerType)
			io.WriteString(w, answer)
		})).ServeHTTP(w, req)
		if w.Body.String() != answer {
			t.Fatalf("%s %s: the recorder changed the answer to %q", method, target, w.Body)
		}
	}
	j := func(v map[string]any) string { raw, _ := json.Marshal(v); return string(raw) }
	const js = "application/json"

	code := p.token("join code")
	serve("tailnet", "POST", "/v1/admin/invite", js, `{"name":"a"}`, nil, js, j(map[string]any{"code": code}), nil)
	serve("tailnet", "POST", "/v1/join", js, j(map[string]any{"code": strings.ToLower(code)}), nil, js, j(map[string]any{"error": "no code " + code + " or " + strings.ToLower(code)}), nil)
	serve("tailnet", "POST", "/v1/admin/connect", js, `{"agent":"chat"}`, nil, js, j(map[string]any{"code": p.token("sign-in code")}), nil)
	hook, bearer := p.url("new wake address"), p.token("new bearer token")
	serve("tailnet", "PUT", "/v1/admin/wake-config/a", js, j(map[string]any{"webhook": hook, "bearer_token": bearer, "signing_secret": signing("new signing secret")}), nil,
		js, j(map[string]any{"error": "Post " + hook + " with " + bearer + " failed"}), nil)
	serve("tailnet", "PUT", "/v1/admin/push/subscription", js, j(map[string]any{"endpoint": p.put("push endpoint", "https://fcm.googleapis.com/fcm/send/"+rand.Text()), "keys": map[string]any{"p256dh": p256, "auth": pushAuth}}), nil, js, `{}`, nil)
	nonce := p.token("decision nonce")
	serve("phone", "GET", "/v1/admin/held", "", "", nil, js, j(map[string]any{"held": []any{map[string]any{"id": "r1", "approve_nonce": nonce}}}), nil)
	serve("phone", "POST", "/v1/admin/requests/r1/approve", js, j(map[string]any{"nonce": nonce}), nil, "text/plain", "stale "+nonce, nil)
	serve("tailnet", "GET", "/v1/whoami", "", "", nil, js, j(map[string]any{"relay_key": p.token("relay key"), "node_key": p.put("node key", "nodekey:"+rand.Text())}), nil)

	verifier := p.token("PKCE verifier") + strings.Repeat("v", 30)
	sum := sha256.Sum256([]byte(verifier))
	challenge := p.put("PKCE challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	state, authCode := p.token("OAuth state"), p.token("authorization code")
	serve("gateway", "GET", "/authorize?"+url.Values{"client_id": {"c"}, "state": {state}, "code_challenge": {challenge}, "surprise": {p.token("unlisted query field")}}.Encode(), "", "", nil, "text/html", "<input value="+state+">", nil)
	serve("gateway", "POST", "/authorize", "application/x-www-form-urlencoded", url.Values{"login_code": {p.token("typed sign-in code")}, "state": {state}, "code_challenge": {challenge}, "extra": {p.token("unlisted form field")}}.Encode(), nil,
		"text/plain", "", http.Header{"Location": {"https://chat.example/cb?" + url.Values{"code": {authCode}, "state": {state}}.Encode()}})
	access, refresh := p.token("access token"), p.token("refresh token")
	serve("gateway", "POST", "/token", "application/x-www-form-urlencoded", url.Values{"code": {authCode}, "code_verifier": {verifier}}.Encode(), nil, js, j(map[string]any{"access_token": access, "refresh_token": refresh}), nil)
	serve("gateway", "POST", "/token", "application/x-www-form-urlencoded", url.Values{"refresh_token": {refresh}, "client_secret": {p.token("client secret")}}.Encode(), nil, js, `{}`, nil)
	callback := p.url("callback address")
	serve("gateway", "POST", "/mcp", js, j(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/subscribe", "params": map[string]any{
		"delivery": map[string]any{"url": callback, "secret": signing("callback secret")}, "callbackUrl": p.url("other callback address"), "surprise": map[string]any{p.token("unlisted name"): []any{p.token("unlisted value")}},
	}}), http.Header{"Authorization": {"Bearer " + access}, "Cookie": {"s=" + p.token("cookie")}, "X-Api-Key": {p.token("unlisted header")}, "Mcp-Session-Id": {p.token("session id")}},
		"text/event-stream", "event: message\ndata: "+j(map[string]any{"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": j(map[string]any{"token": p.token("token inside text"), "odd": p.token("unlisted field inside text")})}}, "message": "sent to " + callback}})+"\n\n", nil)
	serve("gateway", "POST", "/mcp", js, `{"jsonrpc":"2.0"}`, http.Header{"Authorization": {"Basic " + p.token("basic credentials")}}, "text/plain", "unauthorized", nil)
	serve("gateway", "GET", "/"+p.token("unknown path"), "", "", nil, "text/plain", "404 page not found\n", nil)
	serve("tailnet", "POST", "/v1/send", js, `{"body": `+p.token("broken JSON"), nil, "text/plain", "", nil)
	serve("tailnet", "POST", "/v1/send", "application/octet-stream", p.token("binary body"), nil, "image/png", p.token("binary answer"), nil)
	push := p.token("a2a push token")
	serve("gateway", "POST", "/a2a/bob", js, j(map[string]any{"params": map[string]any{"configuration": map[string]any{"taskPushNotificationConfig": map[string]any{"url": p.url("a2a push address"), "token": push}}}}), nil, js, j(map[string]any{"error": map[string]any{"code": -32003, "message": "no push to " + push}}), nil)

	send := func(kind, method, target, contentType, body string, h http.Header, answerType, answer string, fail error) {
		c := r.Client(kind, &http.Client{Transport: roundTripper(func(req *http.Request) (*http.Response, error) {
			if fail != nil {
				return nil, fail
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {answerType}, "Set-Cookie": {p.token("answer cookie")}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
		})})
		req, err := http.NewRequest(method, target, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = h.Clone()
		req.Header.Set("Content-Type", contentType)
		resp, err := c.Do(req)
		if fail != nil {
			if !errors.Is(err, fail) {
				t.Fatalf("the recorder changed the error to %v", err)
			}
			return
		}
		if got, _ := io.ReadAll(resp.Body); string(got) != answer {
			t.Fatalf("the recorder changed the answer to %q", got)
		}
	}
	sent := p.url("sent webhook address")
	send("wake", "POST", sent, js, `{"message":"hi"}`, http.Header{"Authorization": {"Bearer " + p.token("sent bearer")}, "X-Hub-Signature-256": {"sha256=" + p.token("HMAC signature")}, "Webhook-Signature": {"v1," + p.token("webhook signature")}}, js, j(map[string]any{"message": "got " + sent, "token": p.token("answered token")}), nil)
	send("wake", "POST", p.url("failed webhook address"), js, `{}`, http.Header{}, "", "", errors.New("dial "+sent))
	tag := p.token("email tag")
	send("wake", "POST", "https://api.agentmail.to/v0/inboxes/b@example.com/messages/send", js, j(map[string]any{"to": "a@example.com", "subject": "Ask [tincan r1." + tag + "]", "text": "x"}), http.Header{"Authorization": {"Bearer " + p.token("sent mail key")}}, js, `{}`, nil)
	send("wake", "GET", "https://api.agentmail.to/v0/inboxes/b@example.com/messages?page_token="+p.token("page token"), js, "", http.Header{}, js, j(map[string]any{"messages": []any{map[string]any{"subject": "Re: Ask [tincan r1." + tag + "]"}}, "next_page_token": p.token("next page token")}), nil)
	send("push", "POST", p.put("sent push endpoint", "https://web.push.apple.com/"+rand.Text()), "application/octet-stream", p.token("push payload"), http.Header{"Authorization": {"vapid t=" + p.token("push signature")}, "Crypto-Key": {p.token("crypto key")}}, "text/plain", p.token("push answer"), nil)
	proof := p.token("callback challenge")
	send("callback", "POST", callback, js, j(map[string]any{"type": "verification", "challenge": proof}), http.Header{}, js, j(map[string]any{"challenge": proof}), nil)

	r.Resolver(nodeResolver{identity.Node{ID: "n1", Name: "mac", Key: p.put("looked-up node key", "nodekey:"+rand.Text())}}).WhoIs(context.Background(), "100.64.0.1:9")
	r.Close()

	if len(p) < 55 {
		t.Fatalf("only %d secrets planted", len(p))
	}
	p.find(t, r.Dir())
	lines := recordedLines(t, r)
	if last := lines[len(lines)-1]; last["reason"] != "stopped" {
		t.Fatalf("last line %v", last)
	}
	var names []string
	for name := range filesUnder(t, filepath.Join(r.Dir(), "state")) {
		names = append(names, name)
	}
	slices.Sort(names)
	if want := []string{"relay.db", "wake.json"}; !slices.Equal(names, want) {
		t.Fatalf("state copy has %v, want %v", names, want)
	}
}

type nodeResolver struct{ n identity.Node }

func (r nodeResolver) WhoIs(context.Context, string) (identity.Node, error) { return r.n, nil }

// What a replay needs stays: listed fields as they were, and stand-ins that
// pass the checks of the real thing.
func TestRecordingKeepsListedFields(t *testing.T) {
	r := openRecording(t, RecordOptions{StateDir: recordState(t, nil)})
	h := r.Handler("tailnet", "", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		NoteAgent(req.Context(), "alpha")
		io.Copy(io.Discard, req.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"r1","to":"beta","code":"ABCDEFGH","surprise":1}`)
	}))
	req := httptest.NewRequest("POST", "/v1/send?limit=3", strings.NewReader(`{"to":"beta","body":"hello","attachments":[]}`))
	req.RemoteAddr = "100.64.0.1:5"
	req.Header.Set("X-Tincan-Agent", "alpha")
	h.ServeHTTP(httptest.NewRecorder(), req)
	r.Close()
	var got map[string]any
	for _, l := range recordedLines(t, r) {
		if l["type"] == "request" {
			got = l
		}
	}
	delete(got, "at")
	delete(got, "end")
	raw, _ := json.Marshal(got)
	want := `{"agent":"alpha","answer":{"json":{"code":"tincan-test-join-code-000001","id":"r1","tincan_unlisted_1":null,"to":"beta"}},"answer_headers":{"Content-Type":["application/json"]},` +
		`"body":{"json":{"attachments":[],"body":"hello","to":"beta"}},"from":"100.64.0.1:5","headers":{"Host":["example.com"],"X-Tincan-Agent":["alpha"]},"hidden":1,"method":"POST","n":1,` +
		`"path":"/v1/send","query":{"limit":["3"]},"status":201,"surface":"tailnet","type":"request"}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
}

// Everything a recording writes is for its owner only.
func TestRecordingIsPrivate(t *testing.T) {
	dir := recordState(t, map[string]string{"attachments/0123456789abcdef0123": "x", "relay.key": "k"})
	os.Chmod(filepath.Join(dir, "relay.key"), 0o644)
	os.Mkdir(filepath.Join(dir, RecordingsDir), 0o755)
	r := openRecording(t, RecordOptions{StateDir: dir})
	r.Close()
	seen := 0
	filepath.WalkDir(filepath.Join(dir, RecordingsDir), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		fi, _ := d.Info()
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Errorf("%s is mode %o", p, perm)
		}
		seen++
		return nil
	})
	if seen < 7 {
		t.Fatalf("looked at %d files and directories", seen)
	}
}

// Reaching the size limit, the free-space reserve or a failed write ends the
// recording with the reason, and the relay goes on answering.
func TestRecordingStopsAndTheRelayDoesNot(t *testing.T) {
	var free atomic.Int64
	free.Store(1 << 40)
	for _, tc := range []struct {
		name, reason string
		opts         RecordOptions
		during       func()
	}{
		{"size limit", "size limit", RecordOptions{MaxBytes: 1 << 20}, func() {}},
		{"disk reserve", "disk reserve", RecordOptions{Reserve: 1 << 30, FreeBytes: func(string) (int64, error) { return free.Load(), nil }}, func() { free.Store(1<<30 - 1) }},
		{"failed write", "failed", RecordOptions{Create: func(string) (io.WriteCloser, error) { return &failingFile{good: 1}, nil }}, func() {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.StateDir = recordState(t, nil)
			r := openRecording(t, tc.opts)
			h := r.Handler("tailnet", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") }))
			tc.during()
			for i := 0; r.on.Load() || i < 20; i++ {
				if i == 100000 {
					t.Fatal("still recording")
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
				r.Timed("sweep")
				if w.Body.String() != "ok" {
					t.Fatalf("request %d: %q", i, w.Body)
				}
			}
			r.Close()
			if tc.name == "failed write" {
				return // nothing more could be written
			}
			lines := recordedLines(t, r)
			if last := lines[len(lines)-1]; last["type"] != "end" || last["reason"] != tc.reason {
				t.Fatalf("last line %v, want reason %q", last, tc.reason)
			}
			if size, _ := treeSize(r.Dir()); tc.reason == "size limit" && size > r.max+200 {
				t.Fatalf("%d bytes written, limit %d", size, r.max)
			}
		})
	}
}

// failingFile takes good writes and then none.
type failingFile struct{ good int }

func (f *failingFile) Write(p []byte) (int, error) {
	if f.good--; f.good < 0 {
		return 0, errors.New("disk failed")
	}
	return len(p), nil
}
func (f *failingFile) Close() error { return nil }

// Each start makes a recording with a state copy of its own, and all of them
// count toward the limit.
func TestRecordingAfterARestart(t *testing.T) {
	dir := recordState(t, nil)
	first := openRecording(t, RecordOptions{StateDir: dir})
	first.Timed("sweep")
	first.settle()
	before := filesUnder(t, first.Dir()) // no Close: the relay was killed
	second := openRecording(t, RecordOptions{StateDir: dir})
	if first.Dir() == second.Dir() {
		t.Fatal("the second start wrote to the first recording")
	}
	first.settle()
	if second.size <= first.size {
		t.Fatalf("the second start counts %d bytes, the first alone had %d", second.size, first.size)
	}
	for name, raw := range filesUnder(t, first.Dir()) {
		if !bytes.Equal(raw, before[name]) {
			t.Errorf("the second start changed %s of the first", name)
		}
	}
	all, _ := treeSize(filepath.Join(dir, RecordingsDir))
	if _, err := OpenRecording(t.Context(), RecordOptions{StateDir: dir, MaxBytes: all + 1}); err == nil {
		t.Fatal("a start past the limit records")
	}
	if left, _ := os.ReadDir(filepath.Join(dir, RecordingsDir)); len(left) != 2 {
		t.Fatalf("%d recordings, want the first two", len(left))
	}
}

// A relay that was killed leaves its last writes only in the write-ahead
// log. The copy has them, in one file.
func TestStateCopyAfterACrash(t *testing.T) {
	live := t.TempDir()
	st, err := store.Open(filepath.Join(live, "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i := range 50 {
		if _, err := st.DB().Exec(`INSERT INTO invites (code, name, expires) VALUES (?, ?, 1)`, fmt.Sprintf("%064x", i), "a"); err != nil {
			t.Fatal(err)
		}
	}
	// What a kill leaves is the files as they are while the database is open.
	dir := t.TempDir()
	for _, name := range []string{"relay.db", "relay.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(live, name))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(dir, name), raw, 0o600)
	}
	mainOnly := t.TempDir()
	raw, _ := os.ReadFile(filepath.Join(dir, "relay.db"))
	os.WriteFile(filepath.Join(mainOnly, "relay.db"), raw, 0o600)

	count := func(path string) (n int) {
		s, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.DB().QueryRow(`SELECT COUNT(*) FROM invites`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(filepath.Join(mainOnly, "relay.db")); n != 0 {
		t.Fatalf("the main file alone has %d rows: this is not a crash", n)
	}
	r := openRecording(t, RecordOptions{StateDir: dir})
	r.Close()
	copied := filepath.Join(r.Dir(), "state")
	if _, err := os.Stat(filepath.Join(copied, "relay.db-wal")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the copy still has a write-ahead log: %v", err)
	}
	if n := count(filepath.Join(copied, "relay.db")); n != 50 {
		t.Fatalf("the copy has %d of 50 rows", n)
	}
	if n := count(filepath.Join(dir, "relay.db")); n != 50 {
		t.Fatalf("the relay's own database has %d of 50 rows", n)
	}
}

// A copy that fails part way, or would not fit, leaves nothing behind.
func TestStateCopyFails(t *testing.T) {
	blob := "attachments/0123456789abcdef0123"
	for name, tc := range map[string]struct {
		damage func(dir string)
		opts   RecordOptions
	}{
		"unreadable attachment": {damage: func(dir string) { os.Chmod(filepath.Join(dir, blob), 0) }},
		"damaged database":      {damage: func(dir string) { os.WriteFile(filepath.Join(dir, "relay.db"), bytes.Repeat([]byte("x"), 8192), 0o600) }},
		"no room":               {opts: RecordOptions{Reserve: 100, FreeBytes: func(string) (int64, error) { return 101, nil }}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := recordState(t, map[string]string{blob: "x"})
			if tc.damage != nil {
				tc.damage(dir)
			}
			tc.opts.StateDir = dir
			r, err := OpenRecording(t.Context(), tc.opts)
			if err == nil || r != nil {
				t.Fatalf("recording %v, error %v", r, err)
			}
			if left, _ := os.ReadDir(filepath.Join(dir, RecordingsDir)); len(left) != 0 {
				t.Fatalf("left %v behind", left)
			}
		})
	}
}
