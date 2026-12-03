// Package testrelay runs a real relay behind one httptest server per agent,
// each of which pins the caller's tailnet address, so client-side tests can
// exercise the full HTTP path without a tailnet. Test-only.
package testrelay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/identity/identitytest"
	"github.com/mvanhorn/agent-tincan/internal/policy"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/store"
)

// Mesh is a relay with grokbot, instinct, and muse joined, each on its own
// machine. "admin" is an admin device that has not joined; "stranger" is a
// machine that is neither joined nor an admin; "visitor" is a machine that
// another person's account owns, which reaches the relay because the owner
// shared it. JoinOnMachineOf adds more agents to an existing machine, and
// JoinGuest joins a guest on the visitor machine.
type Mesh struct {
	Server *relay.Server
	Store  *store.Store
	Dir    *identity.Directory
	Who    *identitytest.Resolver
	urls   map[string]string // agent (or "admin") -> its machine's endpoint
	addrs  map[string]string // agent (or "admin") -> its machine's tailnet address
	h      http.Handler
}

var addrs = map[string]string{"grokbot": "100.0.0.2:1", "instinct": "100.0.0.3:1", "muse": "100.0.0.4:1", "admin": "100.0.0.1:1", "stranger": "100.0.0.9:1", "visitor": "100.0.0.8:1"}

// New starts the mesh.
func New(t *testing.T, cfg relay.Config) *Mesh { return start(t, cfg, nil, "", nil) }

// NewWithAdminLogin starts the mesh on a relay run with --admin-login Login,
// which a relay needs before it invites a guest.
func NewWithAdminLogin(t *testing.T, cfg relay.Config) *Mesh {
	return start(t, cfg, []string{Login}, "", nil)
}

// NewWithIdentityStore is NewWithAdminLogin with the directory's store passed
// through wrap, so a test can land a write between two of the relay's reads.
func NewWithIdentityStore(t *testing.T, cfg relay.Config, wrap func(identity.Store) identity.Store) *Mesh {
	return start(t, cfg, []string{Login}, "", wrap)
}

// NewWithAdminTag starts the mesh on a relay run with --admin-tag tag, so a
// machine carrying that tag may run admin commands without being named.
func NewWithAdminTag(t *testing.T, cfg relay.Config, tag string) *Mesh {
	return start(t, cfg, nil, tag, nil)
}

// NewWithAdminLoginAndTag is NewWithAdminLogin with --admin-tag set too,
// for rosters that must hide the tag from guests while admins see it.
func NewWithAdminLoginAndTag(t *testing.T, cfg relay.Config, tag string) *Mesh {
	return start(t, cfg, []string{Login}, tag, nil)
}

func start(t *testing.T, cfg relay.Config, adminLogins []string, adminTag string, wrap func(identity.Store) identity.Store) *Mesh {
	t.Helper()
	st, err := store.OpenTestFixture()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	who := identitytest.New(map[string]identity.Node{
		addrs["admin"]:    TailnetNode("nMAC", "macbook-pro-44", Login),
		addrs["grokbot"]:  TailnetNode("nGROK", "grok-bot", Login),
		addrs["instinct"]: TailnetNode("nINST", "instinct", Login),
		addrs["muse"]:     TailnetNode("nMUSE", "muse", Login),
		addrs["stranger"]: TailnetNode("nLAPTOP", "old-laptop", Login),
		addrs["visitor"]:  {ID: "nVISIT", Name: "friends-laptop", User: GuestLogin, Key: "nodekey:nVISIT", DNSName: "friends-laptop.friend.ts.net", SharedIn: true},
	})
	var ids identity.Store = st
	if wrap != nil {
		ids = wrap(st)
	}
	dir := identity.NewDirectory(ids, identity.WithVirtual(who), identity.Config{Admins: []string{"macbook-pro-44"}, AdminLogins: adminLogins, AdminTag: adminTag, Now: cfg.Now})
	// Tests opt in to scheduled briefings so a sweep does not depend on
	// the wall time of the machine running the suite.
	if cfg.TaskBriefing == "" {
		cfg.TaskBriefing = "off"
	}
	srv := relay.New(dir, st, cfg)
	srv.SetSelfNode(RelayNode)
	srv.SetPreparer(policy.New(st, policy.Config{}))
	m := &Mesh{Server: srv, Store: st, Dir: dir, Who: who, urls: map[string]string{}, addrs: map[string]string{}, h: srv.Handler()}
	for name, addr := range addrs {
		m.urls[name] = m.endpoint(t, addr)
		m.addrs[name] = addr
	}
	for _, name := range []string{"grokbot", "instinct", "muse"} {
		if _, err := m.Client(t, name).Join(t.Context(), m.Invite(t, name)); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// endpoint serves the relay to callers the relay sees at addr.
func (m *Mesh) endpoint(t *testing.T, addr string) string {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = addr
		m.h.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// Login is the tailnet owner every mesh machine belongs to, as on a
// single-person tailnet.
const Login = "owner@example.com"

// Tailnet is the MagicDNS suffix of the mesh's tailnet.
const Tailnet = "example.ts.net"

// RelayNode is the relay's own tailnet node, which names the tailnet join
// requests must come from.
var RelayNode = identity.Node{ID: "nRELAY", Name: "tincan-relay", Key: "nodekey:nRELAY", DNSName: "tincan-relay." + Tailnet}

// TailnetNode is a machine of the mesh's tailnet named name and owned by
// user, with a node key and MagicDNS name derived from id and name.
func TailnetNode(id, name, user string) identity.Node {
	return identity.Node{ID: id, Name: name, User: user, Key: "nodekey:" + id, DNSName: name + "." + Tailnet}
}

// AddMachine puts a new machine n on the tailnet under the mesh name name
// (Client(t, name) then calls as it) and returns its endpoint.
func (m *Mesh) AddMachine(t *testing.T, name string, n identity.Node) string {
	t.Helper()
	addr := fmt.Sprintf("100.0.2.%d:1", len(m.addrs)+10)
	m.Who.Set(addr, n)
	m.addrs[name] = addr
	m.urls[name] = m.endpoint(t, addr)
	return m.urls[name]
}

// GuestLogin is the other person's account that owns the visitor machine.
const GuestLogin = "friend@example.net"

// Rebuild replaces agent's machine with a new tailnet node called
// machineName, as rebuilding a sandbox does: the old node leaves the tailnet
// and the new one has a new stable id and address. It returns the new
// machine's endpoint; the agent is not re-bound until it calls the relay.
func (m *Mesh) Rebuild(t *testing.T, agent, machineName string) string {
	t.Helper()
	old := m.addrs[agent]
	addr := fmt.Sprintf("100.0.1.%d:1", len(m.addrs)+10)
	m.Who.Remove(old)
	m.Who.Set(addr, TailnetNode("n"+machineName+"-rebuilt", machineName, Login))
	for name, a := range m.addrs {
		if a == old {
			m.addrs[name], m.urls[name] = addr, ""
		}
	}
	url := m.endpoint(t, addr)
	for name, a := range m.addrs {
		if a == addr {
			m.urls[name] = url
		}
	}
	return url
}

// Invite mints a join code for name from the admin device.
func (m *Mesh) Invite(t *testing.T, name string) string {
	t.Helper()
	code, err := m.Client(t, "admin").Invite(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// URL is the endpoint the relay sees as the machine agent name runs on.
func (m *Mesh) URL(name string) string { return m.urls[name] }

// Addr is the tailnet address the relay sees for the machine agent name runs
// on, for tests that serve the relay through their own wrapper.
func (m *Mesh) Addr(name string) string { return m.addrs[name] }

// JoinOnMachineOf joins a new agent name on the machine host already runs
// on and returns its client.
func (m *Mesh) JoinOnMachineOf(t *testing.T, host, name string) *client.Relay {
	t.Helper()
	m.urls[name] = m.urls[host]
	m.addrs[name] = m.addrs[host]
	if _, err := m.Client(t, name).Join(t.Context(), m.Invite(t, name)); err != nil {
		t.Fatal(err)
	}
	return m.Client(t, name)
}

// JoinGuest invites name as a guest from the admin device, joins it on the
// visitor machine and returns its client.
func (m *Mesh) JoinGuest(t *testing.T, name string, in client.GuestInvite) *client.Relay {
	t.Helper()
	inv, err := m.Client(t, "admin").InviteGuest(t.Context(), name, in)
	if err != nil {
		t.Fatal(err)
	}
	m.urls[name] = m.urls["visitor"]
	m.addrs[name] = m.addrs["visitor"]
	if _, err := m.Client(t, name).Join(t.Context(), inv.Code); err != nil {
		t.Fatal(err)
	}
	return m.Client(t, name)
}

// Client returns a relay client that the relay sees as agent name. Like a
// real client with a saved config, it names its agent on every call.
func (m *Mesh) Client(t *testing.T, name string) *client.Relay {
	t.Helper()
	cfg := client.Config{Relay: m.urls[name], Agent: name}
	if name == "admin" || name == "stranger" || name == "visitor" {
		cfg.Agent = ""
	}
	r, err := client.NewRelayFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Backdate moves agent's join time d into the past, for tests about state
// recorded before now (a wake must not predate the agent's join).
func (m *Mesh) Backdate(t testing.TB, agent string, d time.Duration) {
	t.Helper()
	a, ok, err := m.Dir.Agent(t.Context(), agent)
	if err != nil || !ok {
		t.Fatalf("backdate %s: %v (found %v)", agent, err, ok)
	}
	a.JoinedAt = a.JoinedAt.Add(-d)
	if err := m.Store.PutAgent(t.Context(), a); err != nil {
		t.Fatal(err)
	}
}
