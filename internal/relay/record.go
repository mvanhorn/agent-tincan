//go:build tincan_record

package relay

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/wake"
)

// RecordFormat is the recording format this relay writes
// (contract/relay/record.md).
const RecordFormat = 1

// RecordingsDir holds every recording, in the state directory.
const RecordingsDir = "recordings"

const (
	// recordMaxBytes is what every recording under RecordingsDir may take
	// together, state copies included. record.md says where it comes from.
	recordMaxBytes = 2 << 30
	// recordReserveBytes is the free disk space a recording leaves alone.
	recordReserveBytes = 5 << 30
	// recordMaxAnswer is the longest answer kept in full.
	recordMaxAnswer = 4 << 20
	// recordMaxReceived is the longest answer to a send kept in full, the
	// most any reader in the relay takes (wake's AgentMail client).
	recordMaxReceived = 8 << 20
	// recordMaxQueued is how many bytes may wait for the disk.
	recordMaxQueued = 64 << 20
	// recordJobBytes is added for each waiting line, for what is not its text.
	recordJobBytes = 1 << 10
	// recordCloseWait is how long a relay that is stopping waits for what is
	// still queued.
	recordCloseWait = 5 * time.Second
	// recordEffort bounds the comparing done to find secrets in one message.
	recordEffort = 1 << 30
	// partialSuffix marks a recording whose state copy is not finished: it
	// can hold secrets as they are.
	partialSuffix = ".partial"
)

// Tap is what a recording build puts around the relay: the recorder, or in
// tests the replay's stand-ins.
type Tap interface {
	// Client wraps the client the relay sends with: "wake" for webhooks and
	// AgentMail, "push" or "callback". A nil client is the relay's usual one.
	Client(kind string, c *http.Client) *http.Client
	// Resolver wraps the relay's view of the tailnet.
	Resolver(who identity.Resolver) identity.Resolver
	// Handler wraps what one surface serves.
	Handler(surface, address string, h http.Handler) http.Handler
	// Timed is called as a piece of clock-driven work begins.
	Timed(work string)
	// Serving is called once the relay knows its own addresses.
	Serving(ctx context.Context, who any, urls, hosts []string)
	// Stopping is called when the relay has been told to stop.
	Stopping()
	// Close is called after everything else has ended.
	Close()
}

// Recorder passes the relay's traffic to a Tap. The zero Recorder has none
// and changes nothing.
type Recorder struct{ Tap Tap }

func (r Recorder) Client(kind string, c *http.Client) *http.Client {
	if r.Tap == nil {
		return c
	}
	return r.Tap.Client(kind, c)
}

func (r Recorder) Resolver(who identity.Resolver) identity.Resolver {
	if r.Tap == nil {
		return who
	}
	return r.Tap.Resolver(who)
}

func (r Recorder) Handler(surface, address string, h http.Handler) http.Handler {
	if r.Tap == nil {
		return h
	}
	return r.Tap.Handler(surface, address, h)
}

func (r Recorder) Timed(work string) {
	if r.Tap != nil {
		r.Tap.Timed(work)
	}
}

func (r Recorder) Serving(ctx context.Context, who any, urls, hosts []string) {
	if r.Tap != nil {
		r.Tap.Serving(ctx, who, urls, hosts)
	}
}

func (r Recorder) Stopping() {
	if r.Tap != nil {
		r.Tap.Stopping()
	}
}

func (r Recorder) Close() {
	if r.Tap != nil {
		r.Tap.Close()
	}
}

// recordKey is the context key of the request being recorded.
type recordKey struct{}

// arrival is one request while the relay is answering it.
type arrival struct {
	n     int64
	mu    sync.Mutex
	agent string
}

// NoteAgent tells the recorder which agent the relay took the request of
// ctx to be from. The first name stays.
func NoteAgent(ctx context.Context, agent string) {
	if a, ok := ctx.Value(recordKey{}).(*arrival); ok {
		a.mu.Lock()
		if a.agent == "" {
			a.agent = agent
		}
		a.mu.Unlock()
	}
}

// RecordOptions says where and how much OpenRecording may write. A zero
// limit means the built-in one.
type RecordOptions struct {
	StateDir string
	Version  string
	// Flags are the relay's flags by name; HiddenFlags names those left out.
	Flags       map[string]string
	HiddenFlags []string
	MaxBytes    int64
	Reserve     int64
	// FreeBytes reads the free disk space; nil means the disk's own.
	FreeBytes func(dir string) (int64, error)
	// Create opens the recording's file; nil means a new file on the disk.
	Create func(path string) (io.WriteCloser, error)
	// MaxQueued and CloseWait replace recordMaxQueued and recordCloseWait.
	MaxQueued int64
	CloseWait time.Duration
}

// Recording writes one recording. It never fails or delays the relay: the
// relay's own goroutines only hand over what they saw, and one goroutine
// redacts it and writes it to the disk. Whatever goes wrong ends the
// recording and is logged.
type Recording struct {
	dir       string
	max       int64
	reserve   int64
	free      func(string) (int64, error)
	maxQueued int64
	closeWait time.Duration

	on atomic.Bool  // false once the recording takes nothing more
	n  atomic.Int64 // requests so far

	mu     sync.Mutex
	queue  []job
	queued int64         // bytes in queue and in the job being done
	ready  chan struct{} // there may be a job
	done   chan struct{} // the writer has ended

	// The writer's own, and OpenRecording's before it starts.
	f       io.WriteCloser
	size    int64 // all recordings together
	secrets *secretBook
	answers map[[sha256.Size]byte]int // tailnet answers already written
}

// job is one thing to write, and how many bytes it holds until then.
type job struct {
	bytes int64
	write func()
}

// OpenRecording copies the relay's state and starts a recording of what
// follows. Call it when no relay is running on the state directory and
// before its database is opened. On an error nothing is recorded and what
// was copied is gone. When ctx ends the copy stops.
func OpenRecording(ctx context.Context, o RecordOptions) (rec *Recording, err error) {
	if o.MaxBytes == 0 {
		o.MaxBytes = recordMaxBytes
	}
	if o.Reserve == 0 {
		o.Reserve = recordReserveBytes
	}
	if o.FreeBytes == nil {
		o.FreeBytes = freeDiskBytes
	}
	if o.Create == nil {
		o.Create = func(path string) (io.WriteCloser, error) {
			return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		}
	}
	all := filepath.Join(o.StateDir, RecordingsDir)
	r := &Recording{max: o.MaxBytes, reserve: o.Reserve, free: o.FreeBytes, maxQueued: cmp.Or(o.MaxQueued, recordMaxQueued), closeWait: cmp.Or(o.CloseWait, recordCloseWait),
		ready: make(chan struct{}, 1), done: make(chan struct{}), secrets: newSecretBook(), answers: map[[sha256.Size]byte]int{}}
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("recorder failed: %v", p)
		}
		if err != nil {
			if r.f != nil {
				r.f.Close()
			}
			if r.dir != "" {
				os.RemoveAll(r.dir)
			}
			rec = nil
		}
	}()
	if c, err := net.DialTimeout("unix", filepath.Join(o.StateDir, "admin.sock"), time.Second); err == nil {
		c.Close()
		return nil, errors.New("another relay is running on this state directory")
	}
	if err := os.MkdirAll(all, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(all, 0o700); err != nil {
		return nil, err
	}
	if err := removePartial(all); err != nil {
		return nil, err
	}
	if r.size, err = treeSize(all); err != nil {
		return nil, err
	}
	files, bytes, err := stateFiles(o.StateDir)
	if err != nil {
		return nil, err
	}
	if r.size+bytes > r.max {
		return nil, fmt.Errorf("the state copy needs %d bytes and recordings already hold %d of %d", bytes, r.size, r.max)
	}
	if free, err := r.free(all); err != nil {
		return nil, err
	} else if free >= 0 && free-bytes < r.reserve {
		return nil, fmt.Errorf("the state copy needs %d bytes and must leave %d of the %d free", bytes, r.reserve, free)
	}
	dir := filepath.Join(all, time.Now().UTC().Format("20060102T150405.000000000Z"))
	r.dir = dir + partialSuffix
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		return nil, err
	}
	if err := r.copyState(ctx, o.StateDir, filepath.Join(r.dir, "state"), files); err != nil {
		return nil, fmt.Errorf("state copy: %w", err)
	}
	if r.f, err = o.Create(filepath.Join(r.dir, "recording.jsonl")); err != nil {
		return nil, err
	}
	copied, err := treeSize(filepath.Join(r.dir, "state"))
	if err != nil {
		return nil, err
	}
	r.size += copied
	type start struct {
		Type        string            `json:"type"`
		Format      int               `json:"format"`
		Version     string            `json:"version"`
		At          time.Time         `json:"at"`
		Flags       map[string]string `json:"flags"`
		HiddenFlags []string          `json:"hidden_flags,omitempty"`
	}
	r.write(start{"recording", RecordFormat, o.Version, now(), o.Flags, o.HiddenFlags})
	r.flushSecrets()
	if r.f == nil {
		return nil, errors.New("could not write the first line")
	}
	if err := os.Rename(r.dir, dir); err != nil {
		return nil, err
	}
	r.dir = dir
	r.on.Store(true)
	go r.run()
	return r, nil
}

// removePartial deletes what starts that were cut short left in all.
func removePartial(all string) error {
	left, err := filepath.Glob(filepath.Join(all, "*"+partialSuffix))
	for _, dir := range left {
		err = errors.Join(err, os.RemoveAll(dir))
	}
	return err
}

// Dir is the recording's directory.
func (r *Recording) Dir() string { return r.dir }

func now() time.Time { return time.Now().UTC() }

// treeSize is how many bytes the files under dir hold.
func treeSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			n += fi.Size()
		}
		return err
	})
	return n, err
}

// record has the writer run fn, which holds about bytes of memory until
// then. When too much is waiting the recording ends instead: a request never
// waits for it.
func (r *Recording) record(bytes int, fn func()) {
	if r.on.Load() && !r.enqueue(int64(bytes), fn) {
		log.Printf("recording stopped (queue full: the disk did not keep up with %d bytes); the relay keeps running", r.maxQueued)
	}
}

func (r *Recording) enqueue(bytes int64, fn func()) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.on.Load() {
		return true
	}
	bytes += recordJobBytes
	full := r.queued+bytes > r.maxQueued
	if full {
		r.on.Store(false)
		bytes, fn = 0, func() { r.end("queue full", "") }
	}
	r.queue, r.queued = append(r.queue, job{bytes, fn}), r.queued+bytes
	select {
	case r.ready <- struct{}{}:
	default:
	}
	return !full
}

// run does the jobs in order until the recording ends.
func (r *Recording) run() {
	defer close(r.done)
	for range r.ready {
		for {
			r.mu.Lock()
			if len(r.queue) == 0 {
				r.mu.Unlock()
				break
			}
			j := r.queue[0]
			r.queue[0], r.queue = job{}, r.queue[1:]
			r.mu.Unlock()
			r.try(j.write)
			r.mu.Lock()
			r.queued -= j.bytes
			if r.f == nil {
				r.queue = nil
			}
			r.mu.Unlock()
			if r.f == nil {
				return
			}
		}
	}
}

// try runs fn. A panic in it ends the recording only.
func (r *Recording) try(fn func()) {
	defer func() {
		if p := recover(); p != nil {
			r.end("failed", fmt.Sprintf("%v", p))
		}
	}()
	fn()
	if r.secrets.keptBytes > maxKeptBytes {
		r.end("failed", fmt.Sprintf("more than %d bytes of secrets to look for", maxKeptBytes))
	}
}

// write adds one line.
func (r *Recording) write(line any) {
	if r.f == nil {
		return
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(line); err != nil {
		r.end("failed", err.Error())
		return
	}
	if r.size+int64(buf.Len()) > r.max {
		r.end("size limit", fmt.Sprintf("recordings may hold %d bytes", r.max))
		return
	}
	if free, err := r.free(r.dir); err != nil {
		r.end("failed", err.Error())
		return
	} else if free >= 0 && free-int64(buf.Len()) < r.reserve {
		r.end("disk reserve", fmt.Sprintf("%d bytes free, %d must stay free", free, r.reserve))
		return
	}
	n, err := r.f.Write(buf.Bytes())
	r.size += int64(n)
	if err != nil {
		r.end("failed", err.Error())
	}
}

// end writes the last line and closes the file.
func (r *Recording) end(reason, detail string) {
	if r.f == nil {
		return
	}
	r.on.Store(false)
	line, _ := json.Marshal(map[string]any{"type": "end", "at": now(), "reason": reason})
	r.f.Write(append(line, '\n'))
	r.f.Close()
	r.f = nil
	if reason != "stopped" && reason != "queue full" { // record logged that one
		log.Printf("recording stopped (%s: %s); the relay keeps running", reason, detail)
	}
}

// flushSecrets writes the stand-ins made since the last line, so each is
// introduced before it is used.
func (r *Recording) flushSecrets() {
	for _, s := range r.secrets.fresh {
		r.write(s)
	}
	r.secrets.fresh = nil
}

// Serving writes the relay's own addresses and node.
func (r *Recording) Serving(ctx context.Context, who any, urls, hosts []string) {
	var self *identity.Node
	if sn, ok := who.(interface {
		SelfNode(context.Context) (identity.Node, error)
	}); ok {
		if n, err := sn.SelfNode(ctx); err == nil {
			self = &n
		}
	}
	r.record(0, func() {
		for _, h := range hosts {
			r.secrets.own[hostName(h)] = true
		}
		line := map[string]any{"type": "serving", "urls": urls, "hosts": hosts}
		if self != nil {
			line["self"] = r.node(*self)
		}
		r.flushSecrets()
		r.write(line)
	})
}

// Timed writes the start of clock-driven work.
func (r *Recording) Timed(work string) {
	at := now()
	r.record(0, func() { r.write(map[string]any{"type": "timed", "work": work, "at": at}) })
}

// Stopping writes when the relay was told to stop.
func (r *Recording) Stopping() {
	at := now()
	r.record(0, func() { r.write(map[string]any{"type": "stopping", "at": at}) })
}

// Close ends the recording. It waits for what is queued, but not for long.
func (r *Recording) Close() {
	r.mu.Lock()
	if r.on.Swap(false) {
		r.queue = append(r.queue, job{write: func() { r.end("stopped", "") }})
		select {
		case r.ready <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()
	select {
	case <-r.done:
	case <-time.After(r.closeWait):
		log.Printf("the recording is cut short: the disk did not take it within %s", r.closeWait)
	}
}

// nodeLine is a tailnet node as written.
type nodeLine struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	User     string   `json:"user,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Key      string   `json:"key,omitempty"`
	Addrs    []string `json:"addrs,omitempty"`
	DNSName  string   `json:"dns_name,omitempty"`
	SharedIn bool     `json:"shared_in,omitempty"`
	Online   *bool    `json:"online,omitempty"`
	Self     bool     `json:"self,omitempty"`
}

func (r *Recording) node(n identity.Node) nodeLine {
	l := nodeLine{ID: n.ID, Name: n.Name, User: n.User, Tags: n.Tags, DNSName: n.DNSName, SharedIn: n.SharedIn}
	if n.Key != "" {
		l.Key = r.secrets.standIn(kindNodeKey, n.Key)
	}
	for _, a := range n.Addrs {
		l.Addrs = append(l.Addrs, a.String())
	}
	return l
}

// nodeBytes is about what n takes in memory.
func nodeBytes(n identity.Node) int {
	held := int(unsafe.Sizeof(identity.Peer{})) + len(n.ID) + len(n.Name) + len(n.User) + len(n.Key) + len(n.DNSName)
	for _, t := range n.Tags {
		held += int(unsafe.Sizeof(t)) + len(t)
	}
	for _, a := range n.Addrs {
		held += int(unsafe.Sizeof(a))
	}
	return held
}

// lookup writes one question to Tailscale, and its answer when it is new.
// The answer is kept until then and holds about held bytes.
func (r *Recording) lookup(ctx context.Context, at time.Time, call, arg string, held int, answer func() map[string]any, err error) {
	r.record(held, func() {
		var a map[string]any
		if err != nil {
			m := r.message("")
			a = map[string]any{"error": m.text(err.Error())}
		} else {
			a = answer()
		}
		r.flushSecrets()
		raw, _ := json.Marshal(a)
		sum := sha256.Sum256(raw)
		id, ok := r.answers[sum]
		if !ok {
			id = len(r.answers) + 1
			r.answers[sum] = id
			r.write(map[string]any{"type": "tailnet", "id": id, "answer": a})
		}
		line := map[string]any{"type": "lookup", "at": at, "call": call, "answer": id}
		if arg != "" {
			line["arg"] = arg
		}
		if in, ok := ctx.Value(recordKey{}).(*arrival); ok {
			line["request"] = in.n
		}
		r.write(line)
	})
}

// Resolver records every question asked of who.
func (r *Recording) Resolver(who identity.Resolver) identity.Resolver {
	return recordedResolver{who, r}
}

// recordedResolver answers like the resolver it wraps. Like
// identity.WithVirtual it has every optional method, and answers for a
// resolver without one as that wrapper does.
type recordedResolver struct {
	who identity.Resolver
	r   *Recording
}

func (v recordedResolver) WhoIs(ctx context.Context, addr string) (identity.Node, error) {
	at := now()
	n, err := v.who.WhoIs(ctx, addr)
	v.r.lookup(ctx, at, "whois", addr, nodeBytes(n), func() map[string]any { return map[string]any{"node": v.r.node(n)} }, err)
	return n, err
}

func (v recordedResolver) LookupNode(ctx context.Context, id string) (identity.Node, bool, error) {
	lk, ok := v.who.(identity.NodeLookup)
	if !ok {
		return identity.Node{}, false, nil
	}
	at := now()
	n, found, err := lk.LookupNode(ctx, id)
	v.r.lookup(ctx, at, "node", id, nodeBytes(n), func() map[string]any {
		if !found {
			return map[string]any{"found": false}
		}
		return map[string]any{"found": true, "node": v.r.node(n)}
	}, err)
	return n, found, err
}

func (v recordedResolver) Peers(ctx context.Context) ([]identity.Peer, error) {
	pl, ok := v.who.(identity.PeerLister)
	if !ok {
		return nil, errors.New("resolver has no tailnet peer list")
	}
	at := now()
	ps, err := pl.Peers(ctx)
	held := 0
	for _, p := range ps {
		held += nodeBytes(p.Node)
	}
	v.r.lookup(ctx, at, "peers", "", held, func() map[string]any {
		lines := []nodeLine{}
		for _, p := range ps {
			l := v.r.node(p.Node)
			l.Online, l.Self = &p.Online, p.Self
			lines = append(lines, l)
		}
		return map[string]any{"peers": lines}
	}, err)
	return ps, err
}

func (v recordedResolver) NodeOnline(ctx context.Context, id string) (online, found bool, err error) {
	ns, ok := v.who.(identity.NodeStatus)
	if !ok {
		return false, false, nil
	}
	at := now()
	online, found, err = ns.NodeOnline(ctx, id)
	v.r.lookup(ctx, at, "online", id, 0, func() map[string]any { return map[string]any{"online": online, "found": found} }, err)
	return online, found, err
}

// requestLine is one request as written.
type requestLine struct {
	Type    string              `json:"type"`
	N       int64               `json:"n"`
	Surface string              `json:"surface"`
	At      time.Time           `json:"at"`
	End     time.Time           `json:"end"`
	From    string              `json:"from,omitempty"`
	Agent   string              `json:"agent,omitempty"`
	Method  string              `json:"method"`
	Path    string              `json:"path"`
	Query   map[string][]string `json:"query,omitempty"`
	Headers map[string][]string `json:"headers,omitempty"`
	Body    *body               `json:"body,omitempty"`
	// Length is the body length the caller announced, when the relay did
	// not read that much.
	Length        int64               `json:"length,omitempty"`
	Gone          bool                `json:"gone,omitempty"`
	Status        int                 `json:"status"`
	AnswerHeaders map[string][]string `json:"answer_headers,omitempty"`
	Answer        *body               `json:"answer,omitempty"`
	Hidden        int                 `json:"hidden,omitempty"`
}

// Handler records every request h answers.
func (r *Recording) Handler(surface, address string, h http.Handler) http.Handler {
	r.record(0, func() {
		line := map[string]any{"type": "surface", "name": surface}
		if address != "" {
			line["address"] = address
			if u, err := url.Parse(address); err == nil && u.Hostname() != "" {
				r.secrets.own[hostName(u.Host)] = true
			} else {
				r.secrets.own[hostName(address)] = true
			}
		}
		r.write(line)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.on.Load() {
			h.ServeHTTP(w, req)
			return
		}
		in, at := &arrival{n: r.n.Add(1)}, now()
		// Handlers and the mux may change req, so what came in is kept here.
		line := requestLine{Type: "request", N: in.n, Surface: surface, At: at, From: req.RemoteAddr, Method: req.Method}
		path, query, headers, length := req.URL.Path, req.URL.Query(), req.Header.Clone(), req.ContentLength
		headers.Set("Host", req.Host)
		sent := &bytes.Buffer{}
		if req.Body != nil {
			req.Body = &teeBody{req.Body, r, sent}
		}
		out := &answerWriter{ResponseWriter: w, r: r}
		defer func() {
			line.End = now()
			line.Gone = req.Context().Err() != nil
			if length > int64(sent.Len()) {
				line.Length = length
			}
			in.mu.Lock()
			line.Agent = in.agent
			in.mu.Unlock()
			line.Status = max(out.status, 0)
			if out.status == 0 && !line.Gone {
				line.Status = http.StatusOK
			}
			answered := out.sentHeaders().Clone()
			held := len(req.URL.RawQuery) + headerBytes(headers) + sent.Len() + headerBytes(answered) + out.kept.Len()
			r.record(held, func() {
				m := r.message(surface)
				// The first pass learns the message's secrets, so the second
				// finds them wherever they appear in it.
				for m.learning = true; ; m.learning = false {
					m.hidden, m.answering = 0, false
					line.Path = m.path(path)
					line.Query = m.fields(query, queryFields)
					line.Headers = m.headers(headers)
					line.Body = m.body(headers.Get("Content-Type"), sent.Bytes(), line.Path == uploadPath, "")
					m.answering = true
					line.AnswerHeaders = m.headers(answered)
					line.Answer = m.answer(line.Path, answered.Get("Content-Type"), out)
					if !m.learning {
						break
					}
				}
				line.Hidden = m.hidden
				r.flushSecrets()
				r.write(line)
			})
		}()
		h.ServeHTTP(out, req.WithContext(context.WithValue(req.Context(), recordKey{}, in)))
	})
}

func headerBytes(h http.Header) int {
	n := 0
	for k, vs := range h {
		for _, v := range vs {
			n += len(k) + len(v)
		}
	}
	return n
}

// teeBody keeps what is read from a request body.
type teeBody struct {
	io.ReadCloser
	r    *Recording
	kept *bytes.Buffer
}

func (t *teeBody) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	if t.r.on.Load() {
		t.kept.Write(p[:n])
	}
	return n, err
}

// answerWriter keeps the answer it passes on, up to recordMaxAnswer, and a
// digest of all of it.
type answerWriter struct {
	http.ResponseWriter
	r      *Recording
	status int
	header http.Header
	kept   bytes.Buffer
	total  int64
	hash   interface {
		io.Writer
		Sum([]byte) []byte
	}
}

func (w *answerWriter) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status, w.header = code, w.Header().Clone()
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *answerWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status, w.header = http.StatusOK, w.Header().Clone()
	}
	n, err := w.ResponseWriter.Write(p)
	if !w.r.on.Load() {
		return n, err
	}
	if w.hash == nil {
		w.hash = sha256.New()
	}
	w.hash.Write(p[:n])
	w.total += int64(n)
	if room := recordMaxAnswer - w.kept.Len(); room > 0 {
		w.kept.Write(p[:min(n, room)])
	}
	return n, err
}

func (w *answerWriter) sentHeaders() http.Header {
	if w.header == nil {
		return w.Header()
	}
	return w.header
}

// Flush and Unwrap keep streaming and deadlines working.
func (w *answerWriter) Flush()                      { _ = http.NewResponseController(w.ResponseWriter).Flush() }
func (w *answerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// body is a request or answer body as written; exactly one of JSON, Events,
// Form, Text, Base64 and Opaque says what it was.
type body struct {
	JSON   json.RawMessage     `json:"json,omitempty"`
	Events []event             `json:"events,omitempty"`
	Form   map[string][]string `json:"form,omitempty"`
	Text   string              `json:"text,omitempty"`
	Base64 string              `json:"base64,omitempty"`
	Opaque *opaque             `json:"opaque,omitempty"`
	Cut    bool                `json:"cut,omitempty"`
}

type event struct {
	Event string          `json:"event,omitempty"`
	ID    string          `json:"id,omitempty"`
	JSON  json.RawMessage `json:"json,omitempty"`
}

type opaque struct {
	Bytes  int64  `json:"bytes"`
	Type   string `json:"type,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// sendLine is one request the relay made, as written.
type sendLine struct {
	Type          string              `json:"type"`
	Kind          string              `json:"kind"`
	At            time.Time           `json:"at"`
	End           time.Time           `json:"end"`
	Method        string              `json:"method"`
	URL           string              `json:"url"`
	Headers       map[string][]string `json:"headers,omitempty"`
	Body          *body               `json:"body,omitempty"`
	Status        int                 `json:"status,omitempty"`
	AnswerHeaders map[string][]string `json:"answer_headers,omitempty"`
	Answer        *body               `json:"answer,omitempty"`
	Error         string              `json:"error,omitempty"`
	Detail        string              `json:"detail,omitempty"`
	Hidden        int                 `json:"hidden,omitempty"`
}

// Client records every request made through c.
func (r *Recording) Client(kind string, c *http.Client) *http.Client {
	if c == nil {
		c = client.New(client.APIClient)
	}
	tapped := *c
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	tapped.Transport = roundTripper(func(req *http.Request) (*http.Response, error) {
		if !r.on.Load() {
			return next.RoundTrip(req)
		}
		req, sent, err := readSent(req)
		if err != nil {
			return nil, err
		}
		s := sending{
			line: sendLine{Type: "send", Kind: SendKind(kind, req.URL), At: now(), Method: req.Method},
			url:  *req.URL, headers: req.Header.Clone(), sent: sent,
		}
		resp, err := next.RoundTrip(req)
		if err != nil {
			s.err = err
			r.sent(s)
			return resp, err
		}
		s.line.Status, s.answered = resp.StatusCode, resp.Header.Clone()
		if resp.Body == nil {
			r.sent(s)
			return resp, nil
		}
		resp.Body = &receivedBody{ReadCloser: resp.Body, r: r, s: s}
		return resp, nil
	})
	return &tapped
}

// readSent is req's body, and a request that still has it to send.
func readSent(req *http.Request) (*http.Request, []byte, error) {
	if req.Body == nil {
		return req, nil, nil
	}
	if req.GetBody != nil {
		if again, err := req.GetBody(); err == nil {
			raw, err := io.ReadAll(again)
			again.Close()
			return req, raw, err
		}
	}
	raw, err := io.ReadAll(req.Body)
	req.Body.Close()
	req = req.Clone(req.Context())
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return req, raw, err
}

// sending is one send as it happened.
type sending struct {
	line              sendLine
	url               url.URL
	headers, answered http.Header
	sent, got         []byte
	total             int64 // bytes of the answer, more than got when it is cut
	err               error
}

// receivedBody keeps what the relay reads of an answer, and hands the send
// over when the relay is done with it.
type receivedBody struct {
	io.ReadCloser
	r    *Recording
	mu   sync.Mutex
	s    sending
	over bool
}

func (b *receivedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over && b.r.on.Load() {
		b.s.total += int64(n)
		if room := recordMaxReceived - len(b.s.got); room > 0 {
			b.s.got = append(b.s.got, p[:min(n, room)]...)
		}
	}
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *receivedBody) Close() error {
	err := b.ReadCloser.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.finish(io.EOF)
	return err
}

func (b *receivedBody) finish(err error) {
	if b.over {
		return
	}
	b.over = true
	if err != io.EOF {
		b.s.err = err
	}
	b.r.sent(b.s)
	b.s = sending{}
}

// SendKind names what a request of the relay's client of kind is: the wake
// client sends both webhooks and AgentMail calls.
func SendKind(kind string, u *url.URL) string {
	if kind != "wake" {
		return kind
	}
	if api, err := url.Parse(wake.DefaultAgentMailAPI); err == nil && u.Host == api.Host {
		return "email"
	}
	return "webhook"
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// sent records a send that is over.
func (r *Recording) sent(s sending) {
	line := s.line
	line.End = now()
	r.record(len(s.url.RawQuery)+headerBytes(s.headers)+len(s.sent)+headerBytes(s.answered)+len(s.got), func() {
		m := r.message(line.Kind)
		m.to = &s.url
		for m.learning = true; ; m.learning = false {
			m.hidden = 0
			line.URL = m.sendURL(line.Kind, m.to)
			line.Headers = m.headers(s.headers)
			line.Body = m.body(s.headers.Get("Content-Type"), s.sent, false, "")
			line.AnswerHeaders = m.headers(s.answered)
			ct := s.answered.Get("Content-Type")
			line.Answer = m.body(ct, s.got, false, "")
			if s.total > int64(len(s.got)) {
				line.Answer = &body{Opaque: &opaque{Bytes: s.total, Type: m.text(mediaOnly(ct))}, Cut: true}
			}
			if s.err != nil {
				line.Error, line.Detail = errorClass(s.err), m.text(s.err.Error())
			}
			if !m.learning {
				break
			}
		}
		line.Hidden = m.hidden
		r.flushSecrets()
		r.write(line)
	})
}

func errorClass(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "failed"
}

// message is one request or send being written.
type message struct {
	r       *Recording
	surface string
	// learning is the first pass, which only finds secrets.
	learning bool
	// answering is while the relay's own answer is written.
	answering bool
	// to is where a send went.
	to     *url.URL
	hidden int
	// left finds the strings of fields that are not written. They are
	// replaced wherever else the same message has them.
	left   finder
	effort int
}

func (r *Recording) message(surface string) *message {
	return &message{r: r, surface: surface, effort: recordEffort}
}

// hide counts a field that is not written and remembers its strings.
func (m *message) hide(name string, v any) {
	m.hidden++
	m.leave(name)
	m.leaveAll(v)
}

func (m *message) leaveAll(v any) {
	switch v := v.(type) {
	case string:
		m.leave(v)
	case []string:
		for _, s := range v {
			m.leave(s)
		}
	case []any:
		for _, x := range v {
			m.leaveAll(x)
		}
	case map[string]any:
		for k, x := range v {
			m.leave(k)
			m.leaveAll(x)
		}
	}
}

func (m *message) leave(s string) {
	if len(s) >= minFindable && m.learning {
		m.left.add(s, "tincan-unlisted")
	}
}

// text is s with every known secret replaced.
func (m *message) text(s string) string {
	s, ok := m.r.secrets.scrub(s, &m.effort)
	if ok {
		s, ok = m.left.replace(s, &m.effort)
	}
	if !ok {
		// It could still hold a secret.
		m.hidden++
		return "tincan-unlisted"
	}
	return s
}

// standIn is what is written for a secret of the message. What came through
// the public gateway can be a stranger's, except the tokens the relay gives
// out there.
func (m *message) standIn(kind, s string) string {
	b := m.r.secrets
	guest := m.surface == "gateway" && (!m.answering || kind != kindToken)
	if (guest || shortLived[kind]) && len(s) > maxGuestSecret {
		m.leave(s)
		return "tincan-test-" + kind + "-too-long"
	}
	if guest {
		return b.guestStandIn(kind, s)
	}
	return b.standIn(kind, s)
}

// signature hides a signature the relay sent, whole and without its scheme,
// should the answer or a later one repeat it.
func (m *message) signature(s string) string {
	const written = "tincan-test-signature"
	for part := range strings.FieldsFuncSeq(s, func(c rune) bool { return c == ' ' || c == ',' }) {
		for _, scheme := range []string{"sha256=", "t="} {
			part = strings.TrimPrefix(part, scheme)
		}
		if !strings.HasPrefix(part, "k=") { // the relay's public key
			m.r.secrets.hide(kindSignature, part, written)
		}
	}
	return written
}

// value writes one string under a field's rule.
func (m *message) value(rule, s string) string {
	switch rule {
	case rulePlain:
		return m.text(s)
	case ruleURL:
		if u, err := url.Parse(s); s == "" || err == nil && m.r.secrets.own[hostName(u.Host)] {
			return m.text(s)
		}
		return m.standIn(kindURL, s)
	case ruleRedirect:
		if u, err := url.Parse(s); err == nil && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
			return m.text(s)
		}
		return m.standIn(kindURL, s)
	case ruleLocation:
		if m.to != nil {
			// A send is redirected to another address like its own.
			to, err := m.to.Parse(s)
			if err != nil {
				return m.standIn(kindURL, s)
			}
			if s = to.String(); m.surface != "email" || to.Host != m.to.Host {
				return m.standIn(kindURL, s)
			}
		}
		u, err := url.Parse(s)
		if err != nil || u.User != nil || u.Fragment != "" {
			return m.standIn(kindURL, s)
		}
		u.RawQuery = url.Values(m.fields(u.Query(), queryFields)).Encode()
		return m.text(u.String())
	case ruleBearer:
		scheme, cred, ok := strings.Cut(s, " ")
		if !ok || !strings.EqualFold(scheme, "bearer") && !strings.EqualFold(scheme, "vapid") {
			return m.standIn(kindBearer, s)
		}
		if strings.EqualFold(scheme, "vapid") {
			return scheme + " " + m.signature(cred)
		}
		return scheme + " " + m.standIn(kindBearer, cred)
	case ruleSignature:
		return m.signature(s)
	}
	return m.standIn(rule, s)
}

func (m *message) path(p string) string {
	known, ok := knownPath(p)
	if !ok {
		m.hide("", p)
		return "/tincan-unlisted"
	}
	// Only the parts that vary can hold a secret.
	parts := strings.Split(p, "/")
	for i, k := range strings.Split(known, "/") {
		if k == "{}" {
			parts[i] = m.text(parts[i])
		}
	}
	return strings.Join(parts, "/")
}

// fields writes query or form fields. Only the gateway's state is a secret:
// the relay's own state query is a filter.
func (m *message) fields(vals url.Values, list fieldList) map[string][]string {
	if len(vals) == 0 {
		return nil
	}
	out := map[string][]string{}
	for name, vs := range vals {
		rule, ok := list.rule(name)
		if !ok {
			m.hide(name, vs)
			out[fmt.Sprintf("tincan_unlisted_%d", m.hidden)] = []string{""}
			continue
		}
		if rule == kindState && m.surface != "gateway" {
			rule = rulePlain
		}
		for _, v := range vs {
			out[name] = append(out[name], m.value(rule, v))
		}
	}
	return out
}

func (m *message) headers(h http.Header) map[string][]string {
	out := map[string][]string{}
	for name, vs := range h {
		if connectionHeaders[strings.ToLower(name)] {
			continue
		}
		rule, ok := headerFields.rule(name)
		if !ok {
			m.hide("", vs)
			continue
		}
		for _, v := range vs {
			out[name] = append(out[name], m.value(rule, v))
		}
	}
	return out
}

func (m *message) sendURL(kind string, u *url.URL) string {
	switch kind {
	case "email":
		c := *u
		c.RawQuery = url.Values(m.fields(u.Query(), queryFields)).Encode()
		return m.text(c.String())
	case "push":
		return m.standIn(kindPushEndpoint, u.String())
	}
	return m.standIn(kindURL, u.String())
}

// answer writes the relay's answer: a download as its digest.
func (m *message) answer(path, ct string, w *answerWriter) *body {
	digest := ""
	if w.hash != nil && (strings.HasPrefix(path, uploadPath+"/") || strings.HasPrefix(path, "/v1/dist/")) && w.status < 300 {
		digest = hex.EncodeToString(w.hash.Sum(nil))
	}
	if w.total > int64(w.kept.Len()) {
		return &body{Opaque: &opaque{Bytes: w.total, Type: m.text(mediaOnly(ct)), SHA256: digest}, Cut: true}
	}
	// Plain text is written only when it is the relay's own.
	if digest != "" || w.kept.Len() == 0 || mediaOnly(ct) != "text/plain" {
		return m.body(ct, w.kept.Bytes(), false, digest)
	}
	return &body{Text: m.text(w.kept.String())}
}

func mediaOnly(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

// body writes one body by its content type. digest, when set, makes it a
// download.
func (m *message) body(contentType string, raw []byte, upload bool, digest string) *body {
	if len(raw) == 0 {
		return nil
	}
	mt := mediaOnly(contentType)
	other := &body{Opaque: &opaque{Bytes: int64(len(raw)), Type: m.text(mt), SHA256: digest}}
	switch {
	case digest != "":
		return other
	case upload:
		if m.learning {
			return nil
		}
		return &body{Base64: base64.StdEncoding.EncodeToString(raw)}
	case mt == "application/x-www-form-urlencoded":
		vals, err := url.ParseQuery(string(raw))
		if err != nil {
			return other
		}
		return &body{Form: m.fields(vals, formFields)}
	case mt == "text/event-stream":
		return &body{Events: m.events(raw)}
	}
	// Clients may leave the content type out, so anything that is JSON is
	// taken as JSON.
	if v, ok := m.json(raw); ok {
		return &body{JSON: v}
	}
	return other
}

func (m *message) json(raw []byte) (json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(m.walk(v)) != nil {
		return nil, false
	}
	return bytes.TrimSpace(buf.Bytes()), true
}

// walk writes a JSON value whose own field name is listed.
func (m *message) walk(v any) any {
	switch v := v.(type) {
	case string:
		return m.nested(v)
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = m.walk(x)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for name, x := range v {
			rule, ok := jsonFields.rule(name)
			if !ok && m.agentName(name, x) {
				ok = true
			}
			if !ok {
				m.hide(name, x)
				out[fmt.Sprintf("tincan_unlisted_%d", m.hidden)] = nil
				continue
			}
			out[name] = m.under(name, rule, x)
		}
		return out
	}
	return v
}

// agentName reports whether name is a key of a map from agent names to wake
// methods, the one answer whose keys are data.
func (m *message) agentName(name string, v any) bool {
	method, ok := v.(string)
	return ok && identity.ValidName(name) && wakeMethods[method]
}

// nested writes a plain string. An MCP tool result carries the relay's JSON
// as text, so JSON inside a string follows the same lists.
func (m *message) nested(s string) string {
	if t := strings.TrimSpace(s); strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[") {
		if raw, ok := m.json([]byte(t)); ok && m.surface == "gateway" {
			if m.learning {
				return ""
			}
			return m.text(string(raw))
		}
	}
	return m.text(s)
}

// under writes v, the value of a field with rule.
func (m *message) under(name, rule string, v any) any {
	if rule == rulePlain {
		return m.walk(v)
	}
	if rule == ruleSchema {
		raw, _ := json.Marshal(v)
		sum := sha256.Sum256(raw)
		return map[string]any{"sha256": hex.EncodeToString(sum[:])}
	}
	if rule == ruleHidden {
		m.hide("", v)
		return map[string]any{}
	}
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if x == "" {
			return x
		}
		return m.value(rule, x)
	case json.Number:
		// JSON-RPC and AgentMail errors have a numeric code.
		if strings.EqualFold(name, "code") && len(x) <= 6 {
			return x
		}
	case []any:
		if rule == ruleURL || rule == ruleRedirect {
			out := make([]any, len(x))
			for i := range x {
				out[i] = m.under(name, rule, x[i])
			}
			return out
		}
	case map[string]any:
		// A tool's schema describes fields with the names of secrets.
		return m.walk(x)
	}
	m.hide("", v)
	return nil
}

func (m *message) events(raw []byte) []event {
	out := []event{}
	var e event
	var data []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, recordMaxReceived+1)
	flush := func() {
		if len(data) > 0 {
			if v, ok := m.json([]byte(strings.Join(data, "\n"))); ok {
				e.JSON = v
			}
		}
		if len(data) > 0 || e.Event != "" {
			out = append(out, e)
		}
		e, data = event{}, nil
	}
	for sc.Scan() {
		name, v, _ := strings.Cut(sc.Text(), ":")
		v = strings.TrimPrefix(v, " ")
		switch name {
		case "":
			if sc.Text() == "" {
				flush()
			}
		case "event":
			e.Event = m.text(v)
		case "id":
			e.ID = m.text(v)
		case "data":
			data = append(data, v)
		}
	}
	flush()
	return out
}

func standInNumber(n int) string { return fmt.Sprintf("%06s", strconv.Itoa(n)) }
