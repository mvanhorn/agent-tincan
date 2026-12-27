//go:build tincan_record

package cli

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
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/relay"
)

// recordMachines are the made-up tailnet machines of the recorded relay, by
// address. "stranger" has an address Tailscale does not know.
var recordMachines = map[string]string{"laptop": "100.64.0.1", "server": "100.64.0.2", "box": "100.64.0.3", "stranger": "100.64.0.9"}

// loopTailnet serves a relay on loopback, one port per machine, and shows
// the relay each caller's tailnet address.
type loopTailnet struct {
	urls  map[string]string
	conns chan net.Conn
	lns   []net.Listener
	once  sync.Once
	done  chan struct{}
	tls   net.Listener
}

func newLoopTailnet(t *testing.T) *loopTailnet {
	l := &loopTailnet{urls: map[string]string{}, conns: make(chan net.Conn), done: make(chan struct{})}
	for name, ip := range recordMachines {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		l.lns = append(l.lns, ln)
		l.urls[name] = "http://" + ln.Addr().String()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				port := c.RemoteAddr().(*net.TCPAddr).Port
				select {
				case l.conns <- callerConn{c, &net.TCPAddr{IP: net.ParseIP(ip), Port: port}}:
				case <-l.done:
					c.Close()
				}
			}
		}()
	}
	var err error
	if l.tls, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	return l
}

type callerConn struct {
	net.Conn
	from net.Addr
}

func (c callerConn) RemoteAddr() net.Addr { return c.from }

// callerListener gives every connection one caller address.
type callerListener struct {
	net.Listener
	ip string
}

func (l callerListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return callerConn{c, &net.TCPAddr{IP: net.ParseIP(l.ip), Port: c.RemoteAddr().(*net.TCPAddr).Port}}, nil
}

func (l *loopTailnet) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *loopTailnet) Close() error {
	l.once.Do(func() {
		close(l.done)
		for _, ln := range l.lns {
			ln.Close()
		}
	})
	return nil
}

func (l *loopTailnet) Addr() net.Addr { return l.lns[0].Addr() }

func recordNode(name string) identity.Node {
	return identity.Node{ID: "n" + name, Name: name, User: "owner@example.com", Key: "nodekey:SECRET" + name,
		Addrs: []netip.Addr{netip.MustParseAddr(recordMachines[name])}, DNSName: name + ".test.ts.net"}
}

func (l *loopTailnet) WhoIs(_ context.Context, addr string) (identity.Node, error) {
	host, _, _ := net.SplitHostPort(addr)
	for name, ip := range recordMachines {
		if ip == host && name != "stranger" {
			return recordNode(name), nil
		}
	}
	return identity.Node{}, errors.New("whois: no match for IP")
}

func (l *loopTailnet) LookupNode(_ context.Context, id string) (identity.Node, bool, error) {
	name := strings.TrimPrefix(id, "n")
	if _, ok := recordMachines[name]; !ok || name == "stranger" {
		return identity.Node{}, false, nil
	}
	return recordNode(name), true, nil
}

func (l *loopTailnet) Peers(context.Context) ([]identity.Peer, error) {
	return []identity.Peer{{Node: recordNode("server"), Online: true, Self: true}, {Node: recordNode("laptop"), Online: true}, {Node: recordNode("box")}}, nil
}

func (l *loopTailnet) NodeOnline(_ context.Context, id string) (bool, bool, error) {
	return id != "nbox", true, nil
}
func (l *loopTailnet) SelfNode(context.Context) (identity.Node, error) {
	return recordNode("server"), nil
}
func (l *loopTailnet) SelfURLs(context.Context, int) []string {
	return []string{"http://relay.test.ts.net"}
}
func (l *loopTailnet) SelfNames(context.Context) []string { return []string{"127.0.0.1"} }
func (l *loopTailnet) ListenTLS(context.Context) (net.Listener, string, error) {
	return callerListener{l.tls, recordMachines["laptop"]}, "phone.test.ts.net", nil
}

// outside plays every service the relay sends to: webhooks, AgentMail, push
// services and event callbacks. Nothing leaves the process.
type outside struct {
	mu     sync.Mutex
	got    []*http.Request
	bodies []string
	mail   []map[string]any
	// moved is where the signed webhook redirects to.
	moved string
}

func (o *outside) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.got, o.bodies = append(o.got, r), append(o.bodies, string(body))
	redirect := func(code int, to string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Location": {to}}, Body: http.NoBody, Request: r}, nil
	}
	answer := func(code int, v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw)), Request: r}, nil
	}
	path := r.URL.Path
	switch {
	case r.URL.Host == "down.example.com":
		return nil, errors.New("dial tcp: connection refused")
	case r.URL.Host == "web.push.apple.com":
		return answer(201, map[string]any{})
	case r.URL.Host == "signed.example.com":
		return redirect(307, o.moved)
	case r.URL.Host == "away.example.com":
		return redirect(302, "https://away.example.com/elsewhere")
	case r.URL.Host == "landed.example.com":
		// Some receivers repeat what they were sent.
		_, sig, _ := strings.Cut(r.Header.Get("Webhook-Signature"), ",")
		return answer(200, map[string]any{"message": "woken by " + sig})
	case r.URL.Host != "api.agentmail.to":
		var in struct{ Challenge string }
		if json.Unmarshal(body, &in) == nil && in.Challenge != "" {
			return answer(200, map[string]any{"challenge": in.Challenge})
		}
		return answer(200, map[string]any{"message": "woken", "id": "run-1234567890"})
	case strings.HasSuffix(path, "/messages/send") || strings.HasSuffix(path, "/reply"):
		return answer(200, map[string]any{"message_id": fmt.Sprintf("<m%d@example.com>", len(o.got)), "thread_id": "t1"})
	case strings.HasSuffix(path, "/messages"):
		return answer(200, map[string]any{"messages": o.mail})
	}
	for _, m := range o.mail {
		if strings.HasSuffix(path, "/"+m["message_id"].(string)) {
			return answer(200, m)
		}
	}
	return answer(404, map[string]any{"message": "not found"})
}

// sent reports how many requests went to host, and the last one's body.
func (o *outside) sent(host string) (n int, body string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, r := range o.got {
		if r.URL.Host == host && !strings.HasSuffix(r.URL.Path, "/messages") {
			n, body = n+1, o.bodies[i]
		}
	}
	return n, body
}

// outsideTap puts outside behind another tap's clients.
type outsideTap struct {
	relay.Tap
	world *outside
}

func (o outsideTap) Client(kind string, c *http.Client) *http.Client {
	return o.Tap.Client(kind, withTransport(c, o.world))
}

// recordedRelay runs the relay command on dir until stop, on loopback.
type recordedRelay struct {
	t       *testing.T
	dir     string
	net     *loopTailnet
	gateway string
	stop    func()
	queued  map[*client.Relay][]envelope.Request
}

func startRecordedRelay(t *testing.T, dir string, open func(context.Context, relayFlags) relay.Recorder) *recordedRelay {
	t.Helper()
	return startRelayWith(t, dir, open, "--admin", "laptop", "--chatgpt-gateway", "--reply-grace", "1s")
}

func startRelayWith(t *testing.T, dir string, open func(context.Context, relayFlags) relay.Recorder, flags ...string) *recordedRelay {
	t.Helper()
	r := &recordedRelay{t: t, dir: dir, queued: map[*client.Relay][]envelope.Request{}, net: newLoopTailnet(t)}
	gln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.gateway = "http://" + gln.Addr().String()
	openRecorder = open
	openRelayNet = func(context.Context, relayFlags, string) (net.Listener, relayResolver, func(), error) {
		return r.net, r.net, func() { r.net.Close() }, nil
	}
	openGatewayNet = func(context.Context, relayFlags) (net.Listener, string, func(), error) {
		return gln, r.gateway, func() {}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := relayCmd()
	cmd.SetArgs(append([]string{"--state-dir", dir}, flags...))
	ready := r.gateway + "/.well-known/oauth-authorization-server" // the gateway starts last
	if !slices.Contains(flags, "--chatgpt-gateway") {
		ready = r.net.urls["laptop"] + "/healthz"
	}
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	r.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("relay: %v", err)
		}
	})
	t.Cleanup(r.stop)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get(ready); err == nil {
			resp.Body.Close()
			return r
		}
		select {
		case err := <-done:
			done <- err
			t.Fatalf("relay ended at start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("relay did not start")
		}
	}
}

func (r *recordedRelay) as(machine, agent string) *client.Relay {
	r.t.Helper()
	c, err := client.NewRelayFor(client.Config{Relay: r.net.urls[machine], Agent: agent})
	r.must(err)
	return c
}

func (r *recordedRelay) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// take polls until c gets a request, and claims it. A poll can bring
// several; the others wait for the next take.
func (r *recordedRelay) take(c *client.Relay) envelope.Request {
	r.t.Helper()
	for range 10 {
		if q := r.queued[c]; len(q) > 0 {
			r.queued[c] = q[1:]
			req, err := c.Claim(r.t.Context(), q[0].ID)
			r.must(err)
			return req
		}
		in, err := c.Poll(r.t.Context(), 5*time.Second)
		r.must(err)
		r.queued[c] = in.Requests
	}
	r.t.Fatal("no request came")
	return envelope.Request{}
}

func (r *recordedRelay) reply(c *client.Relay, id, text string) {
	r.t.Helper()
	_, err := c.Reply(r.t.Context(), id, text, envelope.StatusAnswered)
	r.must(err)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(75 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// signIn connects a gateway agent the way a web app does and returns its
// tokens and client id. It adds every secret it handles to secrets.
func (r *recordedRelay) signIn(name string, secrets map[string]string) (access, refresh, clientID string) {
	r.t.Helper()
	var con struct{ Code string }
	r.must(r.as("laptop", "").Raw(r.t.Context(), "POST", "/v1/admin/connect", map[string]any{"name": name}, &con))
	const redirect = "https://chat.example.com/oauth/callback"
	post := func(path string, form url.Values, out any) *http.Response {
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.PostForm(r.gateway+path, form)
		r.must(err)
		defer resp.Body.Close()
		if out != nil {
			r.must(json.NewDecoder(resp.Body).Decode(out))
		}
		return resp
	}
	resp, err := http.Post(r.gateway+"/register", "application/json", strings.NewReader(`{"redirect_uris":["`+redirect+`"],"client_name":"Chat"}`))
	r.must(err)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	r.must(json.NewDecoder(resp.Body).Decode(&reg))
	resp.Body.Close()
	verifier, state := "verifier-"+rand.Text()+rand.Text(), "state-"+rand.Text()
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	form := url.Values{"client_id": {reg.ClientID}, "redirect_uri": {redirect}, "code_challenge": {challenge}, "state": {state}}
	page := url.Values{"response_type": {"code"}, "code_challenge_method": {"S256"}}
	maps.Copy(page, form)
	resp, err = http.Get(r.gateway + "/authorize?" + page.Encode())
	r.must(err)
	resp.Body.Close()
	form.Set("login_code", con.Code)
	loc, err := post("/authorize", form, nil).Location()
	r.must(err)
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	post("/token", url.Values{"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "client_id": {reg.ClientID}, "redirect_uri": {redirect}, "code_verifier": {verifier}}, &tok)
	if tok.Access == "" {
		r.t.Fatal("no access token")
	}
	for k, v := range map[string]string{"sign-in code": con.Code, "authorization code": loc.Query().Get("code"), "PKCE verifier": verifier, "PKCE challenge": challenge,
		"OAuth state": state, "access token": tok.Access, "refresh token": tok.Refresh} {
		secrets[name+" "+k] = v
	}
	return tok.Access, tok.Refresh, reg.ClientID
}

type bearerTransport string

func (b bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(req)
}

func (r *recordedRelay) mcp(token string) *mcp.ClientSession {
	r.t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "chat"}, nil).Connect(r.t.Context(), &mcp.StreamableClientTransport{Endpoint: r.gateway + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport(token)}}, nil)
	r.must(err)
	return cs
}

func (r *recordedRelay) tool(cs *mcp.ClientSession, name string, args map[string]any) string {
	r.t.Helper()
	res, err := cs.CallTool(r.t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	r.must(err)
	raw, _ := json.Marshal(res.Content)
	if res.IsError {
		r.t.Fatalf("%s: %s", name, raw)
	}
	return string(raw)
}

func (r *recordedRelay) subscribe(token, event, callback, secret string) {
	r.t.Helper()
	if raw := r.trySubscribe(token, event, callback, secret); !strings.Contains(raw, "subscriptionId") {
		r.t.Fatalf("subscribe: %s", raw)
	}
}

func (r *recordedRelay) trySubscribe(token, event, callback, secret string) string {
	r.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/subscribe", "params": map[string]any{"name": event, "callbackUrl": callback, "secret": secret}})
	req, _ := http.NewRequest("POST", r.gateway+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	r.must(err)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}

// stream reads events of a gateway agent until the one that happen causes, and
// hangs up.
func (r *recordedRelay) stream(token, event string, happen func()) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), 20*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "events/stream", "params": map[string]any{"name": event}})
	req, _ := http.NewRequestWithContext(ctx, "POST", r.gateway+"/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	r.must(err)
	defer resp.Body.Close()
	happen()
	for lines := bufio.NewScanner(resp.Body); lines.Scan(); {
		if strings.HasPrefix(lines.Text(), "data:") && strings.Contains(lines.Text(), "request_id") {
			return
		}
	}
	r.t.Fatal("the stream ended without the event")
}

func newSigningSecret() string {
	return "whsec_" + base64.StdEncoding.EncodeToString([]byte(rand.Text()))
}

// A relay with a past is recorded while it does each kind of thing it does,
// then a second one replays the recording from a copy of the starting state
// with no network, a made-up clock and stand-ins for everything outside. The
// second must send the same, answer the same and end with the same rows.
func TestRecordingReplays(t *testing.T) {
	skipOnWindows(t, skipRelayHost)
	t.Setenv("TINCAN_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	oldNet, oldGateway, oldRecorder := openRelayNet, openGatewayNet, openRecorder
	t.Cleanup(func() { openRelayNet, openGatewayNet, openRecorder = oldNet, oldGateway, oldRecorder })

	dir, world, secrets := relayStateDir(t), &outside{moved: "https://landed.example.com/in/" + rand.Text()}, map[string]string{}
	secrets["address a webhook moved to"] = world.moved
	secret := func(what, v string) string { secrets[what] = v; return v }
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wakeCfg, _ := json.Marshal(map[string]any{
		"hook": map[string]any{"method": "webhook", "url": secret("wake address", "https://hooks.example.com/hook/"+rand.Text()+"?k="+rand.Text()), "bearer_token": secret("wake bearer", rand.Text()), "hmac_secret": secret("wake HMAC secret", rand.Text())},
		"post": map[string]any{"method": "email", "email_to": "post@example.com", "agentmail_inbox": "tincan@example.com", "agentmail_key": secret("mail key", rand.Text()), "include_requests": true},
	})
	write("wake.json", string(wakeCfg))
	write("approval.json", `{"gate":{"careful":{"from":"*"}}}`)

	// Before the recording: a team, a sign-in, an unused invite, an ask that
	// was emailed, one whose webhook is unanswered, and a schedule.
	past := startRecordedRelay(t, dir, func(context.Context, relayFlags) relay.Recorder {
		return relay.Recorder{Tap: outsideTap{relay.Recorder{}, world}}
	})
	ctx := t.Context()
	admin := past.as("laptop", "")
	for name, machine := range map[string]string{"alpha": "laptop", "beta": "server", "hook": "box", "post": "box", "careful": "server"} {
		code, err := admin.Invite(ctx, name)
		past.must(err)
		_, err = past.as(machine, name).Join(ctx, code)
		past.must(err)
	}
	oldInvite, err := admin.Invite(ctx, "gamma")
	past.must(err)
	secret("invite from before", oldInvite)
	access, refresh, clientID := past.signIn("chat", secrets)
	past.subscribe(access, "inbox.request", secret("callback address", "https://events.example.com/cb/"+rand.Text()), secret("callback secret", newSigningSecret()))
	key, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	rand.Read(auth)
	past.must(admin.Raw(ctx, "PUT", "/v1/admin/push/subscription", map[string]any{"endpoint": secret("push endpoint", "https://web.push.apple.com/"+rand.Text()),
		"keys": map[string]any{"p256dh": secret("push key", base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())), "auth": secret("push auth", base64.RawURLEncoding.EncodeToString(auth))}}, nil))
	alpha := past.as("laptop", "alpha")
	hookAsk, err := alpha.Send(ctx, "hook", "from before the restart", envelope.KindAsk, "", false)
	past.must(err)
	mailAsk, err := alpha.Send(ctx, "post", "answer me by mail", envelope.KindAsk, "", false)
	past.must(err)
	waitFor(t, "the request email", func() bool { n, _ := world.sent("api.agentmail.to"); return n > 0 })
	_, mailed := world.sent("api.agentmail.to")
	var mail struct{ Subject string }
	json.Unmarshal([]byte(mailed), &mail)
	if !strings.Contains(mail.Subject, "[tincan "+mailAsk.ID+".") {
		t.Fatalf("subject %q", mail.Subject)
	}
	secret("email tag", strings.TrimSuffix(mail.Subject[strings.Index(mail.Subject, ".")+1:], "]"))
	_, err = client.ScheduleAsk(ctx, alpha, client.ScheduledAsk{To: "beta", Body: "on schedule", At: time.Now().Add(12 * time.Second)})
	past.must(err)
	past.stop()
	world.mu.Lock()
	world.mail = []map[string]any{{"message_id": "<reply-1@example.com>", "thread_id": "t1", "from": "Post <post@example.com>", "subject": "Re: " + mail.Subject,
		"labels": []string{"received"}, "timestamp": time.Now().UTC().Format(time.RFC3339), "extracted_text": "answered by mail"}}
	world.mu.Unlock()

	// The recording.
	var rec *relay.Recording
	now := startRecordedRelay(t, dir, func(ctx context.Context, f relayFlags) relay.Recorder {
		r := oldRecorder(ctx, f)
		rec, _ = r.Tap.(*relay.Recording)
		if rec == nil {
			t.Error("the relay started without a recording")
			return r
		}
		return relay.Recorder{Tap: outsideTap{rec, world}}
	})
	admin, alpha = now.as("laptop", ""), now.as("laptop", "alpha")
	beta, gamma := now.as("server", "beta"), now.as("server", "gamma")

	// Joins: the old invite, typed in lower case; a new one; a wrong one; a
	// machine Tailscale does not know.
	_, err = gamma.Join(ctx, strings.ToLower(oldInvite))
	now.must(err)
	code, err := admin.InviteKind(ctx, "delta", "hermes")
	now.must(err)
	_, err = now.as("box", "delta").Join(ctx, secret("new invite", code))
	now.must(err)
	if _, err := now.as("box", "nobody").Join(ctx, secret("mistyped code", rand.Text())); err == nil {
		t.Fatal("a wrong code joined")
	}
	if _, err := now.as("stranger", "beta").WhoAmI(ctx); err == nil {
		t.Fatal("a stranger was answered")
	}

	// The answer has a long word, a word with digits and one like an id, none
	// of which the relay made.
	const twoLines = "two incontrovertibly short lines of build a1b2c3d4 at 0123456789abcdef0123, read in 5s"
	// A question with a file, held polls on both sides, and an answer.
	up, err := alpha.UploadAttachment(ctx, "notes.txt", "text/plain", strings.NewReader("line one\nline two\n"), 18)
	now.must(err)
	answered := make(chan error, 1)
	go func() {
		in, err := beta.Poll(ctx, 20*time.Second)
		if err != nil || len(in.Requests) != 1 {
			answered <- fmt.Errorf("poll: %v, %d requests", err, len(in.Requests))
			return
		}
		id := in.Requests[0].ID
		_, err = beta.Claim(ctx, id)
		err = errors.Join(err, beta.Progress(ctx, id, "reading it"))
		var file bytes.Buffer
		_, derr := beta.DownloadAttachment(ctx, up.ID, &file)
		time.Sleep(time.Second)
		_, rerr := beta.Reply(ctx, id, twoLines, envelope.StatusAnswered)
		answered <- errors.Join(err, derr, rerr)
	}()
	time.Sleep(500 * time.Millisecond)
	res, err := alpha.AskAttached(ctx, "beta", "how many lines?", "", []string{up.ID}, 20*time.Second, false)
	now.must(err)
	now.must(<-answered)
	if res.Reply == nil || res.Reply.Body != twoLines {
		t.Fatalf("answer %+v", res)
	}
	now.must(alpha.AckReplies(ctx, []string{res.Request.ID}))

	// The gateway: an old sign-in, its refresh, a new one, and a bad token.
	cs := now.mcp(access)
	asked := now.tool(cs, "ask", map[string]any{"to": "beta", "message": "from the web", "wait_seconds": 1})
	req := now.take(beta)
	now.reply(beta, req.ID, "to the web")
	if !strings.Contains(asked, req.ID) {
		t.Fatalf("ask said %s", asked)
	}
	now.tool(cs, "get_reply", map[string]any{"request_id": req.ID})
	cs.Close()
	resp, err := http.PostForm(now.gateway+"/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}})
	now.must(err)
	var fresh struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	now.must(json.NewDecoder(resp.Body).Decode(&fresh))
	resp.Body.Close()
	secret("refreshed access token", fresh.Access)
	secret("refreshed refresh token", fresh.Refresh)
	if _, err := alpha.Send(ctx, "chat", "an event for the web app", envelope.KindAsk, "", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the event callback", func() bool { n, _ := world.sent("events.example.com"); return n >= 2 })
	cs = now.mcp(fresh.Access)
	now.tool(cs, "check_inbox", nil)
	cs.Close()
	access2, _, _ := now.signIn("web", secrets)
	now.subscribe(access2, "request.replied", secret("second callback address", "https://other.example.com/cb/"+rand.Text()+"?t="+rand.Text()), secret("second callback secret", newSigningSecret()))
	// This callback only redirects, which the relay refuses to follow.
	if raw := now.trySubscribe(access2, "inbox.request", secret("third callback address", "https://away.example.com/cb/"+rand.Text()), newSigningSecret()); strings.Contains(raw, "subscriptionId") {
		t.Fatalf("subscribed a callback that redirects: %s", raw)
	}
	cs = now.mcp(access2)
	now.tool(cs, "list_agents", nil)
	cs.Close()
	now.stream(access2, "inbox.request", func() {
		_, err := alpha.Send(ctx, "web", "an event for a stream", envelope.KindAsk, "", false)
		now.must(err)
	})
	bad, _ := http.NewRequest("POST", now.gateway+"/mcp", strings.NewReader(`{}`))
	bad.Header.Set("Authorization", "Bearer "+secret("bad token", rand.Text()))
	resp, err = http.DefaultClient.Do(bad)
	now.must(err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %d", resp.StatusCode)
	}

	// Wakes: the one owed from before, a new signed webhook, and one that
	// cannot be reached.
	hook := now.as("box", "hook")
	waitFor(t, "the resumed wake", func() bool { n, _ := world.sent("hooks.example.com"); return n >= 2 })
	if got := now.take(hook); got.ID != hookAsk.ID {
		t.Fatalf("hook got %s", got.ID)
	}
	now.reply(hook, hookAsk.ID, "late but here")
	now.must(admin.Raw(ctx, "PUT", "/v1/admin/wake-config/gamma", map[string]any{"webhook": secret("new wake address", "https://signed.example.com/"+rand.Text()), "format": "standard-webhooks", "signing_secret": secret("signing secret", newSigningSecret())}, nil))
	now.must(admin.Raw(ctx, "PUT", "/v1/admin/wake-config/delta", map[string]any{"webhook": secret("dead wake address", "https://down.example.com/"+rand.Text()), "bearer_token": secret("new wake bearer", rand.Text())}, nil))
	for _, to := range []string{"gamma", "delta"} {
		_, err := alpha.Send(ctx, to, "wake up", envelope.KindAsk, "", true)
		now.must(err)
	}
	for _, host := range []string{"signed.example.com", "landed.example.com", "down.example.com"} {
		waitFor(t, "the wake of "+host, func() bool { n, _ := world.sent(host); return n > 0 })
	}
	now.reply(gamma, now.take(gamma).ID, "awake")

	// Mail: the answer to the email from before is found by a poll.
	waitFor(t, "the mailed answer", func() bool {
		time.Sleep(time.Second)
		got, err := alpha.Get(ctx, mailAsk.ID, 0)
		return err == nil && got.Reply != nil && got.Reply.Body == "answered by mail"
	})

	// An ask that waits for the owner, an alert to the phone, and a tap.
	held, err := alpha.Send(ctx, "careful", "may I?", envelope.KindAsk, "", false)
	now.must(err)
	waitFor(t, "the phone alert", func() bool { n, _ := world.sent("web.push.apple.com"); return n > 0 })
	phone := func(method, path, body string) []byte {
		req, _ := http.NewRequest(method, "http://"+now.net.tls.Addr().String()+path, strings.NewReader(body))
		req.Host = "phone.test.ts.net"
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		now.must(err)
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
		return raw
	}
	var list []struct {
		ID    string
		Nonce string `json:"approve_nonce"`
		Deny  string `json:"deny_nonce"`
	}
	now.must(json.Unmarshal(phone("GET", "/v1/admin/held", ""), &list))
	if len(list) != 1 || list[0].ID != held.ID {
		t.Fatalf("held %+v", list)
	}
	secret("deny nonce", list[0].Deny)
	phone("POST", "/v1/admin/requests/"+held.ID+"/approve", `{"nonce":"`+secret("approve nonce", list[0].Nonce)+`"}`)
	careful := now.as("server", "careful")
	now.reply(careful, now.take(careful).ID, "you may")

	// The schedule fires; a poller hangs up; tasks and reads.
	if got := now.take(beta); !strings.Contains(got.Body, "on schedule") {
		t.Fatalf("beta got %q", got.Body)
	} else {
		now.reply(beta, got.ID, "on time")
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	beta.Poll(short, 20*time.Second)
	cancel()
	task, err := client.AddTask(ctx, alpha, false, client.TaskAdd{Title: "write it down", Assignee: "beta"})
	now.must(err)
	now.must(admin.Raw(ctx, "GET", fmt.Sprintf("/v1/admin/tasks/%d", task.Task.ID), nil, nil))
	for _, path := range []string{"/v1/agents", "/v1/stats", "/v1/admin/peers", "/v1/admin/wake-config", "/v1/admin/gateway/events", "/v1/admin/audit/verify", "/v1/trace/" + res.Request.TraceID} {
		now.must(admin.Raw(ctx, "GET", path, nil, nil))
	}
	_, err = alpha.Search(ctx, "lines", 5)
	now.must(err)
	_, err = client.NewRelaySocket(filepath.Join(dir, "admin.sock")).Agents(ctx)
	now.must(err)
	var who struct {
		Key string `json:"relay_key"`
	}
	now.must(alpha.Raw(ctx, "GET", "/v1/whoami", nil, &who))
	secret("relay key", who.Key)
	secret("node key", recordNode("laptop").Key)
	last := make(chan struct{})
	go func() { defer close(last); beta.Poll(ctx, 20*time.Second) }()
	time.Sleep(time.Second)
	now.stop() // with that poll held
	<-last

	// The recording holds none of the secrets, and says why it ended.
	files := map[string][]byte{}
	filepath.WalkDir(rec.Dir(), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files[strings.TrimPrefix(p, rec.Dir()+"/")], _ = os.ReadFile(p)
		}
		return err
	})
	kept := map[string]string{"relay key": "state/relay.key"}
	for what, v := range secrets {
		for name, raw := range files {
			if v == "" || bytes.Contains(raw, []byte(v)) && kept[what] != name {
				t.Errorf("%s holds the %s", name, what)
			}
		}
	}
	raw := files["recording.jsonl"]
	requests := bytes.Count(raw, []byte(`{"type":"request"`))
	t.Logf("%d lines, %d requests, %d bytes: %d bytes per request with everything around it", bytes.Count(raw, []byte("\n")), requests, len(raw), len(raw)/requests)
	// Every name this traffic uses is the relay's own, so none is left out.
	for l := range bytes.SplitSeq(raw, []byte("\n")) {
		if bytes.Contains(l, []byte("tincan_unlisted_")) {
			t.Errorf("a line has a field the recorder does not know: %s", l)
		}
	}

	// What the recorded relay ended with, with the recording's stand-ins.
	want := filepath.Join(t.TempDir(), "want")
	if err := rec.CopyState(dir, want); err != nil {
		t.Fatal(err)
	}
	got, problems := replay(t, rec.Dir())
	problems = append(problems, compareStates(t, want, got.dir, got.ids, standInHosts(t, dir, want))...)
	for i, p := range problems {
		if i == 40 {
			t.Errorf("and %d more", len(problems)-i)
			break
		}
		t.Error(p)
	}
	t.Logf("replayed %d requests and %d sends", got.requests, len(got.sent))
	if got.requests != requests {
		t.Errorf("replayed %d of %d requests", got.requests, requests)
	}
	for what, c := range map[string]struct{ got, want []string }{
		"surfaces":   {got.surfaces, []string{"admin", "gateway", "phone", "tailnet"}},
		"sends":      {got.sent, []string{"callback", "email", "push", "webhook"}},
		"timed work": {got.timed, []string{"attachments", "email", "sweep"}},
	} {
		slices.Sort(c.got)
		if kinds := slices.Compact(c.got); !slices.Equal(kinds, c.want) {
			t.Errorf("%s replayed: %v, want %v", what, kinds, c.want)
		}
	}

	// The comparison is worth something only if it notices: a part of one
	// answer is changed, and nothing else.
	changed := filepath.Join(t.TempDir(), "changed")
	copyPrivate(t, rec.Dir(), changed)
	lines := bytes.SplitAfter(raw, []byte("\n"))
	rewrite := func(lines ...[]byte) {
		if err := os.WriteFile(filepath.Join(changed, "recording.jsonl"), bytes.Join(lines, nil), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range [][2]string{{"two", "ten"}, {"incontrovertibly", "incontrovertible"}, {"a1b2c3d4", "a1b2c3d5"}, {"0123456789abcdef0123", "0123456789abcdef0124"}, {"5s", "6s"}} {
		other := slices.Clone(lines)
		for i, l := range lines {
			if bytes.Contains(l, []byte(res.Request.ID+`/reply"`)) {
				other[i] = bytes.Replace(l, []byte(change[0]), []byte(change[1]), 1)
			}
		}
		rewrite(other...)
		got, problems = replay(t, changed)
		if len(problems) == 0 {
			t.Errorf("%s was replayed for %s and no recorded answer differed", change[1], change[0])
		}
		if len(compareStates(t, want, got.dir, got.ids, standInHosts(t, dir, want))) == 0 {
			t.Errorf("%s was replayed for %s and no row differed", change[1], change[0])
		}
	}

	// It notices a signature with one byte changed, of every kind, and
	// headers that were not there.
	for _, tc := range []struct{ header, kind string }{{"Webhook-Signature", "webhook sent"}, {"Webhook-Signature", "callback sent"}, {"X-Hub-Signature-256", "webhook sent"}, {"Authorization", "push sent"}} {
		_, problems = replay(t, rec.Dir(), func(p *replayer) {
			p.alter = func(h http.Header) {
				if v := h.Get(tc.header); v != "" && (tc.header != "Authorization" || strings.HasPrefix(v, "vapid ")) {
					i := len(v) - 10
					if end := strings.Index(v, ", k="); end > 0 {
						i = end - 10
					}
					b := byte('A')
					if v[i] == b {
						b = 'B'
					}
					h.Set(tc.header, v[:i]+string(b)+v[i+1:])
				}
			}
		})
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.HasPrefix(p, tc.kind) && !strings.Contains(p, "headers") }) {
			t.Errorf("a changed %s of a %s was accepted: %q", tc.header, tc.kind, problems)
		}
	}
	// It notices an event that a stream lost before its reader hung up.
	_, problems = replay(t, rec.Dir(), func(p *replayer) {
		p.alterBody = func(b []byte) []byte {
			events := strings.SplitAfter(string(b), "\n\n")
			return []byte(strings.Join(slices.DeleteFunc(events, func(e string) bool {
				return strings.Contains(e, "notifications/events") && strings.Contains(e, "request_id")
			}), ""))
		}
	})
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, "events, recorded") }) {
		t.Errorf("a lost event was accepted: %q", problems)
	}
	extra := func(h http.Header) { h.Set("Set-Cookie", "a=b"); h.Set("Mcp-Session-Id", "s") }
	for what, change := range map[string]func(*replayer){"answer headers": func(p *replayer) { p.alterAnswer = extra }, "headers": func(p *replayer) { p.alter = extra }} {
		_, problems = replay(t, rec.Dir(), change)
		for _, name := range []string{"Set-Cookie", "Mcp-Session-Id"} {
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, " "+what+": "+name) }) {
				t.Errorf("%s with an added %s were accepted", what, name)
			}
		}
	}

	// A recording that reached its limit, or was cut off in the middle of a
	// line, is replayed as far as it goes.
	for _, part := range []int{40, 60, 80} {
		kept := lines[:len(lines)*part/100]
		next := lines[len(kept)]
		for what, end := range map[string][]byte{"size limit": []byte(`{"at":"2026-01-01T00:00:00Z","reason":"size limit","type":"end"}` + "\n"), "cut line": next[:len(next)/2]} {
			rewrite(append(slices.Clone(kept), end)...)
			got, problems = replay(t, changed)
			for _, p := range problems {
				t.Errorf("%s after %d%%: %s", what, part, p)
			}
			if want := bytes.Count(bytes.Join(kept, nil), []byte(`{"type":"request"`)); got.requests != want {
				t.Errorf("%s after %d%%: replayed %d of %d requests", what, part, got.requests, want)
			}
			t.Logf("%s after %d%%: %d requests, %d differences it cannot be sure of", what, part, got.requests, len(got.unsure))
		}
	}
	rewrite(lines...)

	// A copy that still has a live address is never started.
	live, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	settings, _ := json.Marshal(map[string]any{"hook": map[string]any{"method": "webhook", "url": "http://" + live.Addr().String() + "/hook"}})
	if err := os.WriteFile(filepath.Join(changed, "state", "wake.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, problems = replay(t, changed); got.requests != 0 || len(problems) != 1 || !strings.Contains(problems[0], "live address for hook") {
		t.Errorf("with a live address: %d requests, %v", got.requests, problems)
	}
	live.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if c, err := live.Accept(); err == nil {
		c.Close()
		t.Error("the replay called the live address")
	}
}

// A relay that never had the gateway has none of its tables. An invite from
// before the recording is redeemed in it all the same.
func TestRecordingReplaysWithoutTheGateway(t *testing.T) {
	skipOnWindows(t, skipRelayHost)
	t.Setenv("TINCAN_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	oldNet, oldGateway, oldRecorder := openRelayNet, openGatewayNet, openRecorder
	t.Cleanup(func() { openRelayNet, openGatewayNet, openRecorder = oldNet, oldGateway, oldRecorder })
	dir, ctx := relayStateDir(t), t.Context()
	past := startRelayWith(t, dir, func(context.Context, relayFlags) relay.Recorder { return relay.Recorder{} }, "--admin", "laptop")
	code, err := past.as("laptop", "").Invite(ctx, "alpha")
	past.must(err)
	past.stop()
	var rec *relay.Recording
	now := startRelayWith(t, dir, func(ctx context.Context, f relayFlags) relay.Recorder {
		r := oldRecorder(ctx, f)
		rec, _ = r.Tap.(*relay.Recording)
		return r
	}, "--admin", "laptop")
	_, err = now.as("server", "alpha").Join(ctx, code)
	now.must(err)
	now.stop()
	got, problems := replay(t, rec.Dir())
	for _, p := range problems {
		t.Error(p)
	}
	if got.requests < 2 {
		t.Errorf("replayed %d requests", got.requests)
	}
}

// When the state cannot be copied the relay says so and runs as usual.
func TestRelayStartsWithoutARecording(t *testing.T) {
	skipOnWindows(t, skipRelayHost)
	t.Setenv("TINCAN_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	oldNet, oldGateway, oldRecorder := openRelayNet, openGatewayNet, openRecorder
	t.Cleanup(func() { openRelayNet, openGatewayNet, openRecorder = oldNet, oldGateway, oldRecorder })
	// The relay command logs to the standard error it finds at start.
	logged, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logged.Close()
	stderr := os.Stderr
	os.Stderr = logged
	t.Cleanup(func() { os.Stderr = stderr })

	dir := relayStateDir(t)
	blob := filepath.Join(dir, "attachments", "0123456789abcdef0123")
	if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	r := startRecordedRelay(t, dir, oldRecorder)
	code, err := r.as("laptop", "").Invite(t.Context(), "alpha")
	r.must(err)
	_, err = r.as("server", "alpha").Join(t.Context(), code)
	r.must(err)
	r.stop()
	text, _ := os.ReadFile(logged.Name())
	if !strings.Contains(string(text), "recording is off, and the relay runs without it: state copy: attachments/") {
		t.Errorf("the log does not say why:\n%s", text)
	}
	if left, _ := os.ReadDir(filepath.Join(dir, relay.RecordingsDir)); len(left) != 0 {
		t.Errorf("a partial copy was left behind: %v", left)
	}
}

// TINCAN_RECORDING names a recording made elsewhere to replay here.
func TestReplayRecording(t *testing.T) {
	dir := os.Getenv("TINCAN_RECORDING")
	if dir == "" {
		t.Skip("set TINCAN_RECORDING to a recording's directory")
	}
	skipOnWindows(t, skipRelayHost)
	t.Setenv("TINCAN_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	got, problems := replay(t, dir)
	for _, p := range problems {
		t.Error(p)
	}
	t.Logf("replayed %d requests and %d sends", got.requests, len(got.sent))
}
