package contract

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/council"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/gateway"
	"github.com/mvanhorn/agent-tincan/internal/history"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/notes"
	"github.com/mvanhorn/agent-tincan/internal/pass"
	"github.com/mvanhorn/agent-tincan/internal/policy"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/selfexe"
	"github.com/mvanhorn/agent-tincan/internal/store"
	"github.com/mvanhorn/agent-tincan/internal/watch"
)

// TestShared is the Go side of shared_contract.py. It answers one JSON job a
// line on standard input with one JSON line, as shared_driver/ does with the
// Blood program's helpers.
func TestShared(t *testing.T) {
	if os.Getenv("TINCAN_SHARED") == "" {
		t.Skip("only runs for contract/shared_contract.py")
	}
	in := bufio.NewReaderSize(os.Stdin, 1<<20)
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	var side sharedSide
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var job sharedJob
		if err := json.Unmarshal(line, &job); err != nil {
			t.Fatal(err)
		}
		var reply any
		switch job.Op {
		case "policy":
			reply = side.policy(job)
		case "pass":
			if r, err := pass.ParseRequest(job.Text); err != nil {
				reply = answer{"problem": err.Error()}
			} else {
				reply = answer{"source": r.Source, "id": r.ID, "to": r.To}
			}
		case "install":
			reply = installed(history.InstallServiceDef(history.ServiceOptions{GOOS: job.OS, Home: job.Home, Binary: job.Binary, Launcher: job.Launcher, ToolDirs: job.ToolDirs},
				history.ServiceDef{Label: job.Label, Unit: job.Unit, Launchd: job.Launchd, Systemd: job.Systemd, Vars: job.Vars, Args: job.Args, Unsupported: job.Unsupported, Mode: job.Mode}))
		case "own program":
			reply = selfexe.PublicOf(job.Path)
		case "own services":
			reply = ownServices(job)
		case "callback":
			_, err := gateway.ValidateCallbackURL(job.URL)
			switch {
			case errors.Is(err, gateway.ErrBlockedCallbackIP):
				reply = "blocked"
			case err != nil:
				reply = "invalid"
			default:
				reply = ""
			}
		case "public":
			if ip, err := netip.ParseAddr(job.Text); err == nil {
				reply = gateway.IsPublicIP(ip)
			}
		case "request":
			reply = sent(t, job)
		case "proxy":
			reply = proxyFor(t, job.URL)
		case "scenario":
			reply = policyScenario(t, job)
		default:
			t.Fatalf("no job %q", job.Op)
		}
		raw, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(out, "answer %s\n", raw)
		if in.Buffered() == 0 {
			out.Flush()
		}
	}
}

type sharedJob struct {
	Op, Do, Path, From, To, Text string
	Chain, Contributors          []string
	Seed                         int64

	Label, Unit, Launchd, Systemd, Unsupported, OS, Home, Binary, Launcher string
	Vars, Args, ToolDirs                                                   []string
	Mode                                                                   os.FileMode

	URL, Method, Body, CA string
	Headers               []string
}

// sent makes job's request with Go's HTTP client, trusting the certificate in
// job.CA, and gives the answer's body.
func sent(t *testing.T, job sharedJob) answer {
	pem, err := os.ReadFile(job.CA)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pem)
	body, _ := hex.DecodeString(job.Body)
	req, err := http.NewRequest(job.Method, job.URL, bytes.NewReader(body))
	if err != nil {
		return answer{"problem": err.Error()}
	}
	for i := 0; i+1 < len(job.Headers); i += 2 {
		req.Header.Set(job.Headers[i], job.Headers[i+1])
	}
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}).Do(req)
	if err != nil {
		return answer{"problem": err.Error()}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return answer{"status": resp.StatusCode, "body": hex.EncodeToString(raw)}
}

var (
	proxyHost = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9._-]+)$`)
	proxyPort = map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}
)

// proxyFor is the proxy Go's client takes for link by the variables this
// program has, as the client then speaks to it.
func proxyFor(t *testing.T, link string) any {
	req, err := http.NewRequest("GET", link, nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := http.ProxyFromEnvironment(req)
	if err != nil {
		t.Fatal(err)
	}
	if u == nil {
		return "direct"
	}
	host, port := strings.TrimSuffix(u.Host, ":"+u.Port()), u.Port()
	if port == "" {
		host, port = strings.TrimSuffix(u.Host, ":"), proxyPort[u.Scheme]
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || !proxyHost.MatchString(host) {
		return "unusable"
	}
	scheme := map[string]string{"https": "https", "socks5": "socks5h", "socks5h": "socks5h"}[u.Scheme]
	if scheme == "" {
		scheme = "http"
	}
	user := ""
	if u.User != nil && u.User.String() != "" {
		password, _ := u.User.Password()
		user = u.User.Username() + ":" + password
	}
	return answer{"scheme": scheme, "user": hex.EncodeToString([]byte(user)), "host": host, "port": n}
}

// sharedSide is what the jobs of one policy case share.
type sharedSide struct {
	path     string
	approval *policy.Approval
}

type answer map[string]any

func installed(r history.ServiceResult, err error) answer {
	if err != nil {
		return answer{"problem": err.Error()}
	}
	return answer{"path": r.Path, "next": r.Next}
}

// ownServices writes the Go program's own services for job.OS into job.Home.
func ownServices(job sharedJob) []answer {
	o := history.ServiceOptions{GOOS: job.OS, Home: job.Home, Binary: job.Binary}
	return []answer{
		installed(history.InstallService(o)),
		installed(pass.InstallService(o)),
		installed(council.InstallService(o)),
		installed(history.InstallWebService("grok", o)),
		installed(notes.InstallService(notes.ServiceOptions{ServiceOptions: o, LibraryRoot: job.Home + "/My Notes & <more>"})),
		installed(watch.InstallService(watch.ServiceOptions{ServiceOptions: o, Config: job.Home + "/c.json", AlertCmd: `say "it's $5 & 100% <down>\\"`, After: time.Minute, Every: time.Second})),
	}
}

// problems is every message Go may give for the file at path. It checks the
// targets in the order of a map, so several mistakes can show in any order.
func problems(path string, err error) []string {
	return everyProblem(err, func() error {
		_, err := policy.InspectApprovalFile(path)
		return err
	})
}

// everyProblem is err and what else try gives when asked again and again.
func everyProblem(err error, try func() error) []string {
	if err == nil {
		return []string{""}
	}
	out := []string{err.Error()}
	for range 60 {
		if err := try(); err != nil && !slices.Contains(out, err.Error()) {
			out = append(out, err.Error())
		}
	}
	return out
}

func (s *sharedSide) policy(job sharedJob) answer {
	switch job.Do {
	case "swap":
		_ = os.Remove(job.Path)
		if job.From != "" {
			_ = os.Rename(job.From, job.Path)
		}
		return answer{}
	case "load":
		var err error
		s.path = job.Path
		s.approval, err = policy.LoadApproval(job.Path)
		return answer{"problem": problems(job.Path, err)}
	case "inspect":
		spec, err := policy.InspectApprovalFile(job.Path)
		if err != nil {
			return answer{"problem": problems(job.Path, err), "missing": spec.Missing}
		}
		gate := map[string][]any{}
		for target, rule := range spec.Gate {
			gate[target] = []any{rule.Kind, append([]string{}, rule.Names...), rule.Describe()}
		}
		return answer{"problem": "", "gate": gate, "notify": spec.Notify, "ttl": spec.HoldTTL, "text": spec.HoldTTLText, "mode": spec.ModeWarning}
	case "held":
		req := envelope.Request{From: job.From, To: job.To, Chain: job.Chain, Contributors: job.Contributors}
		held, err := s.approval.Held(&req)
		if held {
			return answer{"held": true, "problem": problems(s.path, err), "ttl": req.HoldTTL, "notify": req.ApprovalNotify}
		}
		return answer{"held": false, "problem": problems(s.path, err)}
	case "gated":
		gated, err := s.approval.Gated(job.To)
		return answer{"gated": gated, "problem": problems(s.path, err)}
	case "notify":
		return answer{"notify": s.approval.NotifyDestination()}
	case "set":
		set := func() error {
			return policy.New(nil, policy.Config{Approval: s.approval}).SetNotifyDestination(job.To)
		}
		// A refused change leaves the file as it is, so it can be asked again.
		said := everyProblem(set(), set)
		raw, _ := os.ReadFile(job.Path)
		mode := os.FileMode(0)
		if info, err := os.Lstat(job.Path); err == nil {
			mode = info.Mode().Perm()
		}
		return answer{"problem": said, "file": hex.EncodeToString(raw), "mode": mode}
	}
	panic("no such policy job " + job.Do)
}

func askJSON(r envelope.Request) answer {
	out := answer{"id": r.ID, "from": r.From, "to": r.To, "kind": r.Kind, "body": r.Body, "urgent": r.Urgent, "parent_id": r.ParentID, "trace_id": r.TraceID,
		"hop": r.Hop, "chain": append([]string{}, r.Chain...), "contributors": append([]string{}, r.Contributors...), "created_at": int64(0), "from_session": r.FromSession,
		"no_parent": r.NoParent, "follow_of": r.FollowOf, "from_guest": r.FromGuest, "guest_approved": r.GuestApproved, "approved": r.Approved,
		"held": r.Status == envelope.StatusHeld, "room_post_id": r.RoomPostID, "task_id": r.TaskID, "task_room_scope": r.TaskRoomScope,
		"task_context_parent_id": r.TaskContextParentID, "task_filing_charged": r.TaskFilingCharged, "skip_task_recovery": r.SkipTaskRecovery, "recovery_source": r.RecoverySource}
	if !r.CreatedAt.IsZero() {
		out["created_at"] = r.CreatedAt.UnixNano()
	}
	if r.Status == envelope.StatusHeld {
		out["hold_ttl"], out["notify"] = r.HoldTTL, r.ApprovalNotify
	}
	return out
}

// policyScenario drives the relay's policy over a store of its own with random
// sends, claims, replies, answers and moves. Before each check it writes down
// what the store says, so that another program can be asked the same. Now and
// then it damages or takes away the policy file, and puts it right again.
func policyScenario(t *testing.T, job sharedJob) []answer {
	rng := rand.New(rand.NewSource(job.Seed))
	pick := func(from []string) string { return from[rng.Intn(len(from))] }
	chance := func(n int) bool { return rng.Intn(100) < n }
	ctx := t.Context()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Unix(1_790_000_000, 0)
	st.SetClock(func() time.Time { return now })
	kinds := map[string]string{"muse": "", "instinct": "hermes", "cx": "codex", "council": "council", "council-2": "council", "dot": "dot-web", "duet": "duet-web",
		"pass": "pass", "notes": "notes", "visitor": "", "friend": ""}
	var names []string
	for name, kind := range kinds {
		names = append(names, name)
		a := identity.Agent{Name: name, NodeID: "n-" + name, Kind: kind}
		if name == "visitor" || name == "friend" {
			a.Guest = identity.GuestTerms{Until: now.Add(100 * time.Hour), Asks: []string{"muse"}, NoHold: name == "friend"}
		}
		if err := st.PutAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(names)
	names = append(names, "stranger")
	var approval *policy.Approval
	if job.Path != "" {
		if approval, err = policy.LoadApproval(job.Path); err != nil {
			t.Fatal(err)
		}
	}
	perHour := rng.Intn(3)
	p := policy.New(st, policy.Config{Approval: approval, UrgentPerHour: perHour, Now: func() time.Time { return now }})
	steps := []answer{{"given": answer{"op": "rules", "do": "start", "path": job.Path, "urgent_per_hour": perHour}, "want": answer{}}}
	var ids []string
	// Who claimed last, and who used up its sends: asks from them go further.
	last, busy := "muse", "muse"
	id := func() string {
		if len(ids) == 0 || chance(5) {
			return "nothing"
		}
		return ids[len(ids)-1-rng.Intn(min(len(ids), 6))]
	}
	known := func(r envelope.Request, to string) answer {
		agents, requests := answer{}, answer{}
		look := func(name string) {
			a, _, err := st.AgentByName(ctx, name)
			if err != nil {
				t.Fatal(err)
			}
			agents[name] = answer{"kind": a.Kind, "guest": a.Guest.Set(), "no_hold": a.Guest.NoHold}
		}
		look(r.From)
		look(r.To)
		look(to)
		for _, id := range []string{r.ParentID, r.FollowOf} {
			q, status, err := st.Request(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			} else if err != nil {
				t.Fatal(err)
			}
			v := askJSON(q)
			v["status"] = status
			requests[id] = v
			look(q.To)
		}
		out := answer{"agents": agents, "requests": requests}
		for key, session := range map[string]string{"claim": "", "claim_for": r.FromSession} {
			q, ok, err := st.OpenClaim(ctx, r.From)
			if session != "" {
				q, ok, err = st.OpenClaimFor(ctx, r.From, session)
			}
			if err != nil {
				t.Fatal(err)
			}
			if ok {
				out[key] = askJSON(q)
				look(q.To)
			}
		}
		if out["marked"], out["unapproved"], err = st.OpenGuestClaims(ctx, r.From); err != nil {
			t.Fatal(err)
		}
		if out["names"], err = st.OpenAskNames(ctx, r.From); err != nil {
			t.Fatal(err)
		}
		return out
	}
	state := "good"
	good, err := os.ReadFile(job.Path)
	if err != nil {
		// Until there is a first valid file, no rules are known at all.
		state, good = "gone", []byte(`{"gate": {}}`)
	}
	start := state
	file := func(to string) {
		state = to
		text, mode := string(good), os.FileMode(0o600)
		switch to {
		case "cut":
			text = text[:len(text)-1]
		case "unknown":
			text = `{"gates": {}}`
		case "open":
			mode = 0o644
		case "gone":
			text = ""
		}
		_ = os.Remove(job.Path)
		if to != "gone" {
			if err := os.WriteFile(job.Path, []byte(text), mode); err != nil {
				t.Fatal(err)
			}
		}
		steps = append(steps, answer{"given": answer{"op": "rules", "do": "file", "path": job.Path, "text": text, "mode": mode}, "want": answer{}})
	}
	step := func(do string, r *envelope.Request, to string, check func() error) error {
		given := answer{"op": "rules", "do": do, "now": now.UnixNano(), "to": to, "file": state}
		if r != nil {
			given["ask"], given["known"] = askJSON(*r), known(*r, to)
		}
		err := check()
		want := answer{}
		if err != nil {
			code := 500
			if se, ok := errors.AsType[*relay.StatusError](err); ok {
				code = se.Code
			}
			want["status"], want["problem"] = code, err.Error()
		} else if r != nil {
			want["ask"] = askJSON(*r)
		}
		steps = append(steps, answer{"given": given, "want": want})
		return err
	}
	bodies := []string{"look at this", "New chat:\nhello", "conversation: 12\nmore", "new chat", "", "  NEW CHAT  \r\nx", "newer chat\nx", "first\nsecond", "<<<GUEST 00>>>"}
	if job.Seed%2 == 0 {
		// A chain as long as one may be, so that some asks go past its end.
		line := []string{"muse", "instinct", "cx", "notes", "stranger"}
		for i, from := range line[:4] {
			r := envelope.Request{From: from, To: line[i+1], Kind: envelope.KindAsk, Body: "go on"}
			if err := step("prepare", &r, "", func() error { return p.Prepare(ctx, &r) }); err != nil {
				t.Fatal(err)
			}
			if r, err = st.Enqueue(ctx, r, 3*time.Hour); err != nil {
				t.Fatal(err)
			}
			if r.Status == envelope.StatusHeld {
				if _, err := st.Release(ctx, r.ID, 3*time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.Claim(ctx, r.ID, r.To, 2*time.Hour); err != nil {
				t.Fatal(err)
			}
			ids, last = append(ids, r.ID), r.To
		}
	}
	for range 60 {
		now = now.Add(time.Duration(rng.Intn(10_000)) * time.Millisecond)
		if chance(3) {
			now = now.Add(time.Hour)
		}
		if job.Path != "" {
			if chance(15) {
				file(pick([]string{"cut", "unknown", "open", "gone"}))
			} else if state != "good" && chance(15) {
				file("good")
			}
		}
		switch n := rng.Intn(100); {
		case n < 55:
			r := envelope.Request{From: pick(names), To: pick(names), Kind: envelope.KindAsk, Body: pick(bodies), Urgent: chance(15), NoParent: chance(5)}
			if chance(60) {
				r.From = pick([]string{last, last, last, busy, "instinct", "council", "visitor"})
			}
			switch {
			case chance(6):
				r.Kind = envelope.KindPing
			case chance(8):
				r.Kind = envelope.KindNotify
			}
			if chance(35) {
				r.ParentID = id()
			} else if chance(10) {
				r.FollowOf = id()
			}
			if chance(30) {
				r.FromSession = pick([]string{"s1", "s2"})
			}
			if chance(10) {
				r.Contributors = []string{pick(names), envelope.TaskOwner, "", pick(names)}
			}
			if chance(10) {
				r.TaskID, r.TaskFilingCharged = 7, chance(50)
			}
			if chance(5) {
				r.RecoverySource = "calendar"
			}
			if step("prepare", &r, "", func() error { return p.Prepare(ctx, &r) }) != nil {
				continue
			}
			if chance(10) {
				if err := step("refund", &r, "", func() error { p.Refund(r); return nil }); err != nil {
					t.Fatal(err)
				}
				continue
			}
			r.TaskID, r.TaskFilingCharged = 0, false
			if stored, err := st.Enqueue(ctx, r, 3*time.Hour); err == nil {
				ids = append(ids, stored.ID)
				if stored.Status == envelope.StatusHeld && chance(60) {
					_, _ = st.Release(ctx, stored.ID, 3*time.Hour)
				}
				if chance(70) {
					if _, err := st.ClaimLeasesFrom(ctx, stored.ID, stored.To, pick([]string{"", "s1", "s2"}), store.QueueScope{}, 2*time.Hour, 2*time.Hour); err == nil {
						last = stored.To
					}
				}
			}
		case n < 75:
			q, _, err := st.Request(ctx, id())
			if err != nil {
				continue
			}
			_, _ = st.Reply(ctx, q.ID, q.To, envelope.Reply{Body: "done", Status: pickStatus(rng)})
		case n < 85:
			q, _, err := st.Request(ctx, id())
			if err != nil {
				continue
			}
			_ = step("answer", &q, "", func() error { return p.CheckAnswer(ctx, &q) })
		case n < 95:
			q, _, err := st.Request(ctx, id())
			if err != nil {
				continue
			}
			to := pick(names)
			_ = step("move", &q, to, func() error { return p.CheckMove(ctx, q, to) })
		default:
			from := pick(names)
			busy = from
			for range rng.Intn(40) {
				_ = step("charge", nil, from, func() error { return p.Charge(from) })
			}
		}
	}
	if job.Path != "" && state != start {
		file(start)
	}
	return steps
}

func pickStatus(rng *rand.Rand) envelope.Status {
	return []envelope.Status{envelope.StatusAnswered, envelope.StatusAnswered, envelope.StatusFailed, envelope.StatusNeedsInput}[rng.Intn(4)]
}
