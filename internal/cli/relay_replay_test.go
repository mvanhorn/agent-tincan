//go:build tincan_record

package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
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
	"math/big"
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

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/store"
	"github.com/mvanhorn/agent-tincan/internal/wake"
	"github.com/mvanhorn/agent-tincan/internal/webhooksign"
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
	Hidden   int               `json:"hidden"`
	used     bool
	answered *replayBody
	tailnet  tailnetAnswer
}

type replayBody struct {
	JSON   json.RawMessage `json:"json"`
	Events []replayEvent   `json:"events"`
	Form   url.Values      `json:"form"`
	Text   string          `json:"text"`
	Base64 string          `json:"base64"`
	Opaque *replayOpaque   `json:"opaque"`
}

type replayOpaque struct {
	Bytes  int64  `json:"bytes"`
	Type   string `json:"type"`
	SHA256 string `json:"sha256"`
}

type replayEvent struct {
	Event string          `json:"event"`
	ID    string          `json:"id"`
	JSON  json.RawMessage `json:"json"`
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

// readRecording reads the lines of a recording. One that was cut off by a
// crash can end in the middle of a line, which is left out.
func readRecording(dir string) ([]*line, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "recording.jsonl"))
	if err != nil {
		return nil, err
	}
	whole := bytes.LastIndexByte(raw, '\n') + 1
	var out []*line
	for one := range bytes.Lines(raw[:whole]) {
		l := &line{}
		if err := json.Unmarshal(one, l); err != nil {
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
	return out, nil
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
	// unsure are differences near the end of a recording that was cut off.
	unsure []string
}

// replay runs a relay through the recording in dir. It returns what was
// different. Each change is made to the replay before it starts.
func replay(t *testing.T, dir string, changes ...func(*replayer)) (replayed, []string) {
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
	var last time.Time
	whole := false
	for _, l := range lines {
		for _, at := range []time.Time{l.At, l.End} {
			if at.After(last) {
				last = at
			}
		}
		switch l.Type {
		case "end":
			whole = l.Reason == "stopped"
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
	if p.serving == nil {
		t.Fatal("the recording ends before the relay served anything")
	}
	if p.stopping.IsZero() {
		p.stopping = last
	}
	if !whole {
		p.unsure = p.firstMissing()
		t.Logf("the recording was cut off at %s; the replay is sure of what happened before %s", last, p.unsure)
	}
	p.knownTags()
	p.knownKeys()
	for _, change := range changes {
		change(p)
	}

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
	out := replayed{dir: state, ids: p.ids, timed: p.done, unsure: p.maybe}
	for _, l := range p.requests {
		if l.used {
			out.requests++
			out.surfaces = append(out.surfaces, l.Surface)
		}
	}
	for _, s := range p.sends {
		if s.used {
			out.sent = append(out.sent, s.Kind)
		} else if p.sureOf(s.At.Add(longestSend)) {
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
	running  bool // on the recording's clock
	problems []string
	// keys are the stand-ins for signing keys, by the address they sign for.
	keys map[string]signingKeys
	// alter and alterAnswer change the headers of each send and each answer
	// before they are looked at.
	alter, alterAnswer func(http.Header)
	// alterBody changes the body of each answer.
	alterBody func([]byte) []byte
	// unsure is when the first request came that a cut-off recording lost,
	// and maybe the differences since then. It is zero for a whole one.
	unsure time.Time
	maybe  []string
}

// longestSend is how long the relay waits for any one of its sends. A
// cut-off recording lacks those that had not ended.
const longestSend = time.Minute

func (p *replayer) sureOf(at time.Time) bool { return p.unsure.IsZero() || at.Before(p.unsure) }

func (p *replayer) problem(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if text := fmt.Sprintf(format, args...); p.sureOf(time.Now()) || !p.running {
		p.problems = append(p.problems, text)
	} else {
		p.maybe = append(p.maybe, text)
	}
}

// firstMissing is when the first request that is not in the recording may
// have come: requests are numbered as they arrive and written as they end,
// so one that was still open leaves a gap or was the newest.
func (p *replayer) firstMissing() time.Time {
	at := p.start.At
	for i, l := range p.requests {
		if l.N != i+1 {
			break
		}
		at = l.At
	}
	return at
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
	changed := int64(0)
	for _, q := range []struct{ table, sql, to string }{
		{"gw_tokens", `UPDATE gw_tokens SET hash = ? WHERE hash = ?`, hash(l.StandIn)},
		{"gw_codes", `UPDATE gw_codes SET hash = ? WHERE hash = ? AND kind = 'login'`, hash(strings.ToUpper(l.StandIn))},
		{"gw_codes", `UPDATE gw_codes SET hash = ? WHERE hash = ? AND kind != 'login'`, hash(l.StandIn)},
		{"invites", `UPDATE invites SET code = ? WHERE code = ?`, hex.EncodeToString(mac.Sum(nil))},
	} {
		// A relay that never had the gateway has none of its tables.
		if have, err := column(db, `SELECT name FROM sqlite_master WHERE name = '`+q.table+`'`); err != nil {
			p.t.Fatal(err)
		} else if len(have) == 0 {
			continue
		}
		res, err := db.Exec(q.sql, q.to, l.Stored)
		if err != nil {
			p.t.Fatal(err)
		}
		n, _ := res.RowsAffected()
		changed += n
	}
	if changed != 1 {
		p.problem("%s stands for %d rows of the state copy", l.StandIn, changed)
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

// signingKeys are the keys one address is signed for with.
type signingKeys struct{ standard, hmac []string }

func (p *replayer) addKeys(address string, k signingKeys) {
	have := p.keys[address]
	p.keys[address] = signingKeys{append(have.standard, k.standard...), append(have.hmac, k.hmac...)}
}

// knownKeys collects the signing keys of the state copy and those the
// recorded requests bring.
func (p *replayer) knownKeys() {
	p.keys = map[string]signingKeys{}
	cfg, err := wake.LoadConfig(filepath.Join(p.state, "wake.json"))
	if err != nil {
		p.t.Fatal(err)
	}
	agents := map[string]signingKeys{}
	for name, t := range cfg {
		for i, part := range append([]wake.Target{t}, t.Fallback...) {
			k := signingKeys{[]string{part.SigningSecret}, []string{part.HMACSecret}}
			p.addKeys(part.URL, k)
			if i == 0 {
				agents[name] = k
			}
		}
	}
	db, err := sql.Open("sqlite", filepath.Join(p.state, "relay.db"))
	if err != nil {
		p.t.Fatal(err)
	}
	defer db.Close()
	subs, err := column(db, `SELECT callback_url || char(10) || signing_secret FROM gw_event_subscriptions`)
	if err != nil && !strings.Contains(err.Error(), "no such table") {
		p.t.Fatal(err)
	}
	for _, s := range subs {
		address, key, _ := strings.Cut(s, "\n")
		p.addKeys(address, signingKeys{standard: []string{key}})
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
			for _, name := range []string{"callbackUrl", "callback_url", "url"} {
				if address, ok := v[name].(string); ok {
					key, _ := v["secret"].(string)
					p.addKeys(address, signingKeys{standard: []string{key}})
				}
			}
		}
	}
	for _, l := range p.requests {
		if l.Body == nil || l.Body.JSON == nil {
			continue
		}
		var body any
		_ = json.Unmarshal(l.Body.JSON, &body)
		agent, ok := strings.CutPrefix(l.Path, "/v1/admin/wake-config/")
		if !ok {
			walk(body)
			continue
		}
		// Keys that are not named again stay.
		in, _ := body.(map[string]any)
		k := agents[agent]
		if v, ok := in["signing_secret"].(string); ok {
			k.standard = []string{v}
		}
		if v, ok := in["hmac_secret"].(string); ok {
			k.hmac = []string{v}
		}
		agents[agent] = k
		if address, ok := in["webhook"].(string); ok {
			p.addKeys(address, k)
		}
	}
}

// checkSignature verifies the signature header name of a send the way its
// receiver would, with the keys that stand in for the real ones.
func (p *replayer) checkSignature(name string, req *http.Request, body []byte) error {
	value := req.Header.Get(name)
	if name == "Authorization" {
		return p.checkVAPID(value, req.URL)
	}
	// What follows a redirect has the signature of the first request.
	first := req
	for first.Response != nil {
		first = first.Response.Request
	}
	keys := p.keys[first.URL.String()]
	for _, key := range keys.standard {
		ts, err := strconv.ParseInt(req.Header.Get("Webhook-Timestamp"), 10, 64)
		if name == "Webhook-Signature" && key != "" && err == nil && webhooksign.Verify(key, req.Header.Get("Webhook-Id"), ts, body, value) {
			return nil
		}
	}
	for _, key := range keys.hmac {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write(body)
		if name == "X-Hub-Signature-256" && key != "" && value == "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			return nil
		}
	}
	return fmt.Errorf("%s %q was not made with a key of %s", name, value, first.URL)
}

// checkVAPID verifies a push request's token (RFC 8292) against the relay's
// own push key.
func (p *replayer) checkVAPID(value string, to *url.URL) error {
	raw, err := os.ReadFile(filepath.Join(p.state, relay.PushKeyFile))
	if err != nil {
		return err
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return err
	}
	public, _ := key.PublicKey.Bytes()
	token, given, _ := strings.Cut(strings.TrimPrefix(value, "vapid t="), ", k=")
	if given != base64.RawURLEncoding.EncodeToString(public) {
		return fmt.Errorf("signed for another push key: %q", value)
	}
	before, after, ok := strings.CutLast(token, ".")
	if !ok {
		return fmt.Errorf("no push token in %q", value)
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(after)
	sum := sha256.Sum256([]byte(before))
	if err != nil || len(sig) != 64 || !ecdsa.Verify(&key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return fmt.Errorf("the push token's signature is wrong: %q", token)
	}
	_, claims, _ := strings.Cut(before, ".")
	var c struct {
		Aud string
		Exp int64
	}
	if raw, err = base64.RawURLEncoding.DecodeString(claims); err == nil {
		err = json.Unmarshal(raw, &c)
	}
	if left := time.Until(time.Unix(c.Exp, 0)); err != nil || c.Aud != to.Scheme+"://"+to.Host || left <= 0 || left > 24*time.Hour {
		return fmt.Errorf("the push token's claims are wrong: %s", raw)
	}
	return nil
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
	p.running = true
	defer func() { p.running = false }()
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
// It keeps c's timeout and what c does with a redirect.
func (p *replayer) Client(kind string, c *http.Client) *http.Client {
	return withTransport(c, replayTransport{p, kind})
}

// withTransport is c, or the relay's usual client, sending through rt.
func withTransport(c *http.Client, rt http.RoundTripper) *http.Client {
	if c == nil {
		c = client.New(client.APIClient)
	}
	out := *c
	out.Transport = rt
	return &out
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
	if s == nil && !p.sureOf(time.Now().Add(longestSend)) {
		<-req.Context().Done() // it had not ended when the recording did
		return nil, req.Context().Err()
	}
	if s == nil {
		p.problem("the replay made a %s request the recording does not have: %s %s %s", kind, req.Method, req.URL, body)
		return nil, errors.New("not in the recording")
	}
	what := fmt.Sprintf("%s sent to %s at %s", kind, s.URL, s.At.Format(time.TimeOnly))
	p.note(what, p.ids.times(s.At, time.Now().UTC()))
	u, _ := url.Parse(s.URL)
	p.note(what+" query", p.ids.fields(u.Query(), req.URL.Query()))
	if p.alter != nil {
		p.alter(req.Header)
	}
	p.note(what+" headers", p.ids.headers(s.Headers, req.Header, s.Hidden))
	for name, vs := range s.Headers {
		if strings.Contains(vs[0], "tincan-test-signature") {
			if err := p.checkSignature(name, req, body); err != nil {
				p.problem("%s: %v", what, err)
			}
		}
	}
	p.note(what+" body", p.ids.body(s.Body, body))
	// The recording says when the send was over, not when its headers came.
	// An answer that broke off gives them first and then fails.
	failure := func() error {
		switch s.Error {
		case "":
			return nil
		case "canceled":
			<-req.Context().Done()
			return req.Context().Err()
		case "timeout":
			return replayTimeout{}
		}
		return errors.New(p.fill(s.Detail))
	}
	wait := func() error {
		select {
		case <-time.After(s.End.Sub(s.At)):
			return failure()
		case <-req.Context().Done():
			return req.Context().Err()
		}
	}
	if s.Status == 0 || s.Error == "" {
		if err := wait(); err != nil {
			return nil, err
		}
	}
	resp := &http.Response{StatusCode: s.Status, Status: fmt.Sprintf("%d %s", s.Status, http.StatusText(s.Status)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: http.Header{}, Request: req}
	for k, vs := range s.Got {
		for _, v := range vs {
			resp.Header.Add(k, p.fill(v))
		}
	}
	raw := p.bytes(s.answered)
	// A receiver that repeated the signature repeats the replay's.
	for _, name := range []string{"Webhook-Signature", "X-Hub-Signature-256"} {
		if _, sig, ok := strings.Cut(strings.Replace(req.Header.Get(name), "sha256=", "v1,", 1), ","); ok {
			raw = bytes.ReplaceAll(raw, []byte("tincan-test-signature"), []byte(sig))
		}
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	if s.Error != "" {
		resp.Body, resp.ContentLength = io.NopCloser(io.MultiReader(bytes.NewReader(raw), readerFunc(func([]byte) (int, error) { return 0, wait() }))), -1
	}
	return resp, nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(b []byte) (int, error) { return f(b) }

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
	what := fmt.Sprintf("request %d, %s %s", l.N, l.Method, l.Path)
	if l.Gone && l.Status == 0 {
		if w.status != 0 {
			p.problem("%s: status %d, recorded no answer before the caller hung up", what, w.status)
		}
		return
	}
	if l.Gone && w.status == 0 {
		p.problem("%s: no answer before the caller hung up, recorded status %d", what, l.Status)
		return
	}
	w.WriteHeader(http.StatusOK)
	got := w.body.Bytes()
	if p.alterBody != nil {
		got = p.alterBody(got)
	}
	if p.alterAnswer != nil {
		p.alterAnswer(w.sent)
	}
	p.note(what, p.ids.times(l.End, time.Now().UTC()))
	if w.status != l.Status {
		p.problem("%s: status %d, recorded %d: %s", what, w.status, l.Status, got)
		return
	}
	p.note(what+" answer headers", p.ids.headers(l.Got, w.sent, l.Hidden))
	if l.Gone {
		p.note(what+" answer", p.ids.begun(l.answered, got))
	} else {
		p.note(what+" answer", p.ids.body(l.answered, got))
	}
}

// idMap lines up what the recorded relay made up with what the replay did.
type idMap struct {
	mu       sync.Mutex
	got, rec map[string]string
	// trial has the pairs of a comparison that is only tried.
	trial  *idMap
	slack  time.Duration
	filler *strings.Replacer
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

// known reports whether rec and got are a pair, and whether either is part
// of one.
func (m *idMap) known(rec, got string) (pair, either bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.got[rec]
	r, back := m.rec[got]
	if m.trial != nil && !ok && !back {
		return m.trial.known(rec, got)
	}
	return ok && back && g == got && r == rec, ok || back
}

// bind pairs a recorded id with the replay's, once and for good.
func (m *idMap) bind(rec, got string) bool {
	if pair, either := m.known(rec, got); either {
		return pair
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	to := m
	if m.trial != nil {
		to = m.trial
	}
	to.got[rec], to.rec[got], to.filler = got, rec, nil
	return true
}

// try compares without keeping the pairs.
func (m *idMap) try(rec, got any) []string {
	m.trial = newIDMap()
	defer func() { m.trial = nil }()
	return m.compare("", rec, got)
}

// compare lists the differences of two values. An id can be in a text
// before it is in its own field, so the pairs are made first.
func (m *idMap) compare(name string, rec, got any) []string {
	m.value(name, rec, got)
	return m.value(name, rec, got)
}

func (m *idMap) times(rec, got time.Time) []string {
	if d := got.Sub(rec); d > m.slack || d < -m.slack {
		return []string{fmt.Sprintf("at %s, recorded %s", got, rec)}
	}
	return nil
}

// The relay makes up a value only in fields with these names, and each has
// one of these shapes. Everything else must be the same in both.
var (
	idField = regexp.MustCompile(`(?i)(^|_)ids?$|[a-z]Id$|^(current|missed|next|previous|result)_request$|^(idempotency_key|group)$`)
	ids     = []*regexp.Regexp{
		regexp.MustCompile(`^[0-9a-f]{20}$`),              // requests, attachments, subscriptions
		regexp.MustCompile(`^evt_[0-9a-f]{32}$`),          // gateway events
		regexp.MustCompile(`^sub_[0-9a-f]{32}$`),          // event subscriptions
		regexp.MustCompile(`^tincan-[A-Za-z0-9_-]{16}$`),  // gateway clients
		regexp.MustCompile(`^agent-tincan-[0-9a-f]{24}$`), // wakes
		regexp.MustCompile(`^(group-)?[A-Z2-7]{26}$`),     // idempotency keys and groups
	}
	hashField = regexp.MustCompile(`^(hash|prev_hash|send_hash|code)$`)
	hashes    = []*regexp.Regexp{regexp.MustCompile(`^[0-9a-f]{64}$`)}
	// A secret the relay made has a stand-in of its kind in the recording.
	secretField = regexp.MustCompile(`^(code|access_token|refresh_token|relay_key|challenge|(\w+_)?nonce)$`)
	standInRE   = regexp.MustCompile(`^tincan-test-([a-z-]+)-\d+$`)
	secretKinds = map[string]*regexp.Regexp{
		"join-code": regexp.MustCompile(`^([A-Z0-9]{4}-[A-Z0-9]{4}|[A-Z0-9]{3}-[A-Z0-9]{3})$`),
		"auth-code": regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`),
		"token":     regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`),
		"nonce":     regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`),
		"challenge": regexp.MustCompile(`^[A-Za-z0-9_-]{32}$`),
		"relay-key": regexp.MustCompile(`^[0-9a-f]{64}$`),
	}
	// Inside a text the relay makes up the marks around quoted words, the id
	// it says to ask for, and the tag of an email.
	places = []struct{ before, shape *regexp.Regexp }{
		{regexp.MustCompile(`<<<(END )?(GUEST|REPLY|TASK) $`), regexp.MustCompile(`^([0-9a-f]{16}|[A-Z2-7]{16})$`)},
		{regexp.MustCompile(`\bRequest id $`), ids[0]},
		{regexp.MustCompile(`\[tincan [A-Za-z0-9_-]+\.$`), regexp.MustCompile(`^(tincan-test-email-tag-\d+|[A-Za-z0-9_-]{16,})$`)},
	}

	// The clocks differ a little in fields that hold a time, and where a
	// text says how long ago something was.
	timeField = regexp.MustCompile(`(?i)(^|_)(at|since|until|expires|timestamp)$|[a-z]At$|^last_(active|poll|post|request)$|^next_poll$`)
	timePlace = regexp.MustCompile(`^first poll since the wake at $`)
	unixTime  = regexp.MustCompile(`^\d{10}$`)
	partRE    = regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]\d\d:\d\d)|[A-Za-z0-9_-]+|[^A-Za-z0-9_-]+`)
)

// made reports whether the relay made up rec, the whole value of a field,
// and got can be what the replay made up for it.
func made(name, rec, got string) bool {
	name = strings.ReplaceAll(name, "-", "_")
	both := func(shapes []*regexp.Regexp) bool {
		return slices.ContainsFunc(shapes, func(re *regexp.Regexp) bool { return re.MatchString(rec) && re.MatchString(got) })
	}
	if k := standInRE.FindStringSubmatch(rec); k != nil && secretField.MatchString(name) {
		return secretKinds[k[1]] != nil && secretKinds[k[1]].MatchString(got)
	}
	return idField.MatchString(name) && both(ids) || hashField.MatchString(name) && both(hashes)
}

// text compares two strings, the value of the field name or a part of it.
func (m *idMap) text(name, rec, got string) []string {
	if rec == got {
		return nil
	}
	if made(name, rec, got) && m.bind(rec, got) {
		return nil
	}
	differ := []string{fmt.Sprintf("%.300q, recorded %.300q", got, rec)}
	a, b := partRE.FindAllString(rec, -1), partRE.FindAllString(got, -1)
	if len(a) != len(b) {
		return differ
	}
	timed := timeField.MatchString(strings.ReplaceAll(name, "-", "_"))
	before := ""
	for i := range a {
		if a[i] != b[i] && !m.part(a, b, i, before, timed) {
			return differ
		}
		before += a[i]
	}
	return nil
}

// part reports whether the parts a[i] and b[i] of two texts mean the same.
func (m *idMap) part(a, b []string, i int, before string, timed bool) bool {
	if pair, either := m.known(a[i], b[i]); either {
		return pair
	}
	for _, p := range places {
		if p.before.MatchString(before) && p.shape.MatchString(a[i]) && p.shape.MatchString(b[i]) {
			return m.bind(a[i], b[i])
		}
	}
	at, err1 := time.Parse(time.RFC3339Nano, a[i])
	bt, err2 := time.Parse(time.RFC3339Nano, b[i])
	if err1 == nil && err2 == nil {
		return (timed && len(a) == 1 || timePlace.MatchString(before)) && m.times(at, bt) == nil
	}
	if timed && len(a) == 1 && unixTime.MatchString(a[i]) && unixTime.MatchString(b[i]) {
		x, _ := strconv.ParseInt(a[i], 10, 64)
		y, _ := strconv.ParseInt(b[i], 10, 64)
		return m.times(time.Unix(x, 0), time.Unix(y, 0)) == nil
	}
	x, err1 := time.ParseDuration(a[i])
	y, err2 := time.ParseDuration(b[i])
	ago := i+1 < len(a) && strings.HasPrefix(strings.Join(a[i+1:min(i+4, len(a))], ""), " ago")
	return err1 == nil && err2 == nil && (ago || strings.HasSuffix(before, "median=")) && (x-y).Abs() <= m.slack
}

// elapsed are the number fields that say how long something took or lasts.
var elapsed = regexp.MustCompile(`(?i)(age|uptime|^for)_seconds$|^busy_for$|^(median_reply|probe)_ms$|^nextPollMs$|^expires_in$`)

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
		return at(m.text(name, r, g))
	case float64:
		g, ok := got.(float64)
		if !ok {
			break
		}
		slack := 0.0
		if span := elapsed.MatchString(name); span || timeField.MatchString(name) {
			slack = m.slack.Seconds()
			if r > 1e12 || span && strings.HasSuffix(strings.ToLower(name), "ms") {
				slack = float64(m.slack / time.Millisecond)
			}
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
			out = append(out, m.text(k, strings.Join(vs, "\n"), strings.Join(got[k], "\n"))...)
		}
	}
	return out
}

// headers compares two sets of headers. hidden is how many fields the
// recorded line left out.
func (m *idMap) headers(rec, got http.Header, hidden int) []string {
	var out []string
	for k, vs := range got {
		written, counted := relay.HeaderRecorded(k)
		if rec[k] == nil && (written || counted && hidden == 0) {
			out = append(out, fmt.Sprintf("%s: %q, not recorded", k, vs))
		}
	}
	for k, vs := range rec {
		r, g := strings.Join(vs, "\n"), strings.Join(got.Values(k), "\n")
		if k == "Host" || k == "Last-Modified" || k == "User-Agent" && g == "" || strings.Contains(r, "tincan-test-signature") && g != "" {
			continue // net/http's own, or a signature, which is checked by itself
		}
		if k == "Location" {
			ru, _ := url.Parse(r)
			gu, err := url.Parse(g)
			if err == nil && ru.Host == gu.Host && ru.Path == gu.Path {
				out = append(out, m.fields(ru.Query(), gu.Query())...)
				continue
			}
		}
		out = append(out, m.compare(k, r, g)...)
	}
	return out
}

func (m *idMap) body(rec *replayBody, got []byte) []string {
	if rec == nil {
		if len(got) > 0 {
			return []string{fmt.Sprintf("has a body, recorded none: %.200q", got)}
		}
		return nil
	}
	switch {
	case rec.JSON != nil:
		return m.json(rec.JSON, got)
	case rec.Events != nil:
		return m.events(rec.Events, eventsOf(got))
	case rec.Base64 != "":
		if base64.StdEncoding.EncodeToString(got) != rec.Base64 {
			return []string{fmt.Sprintf("%d other bytes", len(got))}
		}
	case rec.Text != "":
		return m.text("text", rec.Text, string(got))
	case rec.Opaque != nil && rec.Opaque.SHA256 != "":
		if h := sha256.Sum256(got); hex.EncodeToString(h[:]) != rec.Opaque.SHA256 {
			return []string{"another file"}
		}
	case rec.Opaque != nil && rec.Opaque.Type != "text/html" && int64(len(got)) != rec.Opaque.Bytes: // a page has values with stand-ins of another length
		return []string{fmt.Sprintf("%d bytes, recorded %d", len(got), rec.Opaque.Bytes)}
	case rec.Form != nil:
		return []string{"a form, which no answer or send of the relay is"}
	case rec.Opaque == nil: // a stream without events
		return m.events(nil, eventsOf(got))
	}
	return nil
}

// begun compares an answer whose caller hung up. The replay has to have all
// that the recorded relay wrote until then. It can have a little more: the
// recorded relay may have seen the caller leave just before its next write.
func (m *idMap) begun(rec *replayBody, got []byte) []string {
	if rec != nil && rec.Opaque != nil {
		if n := rec.Opaque.Bytes; int64(len(got)) > n {
			got = got[:n]
		}
		return m.body(rec, got)
	}
	if rec != nil && (rec.JSON != nil || rec.Text != "" || rec.Base64 != "" || rec.Form != nil) {
		return m.body(rec, got)
	}
	var want []replayEvent
	if rec != nil {
		want = rec.Events
	}
	if n := len(want); n > 0 && want[n-1].JSON == nil {
		want = want[:n-1] // the write that failed
	}
	have := eventsOf(got)
	if len(have) == len(want)+1 {
		have = have[:len(want)]
	}
	return m.events(want, have)
}

func (m *idMap) json(rec, got json.RawMessage) []string {
	var rv, gv any
	if err := json.Unmarshal(got, &gv); err != nil {
		return []string{fmt.Sprintf("not JSON: %.200q", got)}
	}
	_ = json.Unmarshal(rec, &rv)
	return m.compare("", rv, gv)
}

func (m *idMap) events(rec, got []replayEvent) []string {
	if len(got) != len(rec) {
		return []string{fmt.Sprintf("%d events, recorded %d", len(got), len(rec))}
	}
	var out []string
	for i, e := range rec {
		out = append(out, m.compare("event", e.Event, got[i].Event)...)
		out = append(out, m.compare("id", e.ID, got[i].ID)...)
		if e.JSON != nil || got[i].JSON != nil {
			out = append(out, m.json(e.JSON, got[i].JSON)...)
		}
	}
	return out
}

// eventsOf takes an event stream apart.
func eventsOf(raw []byte) []replayEvent {
	var out []replayEvent
	for block := range strings.SplitSeq(string(raw), "\n\n") {
		var e replayEvent
		var data []string
		for l := range strings.SplitSeq(block, "\n") {
			switch name, v, _ := strings.Cut(l, ":"); name {
			case "event":
				e.Event = strings.TrimPrefix(v, " ")
			case "id":
				e.ID = strings.TrimPrefix(v, " ")
			case "data":
				data = append(data, strings.TrimPrefix(v, " "))
			}
		}
		if data != nil {
			e.JSON = json.RawMessage(strings.Join(data, "\n"))
		}
		if data != nil || e.Event != "" {
			out = append(out, e)
		}
	}
	return out
}

// The comparison of answers notices each of these.
func TestReplayComparesBodies(t *testing.T) {
	stream := "event: message\nid: 1\ndata: {\"a\":1}\n\n: still here\n\nid: 2\ndata: {\"a\":2}\n\n"
	two := &replayBody{Events: []replayEvent{{"message", "1", json.RawMessage(`{"a":1}`)}, {"", "2", json.RawMessage(`{"a":2}`)}}}
	cut := &replayBody{Events: append(slices.Clone(two.Events), replayEvent{Event: "message"})}
	upload := &replayBody{Base64: base64.StdEncoding.EncodeToString([]byte("line one"))}
	more := stream + "id: 3\ndata: {\"a\":3}\n\n"
	for _, tc := range []struct {
		what       string
		rec        *replayBody
		got        string
		same, gone bool // without and with a caller that hung up
	}{
		{"the same stream", two, stream, true, true},
		{"one event more", two, more, false, true},
		{"two events more", two, more + more[len(stream):], false, false},
		{"an event less", two, stream[:strings.Index(stream, "id: 2")], false, false},
		{"another event", two, strings.Replace(stream, `"a":2`, `"a":3`, 1), false, false},
		{"another cursor", two, strings.Replace(stream, "id: 2", "id: 9", 1), false, false},
		{"another name", two, strings.Replace(stream, "message", "error", 1), false, false},
		{"no stream", two, "", false, false},
		{"a write that failed", cut, more, false, true},
		{"nothing after a write that failed", cut, stream, false, true},
		{"events where there were none", &replayBody{}, stream, false, false},
		{"the same upload", upload, "line one", true, true},
		{"an upload changed in place", upload, "line two", false, false},
		{"no upload", upload, "", false, false},
		{"a file cut short", &replayBody{Opaque: opaqueOf("line")}, "line one", false, true},
		{"another file cut short", &replayBody{Opaque: opaqueOf("lone")}, "line one", false, false},
		{"less of a file", &replayBody{Opaque: opaqueOf("line one")}, "line", false, false},
	} {
		if d := newIDMap().body(tc.rec, []byte(tc.got)); (d == nil) != tc.same {
			t.Errorf("%s: %q", tc.what, d)
		}
		if d := newIDMap().begun(tc.rec, []byte(tc.got)); (d == nil) != tc.gone {
			t.Errorf("%s, and the caller hung up: %q", tc.what, d)
		}
	}
}

func opaqueOf(s string) *replayOpaque {
	h := sha256.Sum256([]byte(s))
	return &replayOpaque{Bytes: int64(len(s)), SHA256: hex.EncodeToString(h[:])}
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
			for _, d := range ids.compare(table, a[i], b[i]) {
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
