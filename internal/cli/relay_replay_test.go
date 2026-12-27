//go:build tincan_record

package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/store"
	"github.com/mvanhorn/agent-tincan/internal/wake"
)

// This file replays a recording into a relay in this process, from what
// contract/relay/record.md says about the format and nothing else.

// line is any line of a recording.
type line struct {
	Type     string            `json:"type"`
	At       time.Time         `json:"at"`
	End      time.Time         `json:"end"`
	Flags    map[string]string `json:"flags"`
	Kind     string            `json:"kind"`
	StandIn  string            `json:"stand_in"`
	Stored   string            `json:"stored"`
	Name     string            `json:"name"`
	Address  string            `json:"address"`
	URLs     []string          `json:"urls"`
	Hosts    []string          `json:"hosts"`
	Self     *replayNode       `json:"self"`
	ID       int               `json:"id"`
	Call     string            `json:"call"`
	Arg      string            `json:"arg"`
	Request  int               `json:"request"`
	Work     string            `json:"work"`
	Reason   string            `json:"reason"`
	N        int               `json:"n"`
	Surface  string            `json:"surface"`
	From     string            `json:"from"`
	Agent    string            `json:"agent"`
	Method   string            `json:"method"`
	URL      string            `json:"url"`
	Path     string            `json:"path"`
	Query    url.Values        `json:"query"`
	Headers  http.Header       `json:"headers"`
	Body     *replayBody       `json:"body"`
	Length   int64             `json:"length"`
	Gone     bool              `json:"gone"`
	Status   int               `json:"status"`
	Error    string            `json:"error"`
	Detail   string            `json:"detail"`
	Got      http.Header       `json:"answer_headers"`
	Answer   json.RawMessage   `json:"answer"`
	used     bool
	answered *replayBody
	tailnet  tailnetAnswer
}

type replayBody struct {
	JSON   json.RawMessage `json:"json"`
	Events []struct {
		Event string          `json:"event"`
		ID    string          `json:"id"`
		JSON  json.RawMessage `json:"json"`
	} `json:"events"`
	Form   url.Values `json:"form"`
	Text   string     `json:"text"`
	Base64 string     `json:"base64"`
	Opaque *struct {
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
	} `json:"opaque"`
}

type replayNode struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	User     string   `json:"user"`
	Tags     []string `json:"tags"`
	Key      string   `json:"key"`
	Addrs    []string `json:"addrs"`
	DNSName  string   `json:"dns_name"`
	SharedIn bool     `json:"shared_in"`
	Online   bool     `json:"online"`
	Self     bool     `json:"self"`
}

func (n replayNode) node() identity.Node {
	out := identity.Node{ID: n.ID, Name: n.Name, User: n.User, Tags: n.Tags, Key: n.Key, DNSName: n.DNSName, SharedIn: n.SharedIn}
	for _, a := range n.Addrs {
		out.Addrs = append(out.Addrs, netip.MustParseAddr(a))
	}
	return out
}

type tailnetAnswer struct {
	Node   *replayNode  `json:"node"`
	Peers  []replayNode `json:"peers"`
	Online bool         `json:"online"`
	Found  bool         `json:"found"`
	Error  string       `json:"error"`
}

func readRecording(dir string) ([]*line, error) {
	f, err := os.Open(filepath.Join(dir, "recording.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []*line
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		l := &line{}
		if err := json.Unmarshal(sc.Bytes(), l); err != nil {
			return nil, fmt.Errorf("line %d: %w", len(out)+1, err)
		}
		switch l.Type {
		case "tailnet":
			err = json.Unmarshal(l.Answer, &l.tailnet)
		case "request", "send":
			if l.Answer != nil {
				err = json.Unmarshal(l.Answer, &l.answered)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", len(out)+1, err)
		}
		out = append(out, l)
	}
	if len(out) == 0 || out[0].Type != "recording" {
		return nil, errors.New("not a recording")
	}
	return out, sc.Err()
}

// standInAddress reports whether raw is an address that reaches nothing.
func standInAddress(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.HasPrefix(raw, "tincan-test-")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		return netip.MustParsePrefix("192.0.2.0/24").Contains(ip)
	}
	return strings.HasSuffix(u.Hostname(), ".invalid") || strings.HasPrefix(u.Path, "/tincan-test-push-endpoint-")
}

// checkStandIns refuses a state copy that still has a real address in it.
func checkStandIns(dir string) error {
	cfg, err := wake.LoadConfig(filepath.Join(dir, "wake.json"))
	if err != nil {
		return err
	}
	for name, t := range cfg {
		for _, p := range append([]wake.Target{t}, t.Fallback...) {
			if p.URL != "" && !standInAddress(p.URL) {
				return fmt.Errorf("wake.json has a live address for %s", name)
			}
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "relay.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	for _, q := range []string{`SELECT callback_url FROM gw_event_subscriptions`, `SELECT endpoint FROM push_subscriptions`} {
		urls, err := column(db, q)
		if err != nil && !strings.Contains(err.Error(), "no such table") {
			return err
		}
		for _, u := range urls {
			if !standInAddress(u) {
				return fmt.Errorf("the database has a live address (%s)", q)
			}
		}
	}
	return nil
}

func column(db *sql.DB, q string) ([]string, error) {
	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// copyPrivate copies a state directory, keeping its files the owner's.
func copyPrivate(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(to, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chmod(p, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// replayed is a finished replay.
type replayed struct {
	dir      string
	ids      *idMap
	requests int
	// surfaces, sent and timed are what was replayed, once for each time.
	surfaces, sent, timed []string
}

// replay runs a relay through the recording in dir. It returns what was
// different.
func replay(t *testing.T, dir string) (replayed, []string) {
	t.Helper()
	state := relayStateDir(t)
	copyPrivate(t, filepath.Join(dir, "state"), state)
	if err := checkStandIns(state); err != nil {
		return replayed{}, []string{err.Error()}
	}
	lines, err := readRecording(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &replayer{t: t, state: state, ids: newIDMap(), handlers: map[string]http.Handler{}, answers: map[int]tailnetAnswer{}, timed: map[string][]time.Time{}}
	for _, l := range lines {
		switch l.Type {
		case "secret":
			if l.Stored != "" {
				p.rebind(l)
			}
		case "tailnet":
			p.answers[l.ID] = l.tailnet
		case "lookup":
			p.lookups = append(p.lookups, l)
		case "timed":
			p.timed[l.Work] = append(p.timed[l.Work], l.At)
		case "request":
			p.requests = append(p.requests, l)
		case "send":
			p.sends = append(p.sends, l)
		case "surface":
			p.surfaces = append(p.surfaces, l)
		case "serving":
			p.serving = l
		case "stopping":
			p.stopping = l.At
		}
	}
	slices.SortFunc(p.requests, func(a, b *line) int { return a.N - b.N })
	slices.SortStableFunc(p.sends, func(a, b *line) int { return a.At.Compare(b.At) })
	p.start = lines[0]
	if p.serving == nil || p.stopping.IsZero() {
		t.Fatal("the recording is not complete")
	}
	p.knownTags()

	oldNet, oldGateway, oldAdmin, oldRecorder := openRelayNet, openGatewayNet, listenAdmin, openRecorder
	defer func() {
		openRelayNet, openGatewayNet, listenAdmin, openRecorder = oldNet, oldGateway, oldAdmin, oldRecorder
	}()
	openRecorder = func(context.Context, relayFlags) relay.Recorder { return relay.Recorder{Tap: p} }
	openRelayNet = func(context.Context, relayFlags, string) (net.Listener, relayResolver, func(), error) {
		ln := newIdleListener()
		return ln, replayTailnet{p}, func() { ln.Close() }, nil
	}
	openGatewayNet = func(context.Context, relayFlags) (net.Listener, string, func(), error) {
		return newIdleListener(), p.address("gateway"), func() {}, nil
	}
	listenAdmin = func(path string) (net.Listener, error) {
		return newIdleListener(), os.WriteFile(path, nil, 0o600)
	}
	// The signal package's own goroutine must not start inside the bubble.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP)
	signal.Stop(sig)
	synctest.Test(t, func(t *testing.T) { p.run() })
	out := replayed{dir: state, ids: p.ids, timed: p.done}
	for _, l := range p.requests {
		if l.used {
			out.requests++
			out.surfaces = append(out.surfaces, l.Surface)
		}
	}
	for _, s := range p.sends {
		if s.used {
			out.sent = append(out.sent, s.Kind)
		} else {
			p.problem("the replay never made the %s request %s %s of %s", s.Kind, s.Method, s.URL, s.At)
		}
	}
	return out, p.problems
}

// replayer is the relay's whole outside world during a replay.
type replayer struct {
	t        *testing.T
	state    string
	start    *line
	serving  *line
	stopping time.Time
	requests []*line
	sends    []*line
	lookups  []*line
	surfaces []*line
	answers  map[int]tailnetAnswer
	handlers map[string]http.Handler
	oldTags  map[string]string
	mu       sync.Mutex
	timed    map[string][]time.Time
	done     []string
	ids      *idMap
	problems []string
}

func (p *replayer) problem(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.problems = append(p.problems, fmt.Sprintf(format, args...))
}

func (p *replayer) address(surface string) string {
	for _, s := range p.surfaces {
		if s.Name == surface {
			return s.Address
		}
	}
	return ""
}

// rebind makes a token or code from before the recording good again: the
// state copy has the hash of the real one, and gets that of its stand-in.
func (p *replayer) rebind(l *line) {
	db, err := sql.Open("sqlite", filepath.Join(p.state, "relay.db"))
	if err != nil {
		p.t.Fatal(err)
	}
	defer db.Close()
	hash := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	pepper, _ := os.ReadFile(filepath.Join(p.state, "invite-pepper"))
	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte(strings.ToUpper(l.StandIn)))
	for _, q := range []struct{ sql, to string }{
		{`UPDATE gw_tokens SET hash = ? WHERE hash = ?`, hash(l.StandIn)},
		{`UPDATE gw_codes SET hash = ? WHERE hash = ? AND kind = 'login'`, hash(strings.ToUpper(l.StandIn))},
		{`UPDATE gw_codes SET hash = ? WHERE hash = ? AND kind != 'login'`, hash(l.StandIn)},
		{`UPDATE invites SET code = ? WHERE code = ?`, hex.EncodeToString(mac.Sum(nil))},
	} {
		if _, err := db.Exec(q.sql, q.to, l.Stored); err != nil {
			p.t.Fatal(err)
		}
	}
}

// knownTags works out the tags of the emails sent before the recording.
func (p *replayer) knownTags() {
	p.oldTags = map[string]string{}
	key, err := os.ReadFile(filepath.Join(p.state, relay.EmailTagKeyFile))
	if err != nil {
		return
	}
	st, err := store.Open(filepath.Join(p.state, "relay.db"))
	if err != nil {
		p.t.Fatal(err)
	}
	defer st.Close()
	ids, err := column(st.DB(), `SELECT id FROM requests WHERE kind = 'ask'`)
	if err != nil {
		p.t.Fatal(err)
	}
	for _, id := range ids {
		req, _, err := st.Request(context.Background(), id)
		if err != nil {
			p.t.Fatal(err)
		}
		p.oldTags[id] = relay.EmailTag(key, id, req.To, relay.EmailTagRound(req))
	}
}

var tagRE = regexp.MustCompile(`\[tincan ([A-Za-z0-9_-]+)\.(tincan-test-email-tag-[0-9]+)\]`)

// fill puts the replay's own ids and codes where the recording's were.
func (p *replayer) fill(s string) string {
	s = p.ids.fill(s)
	return tagRE.ReplaceAllStringFunc(s, func(t string) string {
		m := tagRE.FindStringSubmatch(t)
		if tag, ok := p.oldTags[m[1]]; ok {
			return "[tincan " + m[1] + "." + tag + "]"
		}
		return t
	})
}

// run starts the relay at the recorded moment, sends every request at its
// own, and stops it when the recorded one stopped.
func (p *replayer) run() {
	time.Sleep(time.Until(p.start.At))
	args := []string{"--state-dir", p.state}
	for name, v := range p.start.Flags {
		args = append(args, "--"+name+"="+v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := relayCmd()
	cmd.SetArgs(args)
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(ctx) }()
	go func() {
		time.Sleep(time.Until(p.stopping))
		cancel()
	}()
	synctest.Wait()
	var wg sync.WaitGroup
	for _, l := range p.requests {
		time.Sleep(time.Until(l.At))
		// Program downloads and relay upgrades need files and a network a
		// replay does not have.
		if strings.HasPrefix(l.Path, "/v1/dist") || l.Path == "/v1/admin/relay/upgrade" {
			continue
		}
		wg.Go(func() { p.request(l) })
		synctest.Wait()
	}
	wg.Wait()
	if err := <-done; err != nil {
		p.problem("the relay ended with %v", err)
	}
}

// Tap: what the relay under replay is given instead of the outside world.

func (p *replayer) Handler(surface, _ string, h http.Handler) http.Handler {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[surface] = h
	return h
}

func (p *replayer) Timed(work string) {
	p.mu.Lock()
	p.done = append(p.done, work)
	var at time.Time
	if q := p.timed[work]; len(q) > 0 {
		at, p.timed[work] = q[0], q[1:]
	}
	p.mu.Unlock()
	time.Sleep(time.Until(at))
}

func (p *replayer) Serving(context.Context, any, []string, []string) {}
func (p *replayer) Stopping()                                        {}
func (p *replayer) Close()                                           {}
func (p *replayer) Resolver(identity.Resolver) identity.Resolver     { return replayTailnet{p} }

type replayKey struct{}

// replayTailnet answers what Tailscale answered.
type replayTailnet struct{ p *replayer }

func (r replayTailnet) ask(ctx context.Context, call, arg string) (tailnetAnswer, error) {
	p := r.p
	p.mu.Lock()
	defer p.mu.Unlock()
	n, _ := ctx.Value(replayKey{}).(int)
	var last *line
	for _, l := range p.lookups {
		if l.Call != call || l.Arg != arg {
			continue
		}
		if n != 0 && l.Request == n && !l.used {
			last = l
			break
		}
		if last == nil || !l.At.After(time.Now()) {
			last = l
		}
	}
	if last == nil {
		p.problems = append(p.problems, fmt.Sprintf("the replay asked Tailscale %s %q, the recording never did", call, arg))
		return tailnetAnswer{}, errors.New("not in the recording")
	}
	last.used = true
	a := p.answers[mustInt(last.Answer)]
	if a.Error != "" {
		return a, errors.New(a.Error)
	}
	return a, nil
}

func mustInt(raw json.RawMessage) int { n, _ := strconv.Atoi(string(raw)); return n }

func (r replayTailnet) WhoIs(ctx context.Context, addr string) (identity.Node, error) {
	a, err := r.ask(ctx, "whois", addr)
	if err != nil {
		return identity.Node{}, err
	}
	return a.Node.node(), nil
}

func (r replayTailnet) LookupNode(ctx context.Context, id string) (identity.Node, bool, error) {
	a, err := r.ask(ctx, "node", id)
	if err != nil || !a.Found {
		return identity.Node{}, false, err
	}
	return a.Node.node(), true, nil
}

func (r replayTailnet) Peers(ctx context.Context) ([]identity.Peer, error) {
	a, err := r.ask(ctx, "peers", "")
	var out []identity.Peer
	for _, n := range a.Peers {
		out = append(out, identity.Peer{Node: n.node(), Online: n.Online, Self: n.Self})
	}
	return out, err
}

func (r replayTailnet) NodeOnline(ctx context.Context, id string) (bool, bool, error) {
	a, err := r.ask(ctx, "online", id)
	return a.Online, a.Found, err
}

func (r replayTailnet) SelfNode(context.Context) (identity.Node, error) {
	if r.p.serving.Self == nil {
		return identity.Node{}, errors.New("not in the recording")
	}
	return r.p.serving.Self.node(), nil
}
func (r replayTailnet) SelfURLs(context.Context, int) []string { return r.p.serving.URLs }
func (r replayTailnet) SelfNames(context.Context) []string     { return r.p.serving.Hosts }
func (r replayTailnet) ListenTLS(context.Context) (net.Listener, string, error) {
	if name := r.p.address("phone"); name != "" {
		return newIdleListener(), name, nil
	}
	return nil, "", errors.New("not in the recording")
}

// idleListener never has a connection: requests go to the handlers directly.
type idleListener struct {
	once sync.Once
	done chan struct{}
}

func newIdleListener() *idleListener { return &idleListener{done: make(chan struct{})} }

func (l *idleListener) Accept() (net.Conn, error) { <-l.done; return nil, net.ErrClosed }
func (l *idleListener) Close() error              { l.once.Do(func() { close(l.done) }); return nil }
func (l *idleListener) Addr() net.Addr            { return &net.TCPAddr{} }

// Client answers each request of the relay as it was answered when recorded.
func (p *replayer) Client(kind string, _ *http.Client) *http.Client {
	return &http.Client{Transport: replayTransport{p, kind}}
}

type replayTransport struct {
	p    *replayer
	kind string
}

type replayTimeout struct{}

func (replayTimeout) Error() string { return "timeout" }
func (replayTimeout) Timeout() bool { return true }

func (rt replayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p, kind := rt.p, relay.SendKind(rt.kind, req.URL)
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	p.mu.Lock()
	var s *line
	bare := func(raw string) string { base, _, _ := strings.Cut(raw, "?"); return base }
	for _, l := range p.sends {
		if !l.used && l.Kind == kind && l.Method == req.Method && bare(p.fill(l.URL)) == bare(req.URL.String()) {
			s = l
			s.used = true
			break
		}
	}
	p.mu.Unlock()
	if s == nil {
		p.problem("the replay made a %s request the recording does not have: %s %s %s", kind, req.Method, req.URL, body)
		return nil, errors.New("not in the recording")
	}
	what := fmt.Sprintf("%s sent to %s at %s", kind, s.URL, s.At.Format(time.TimeOnly))
	p.note(what, p.ids.times(s.At, time.Now().UTC()))
	u, _ := url.Parse(s.URL)
	p.note(what+" query", p.ids.fields(u.Query(), req.URL.Query()))
	p.note(what+" headers", p.ids.headers(s.Headers, req.Header))
	p.note(what+" body", p.ids.body(s.Body, req.Header.Get("Content-Type"), body))
	select {
	case <-time.After(s.End.Sub(s.At)):
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	switch s.Error {
	case "":
	case "canceled":
		<-req.Context().Done()
		return nil, req.Context().Err()
	case "timeout":
		return nil, replayTimeout{}
	default:
		return nil, errors.New(p.fill(s.Detail))
	}
	resp := &http.Response{StatusCode: s.Status, Status: fmt.Sprintf("%d %s", s.Status, http.StatusText(s.Status)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Request: req}
	for k, vs := range s.Got {
		for _, v := range vs {
			resp.Header.Add(k, p.fill(v))
		}
	}
	raw := p.bytes(s.answered)
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	return resp, nil
}

func (p *replayer) note(what string, diffs []string) {
	for _, d := range diffs {
		p.problem("%s: %s", what, d)
	}
}

// bytes is a recorded body with the replay's ids in it.
func (p *replayer) bytes(b *replayBody) []byte {
	switch {
	case b == nil:
		return nil
	case b.JSON != nil:
		return []byte(p.fill(string(b.JSON)))
	case b.Form != nil:
		out := url.Values{}
		for k, vs := range b.Form {
			for _, v := range vs {
				out.Add(k, p.fill(v))
			}
		}
		return []byte(out.Encode())
	case b.Base64 != "":
		raw, _ := base64.StdEncoding.DecodeString(b.Base64)
		return raw
	case b.Opaque != nil:
		return make([]byte, b.Opaque.Bytes)
	}
	return []byte(p.fill(b.Text))
}

// directWriter takes a handler's answer without a connection.
type directWriter struct {
	header http.Header
	sent   http.Header
	status int
	body   bytes.Buffer
}

func (w *directWriter) Header() http.Header { return w.header }
func (w *directWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status, w.sent = code, w.header.Clone()
	}
}
func (w *directWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}
func (w *directWriter) Flush()                           {}
func (w *directWriter) SetReadDeadline(time.Time) error  { return nil }
func (w *directWriter) SetWriteDeadline(time.Time) error { return nil }

func (p *replayer) request(l *line) {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), replayKey{}, l.N))
	defer cancel()
	if l.Gone {
		time.AfterFunc(l.End.Sub(l.At), cancel)
	}
	u := &url.URL{Path: p.fill(l.Path)}
	q := url.Values{}
	for k, vs := range l.Query {
		for _, v := range vs {
			q.Add(k, p.fill(v))
		}
	}
	u.RawQuery = q.Encode()
	body := p.bytes(l.Body)
	req, err := http.NewRequestWithContext(ctx, l.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		p.problem("request %d: %v", l.N, err)
		return
	}
	req.URL, req.RequestURI, req.RemoteAddr = u, u.RequestURI(), l.From
	for k, vs := range l.Headers {
		for _, v := range vs {
			req.Header.Add(k, p.fill(v))
		}
	}
	req.Host = req.Header.Get("Host")
	req.Header.Del("Host")
	if l.Length > 0 {
		req.ContentLength = l.Length
	}
	p.mu.Lock()
	h := p.handlers[l.Surface]
	l.used = true
	p.mu.Unlock()
	w := &directWriter{header: http.Header{}}
	h.ServeHTTP(w, req)
	if l.Gone {
		return
	}
	w.WriteHeader(http.StatusOK)
	what := fmt.Sprintf("request %d, %s %s", l.N, l.Method, l.Path)
	p.note(what, p.ids.times(l.End, time.Now().UTC()))
	if w.status != l.Status {
		p.problem("%s: status %d, recorded %d: %s", what, w.status, l.Status, w.body.Bytes())
		return
	}
	p.note(what+" answer headers", p.ids.headers(l.Got, w.sent))
	p.note(what+" answer", p.ids.body(l.answered, w.sent.Get("Content-Type"), w.body.Bytes()))
}

// idMap lines up what the recorded relay made up with what the replay did.
type idMap struct {
	mu       sync.Mutex
	got, rec map[string]string
	slack    time.Duration
	filler   *strings.Replacer
	trying   bool
}

// replaySlack is how far apart two times may be: a recorded relay takes
// real time over what the replay does in none.
const replaySlack = 3 * time.Second

func newIDMap() *idMap {
	return &idMap{got: map[string]string{}, rec: map[string]string{}, slack: replaySlack}
}

func (m *idMap) fill(s string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filler == nil {
		keys := []string{}
		for k := range m.got {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b string) int { return len(b) - len(a) })
		args := []string{}
		for _, k := range keys {
			args = append(args, k, m.got[k])
		}
		m.filler = strings.NewReplacer(args...)
	}
	return m.filler.Replace(s)
}

// bind pairs a recorded id with the replay's, once and for good.
func (m *idMap) bind(rec, got string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.got[rec]
	r, back := m.rec[got]
	if ok || back {
		return ok && back && g == got && r == rec
	}
	if !m.trying {
		m.got[rec], m.rec[got], m.filler = got, rec, nil
	}
	return true
}

// try compares without pairing any ids.
func (m *idMap) try(rec, got any) []string {
	m.trying = true
	defer func() { m.trying = false }()
	return m.value("", rec, got)
}

func (m *idMap) times(rec, got time.Time) []string {
	if d := got.Sub(rec); d > m.slack || d < -m.slack {
		return []string{fmt.Sprintf("at %s, recorded %s", got, rec)}
	}
	return nil
}

var (
	partRE = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)|[A-Za-z0-9_-]+|[^A-Za-z0-9_-]+`)
	ageRE  = regexp.MustCompile(`^(\d+)(ms|s|m)?$`)
	digit  = regexp.MustCompile(`[0-9]`)
)

// text compares two strings part by part.
func (m *idMap) text(rec, got string) []string {
	if rec == got {
		return nil
	}
	differ := []string{fmt.Sprintf("%.300q, recorded %.300q", got, rec)}
	a, b := partRE.FindAllString(rec, -1), partRE.FindAllString(got, -1)
	if len(a) != len(b) {
		return differ
	}
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		at, err1 := time.Parse(time.RFC3339Nano, a[i])
		bt, err2 := time.Parse(time.RFC3339Nano, b[i])
		if err1 == nil && err2 == nil {
			if m.times(at, bt) != nil {
				return differ
			}
			continue
		}
		x, y := ageRE.FindStringSubmatch(a[i]), ageRE.FindStringSubmatch(b[i])
		if x != nil && y != nil && (x[2] != "" || len(x[1]) >= 10) {
			n, _ := strconv.ParseFloat(x[1], 64)
			k, _ := strconv.ParseFloat(y[1], 64)
			unit := time.Second
			if x[2] == "ms" || len(x[1]) >= 13 {
				unit = time.Millisecond
			}
			if x[2] != y[2] || math.Abs(n-k) > float64(m.slack/unit) {
				return differ
			}
			continue
		}
		made := strings.HasPrefix(a[i], "tincan-test-") || len(a[i]) >= 16 || len(a[i]) >= 8 && digit.MatchString(a[i])
		if !made || !m.bind(a[i], b[i]) {
			return differ
		}
	}
	return nil
}

// elapsed are the number fields that say how long something took or lasts.
var elapsed = regexp.MustCompile(`(?i)(seconds|_ms|ms|_for|age|uptime|expires_in)$`)

func (m *idMap) value(name string, rec, got any) []string {
	at := func(ds []string) []string {
		for i := range ds {
			ds[i] = name + ": " + ds[i]
		}
		return ds
	}
	switch r := rec.(type) {
	case string:
		g, ok := got.(string)
		if !ok {
			break
		}
		var rj, gj any
		if (strings.HasPrefix(r, "{") || strings.HasPrefix(r, "[")) && json.Unmarshal([]byte(r), &rj) == nil && json.Unmarshal([]byte(g), &gj) == nil {
			return m.value(name, rj, gj)
		}
		return at(m.text(r, g))
	case float64:
		g, ok := got.(float64)
		if !ok {
			break
		}
		slack := 0.0
		switch {
		case r > 1e12:
			slack = float64(m.slack / time.Millisecond)
		case r > 1e9:
			slack = m.slack.Seconds()
		case strings.HasSuffix(strings.ToLower(name), "ms"):
			slack = float64(m.slack / time.Millisecond)
		case elapsed.MatchString(name):
			slack = m.slack.Seconds()
		}
		if math.Abs(r-g) <= slack {
			return nil
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(r) {
			break
		}
		var out []string
		for i := range r {
			out = append(out, m.value(name, r[i], g[i])...)
		}
		return out
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			break
		}
		if sum, ok := r["sha256"].(string); ok && len(r) == 1 && len(g) != 1 {
			raw, _ := json.Marshal(g)
			if h := sha256.Sum256(raw); hex.EncodeToString(h[:]) == sum {
				return nil
			}
			break
		}
		var out []string
		hidden := 0
		for k := range r {
			if strings.HasPrefix(k, "tincan_unlisted_") {
				hidden++
			} else if _, ok := g[k]; !ok {
				out = append(out, fmt.Sprintf("%s has no %s, recorded %v", name, k, r[k]))
			}
		}
		for _, k := range slices.Sorted(func(yield func(string) bool) {
			for k := range g {
				if !yield(k) {
					return
				}
			}
		}) {
			if _, ok := r[k]; ok {
				out = append(out, m.value(k, r[k], g[k])...)
			} else if hidden--; hidden < 0 {
				out = append(out, fmt.Sprintf("%s has %s, not recorded", name, k))
			}
		}
		return out
	default:
		if rec == got {
			return nil
		}
	}
	return []string{fmt.Sprintf("%s: %.300v, recorded %.300v", name, got, rec)}
}

func (m *idMap) fields(rec, got url.Values) []string {
	var out []string
	if len(rec) != len(got) {
		out = append(out, fmt.Sprintf("%v, recorded %v", got, rec))
	}
	for k, vs := range rec {
		if !strings.HasPrefix(k, "tincan_unlisted_") {
			out = append(out, m.text(strings.Join(vs, "\n"), strings.Join(got[k], "\n"))...)
		}
	}
	return out
}

func (m *idMap) headers(rec, got http.Header) []string {
	var out []string
	for k, vs := range rec {
		r, g := strings.Join(vs, "\n"), strings.Join(got.Values(k), "\n")
		if k == "Host" || k == "Last-Modified" || k == "User-Agent" || strings.Contains(r, "tincan-test-signature") && g != "" {
			continue // net/http's own, or made from a secret
		}
		if k == "Location" {
			ru, _ := url.Parse(r)
			gu, err := url.Parse(g)
			if err == nil && ru.Host == gu.Host && ru.Path == gu.Path {
				out = append(out, m.fields(ru.Query(), gu.Query())...)
				continue
			}
		}
		for _, d := range m.text(r, g) {
			out = append(out, k+": "+d)
		}
	}
	return out
}

func (m *idMap) body(rec *replayBody, contentType string, got []byte) []string {
	if rec == nil {
		if len(got) > 0 {
			return []string{fmt.Sprintf("has a body, recorded none: %.200q", got)}
		}
		return nil
	}
	compare := func(r, g json.RawMessage) []string {
		var rv, gv any
		if err := json.Unmarshal(g, &gv); err != nil {
			return []string{fmt.Sprintf("not JSON: %.200q", g)}
		}
		_ = json.Unmarshal(r, &rv)
		return m.value("", rv, gv)
	}
	switch {
	case rec.JSON != nil:
		return compare(rec.JSON, got)
	case rec.Events != nil:
		var data [][]byte
		for l := range bytes.Lines(got) {
			if d, ok := bytes.CutPrefix(l, []byte("data: ")); ok {
				data = append(data, d)
			}
		}
		if len(data) != len(rec.Events) {
			return []string{fmt.Sprintf("%d events, recorded %d", len(data), len(rec.Events))}
		}
		var out []string
		for i, e := range rec.Events {
			out = append(out, compare(e.JSON, data[i])...)
		}
		return out
	case rec.Text != "":
		return m.text(rec.Text, string(got))
	case rec.Opaque != nil && rec.Opaque.SHA256 != "":
		if h := sha256.Sum256(got); hex.EncodeToString(h[:]) != rec.Opaque.SHA256 {
			return []string{"another file"}
		}
	}
	return nil
}

// standInHosts replaces the webhook hosts of the state in dir, which the
// audit log names, with those of its copy.
func standInHosts(t *testing.T, dir, copied string) *strings.Replacer {
	t.Helper()
	var cfg [2]wake.Config
	for i, d := range []string{dir, copied} {
		var err error
		if cfg[i], err = wake.LoadConfig(filepath.Join(d, "wake.json")); err != nil {
			t.Fatal(err)
		}
	}
	var args []string
	for name, w := range cfg[0] {
		from, _ := url.Parse(w.URL)
		to, _ := url.Parse(cfg[1][name].URL)
		if from.Host != "" {
			args = append(args, from.Host, to.Host)
		}
	}
	return strings.NewReplacer(args...)
}

// compareStates lists how the state in got differs from the one in want,
// after hosts has been applied to want: every row of every table, and the
// attachments.
func compareStates(t *testing.T, want, got string, ids *idMap, hosts *strings.Replacer) []string {
	t.Helper()
	open := func(dir string) *store.Store {
		s, err := store.Open(filepath.Join(dir, "relay.db"))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	w, g := open(want), open(got)
	defer w.Close()
	defer g.Close()
	var out []string
	for name, s := range map[string]*store.Store{"recorded": w, "replayed": g} {
		if n, err := s.VerifyAudit(context.Background()); err != nil || n == 0 {
			out = append(out, fmt.Sprintf("the %s audit log does not verify: %d entries, %v", name, n, err))
		}
	}
	const tables = `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%_fts%' ORDER BY name`
	names, err := column(w.DB(), tables)
	if err != nil {
		t.Fatal(err)
	}
	if other, _ := column(g.DB(), tables); !slices.Equal(names, other) {
		out = append(out, fmt.Sprintf("tables %v, recorded %v", other, names))
	}
	compared := 0
	for _, table := range names {
		a, b := tableRows(t, w.DB(), table, hosts), tableRows(t, g.DB(), table, strings.NewReplacer())
		if len(a) != len(b) {
			out = append(out, fmt.Sprintf("table %s has %d rows, recorded %d", table, len(b), len(a)))
			continue
		}
		for i := range a {
			// Rows written at the same moment by work that ran side by side
			// can be in either order.
			for j := i; j < min(i+4, len(b)); j++ {
				if len(ids.try(a[i], b[j])) == 0 {
					row := b[j]
					copy(b[i+1:j+1], b[i:j])
					b[i] = row
					break
				}
			}
			for _, d := range ids.value(table, a[i], b[i]) {
				out = append(out, fmt.Sprintf("table %s row %d: %s", table, i+1, d))
			}
			compared++
		}
	}
	t.Logf("compared %d rows in %d tables", compared, len(names))
	if compared < 100 {
		out = append(out, fmt.Sprintf("only %d rows to compare", compared))
	}
	blobs, _ := os.ReadDir(filepath.Join(want, "attachments"))
	for _, e := range blobs {
		a, _ := os.ReadFile(filepath.Join(want, "attachments", e.Name()))
		b, err := os.ReadFile(filepath.Join(got, "attachments", ids.fill(e.Name())))
		if err != nil || !bytes.Equal(a, b) {
			out = append(out, fmt.Sprintf("attachment %s: %v", e.Name(), err))
		}
	}
	return out
}

func tableRows(t *testing.T, db *sql.DB, table string, hosts *strings.Replacer) []any {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out []any
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := map[string]any{}
		for i, c := range cols {
			if table == "audit" && (c == "hash" || c == "prev_hash" || c == "seq") {
				continue // over the times and the order; the chain itself is verified
			}
			switch v := vals[i].(type) {
			case int64:
				row[c] = float64(v)
			case []byte:
				row[c] = hosts.Replace(string(v))
			case string:
				row[c] = hosts.Replace(v)
			default:
				row[c] = v
			}
		}
		out = append(out, row)
	}
	return out
}
