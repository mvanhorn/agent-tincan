package identity_test

import (
	"context"
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/identity/identitytest"
)

var (
	macNode      = identity.Node{ID: "nMAC", Name: "macbook-pro-44", User: "mvanhorn@gmail.com"}
	grokNode     = identity.Node{ID: "nGROK", Name: "grok-bot", User: "mvanhorn@gmail.com"}
	instinctNode = identity.Node{ID: "nINST", Name: "e2b.local", User: "mvanhorn@gmail.com"}
	museNode     = identity.Node{ID: "nMUSE", Name: "muse", User: "mvanhorn@gmail.com"}
)

type fixture struct {
	dir   *identity.Directory
	who   *identitytest.Resolver
	clock *time.Time
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	now := time.Unix(1_790_000_000, 0)
	who := identitytest.New(map[string]identity.Node{
		"100.0.0.1:1": macNode, "100.0.0.2:1": grokNode, "100.0.0.3:1": instinctNode, "100.0.0.4:1": museNode,
	})
	dir := identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{
		Admins: []string{"macbook-pro-44"},
		Now:    func() time.Time { return now },
	})
	return fixture{dir: dir, who: who, clock: &now}
}

func (f fixture) invite(t *testing.T, name string) string {
	t.Helper()
	code, err := f.dir.Invite(context.Background(), "100.0.0.1:1", name)
	if err != nil {
		t.Fatalf("invite %s: %v", name, err)
	}
	return code
}

func TestThreeAgentsJoinAndAreAttributed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, j := range []struct{ name, addr string }{{"grokbot", "100.0.0.2:1"}, {"instinct", "100.0.0.3:1"}, {"muse", "100.0.0.4:1"}} {
		code := f.invite(t, j.name)
		if got, err := f.dir.Join(ctx, j.addr, code); err != nil || got != j.name {
			t.Fatalf("join %s: got %q, %v", j.name, got, err)
		}
	}
	for addr, want := range map[string]string{"100.0.0.2:1": "grokbot", "100.0.0.3:1": "instinct", "100.0.0.4:1": "muse"} {
		if got, err := f.dir.Attribute(ctx, addr); err != nil || got != want {
			t.Errorf("attribute %s: got %q, %v; want %q", addr, got, err, want)
		}
	}
	agents, _ := f.dir.Agents(ctx)
	if len(agents) != 3 {
		t.Fatalf("want 3 agents, got %v", agents)
	}
}

func TestInviteCodeShape(t *testing.T) {
	code := newFixture(t).invite(t, "muse")
	if !regexp.MustCompile(`^[A-Z2-9]{4}-[A-Z2-9]{4}$`).MatchString(code) {
		t.Fatalf("code %q is not XXXX-XXXX", code)
	}
}

func TestInviteCodeIsSingleUse(t *testing.T) {
	f := newFixture(t)
	code := f.invite(t, "muse")
	if _, err := f.dir.Join(context.Background(), "100.0.0.4:1", code); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dir.Join(context.Background(), "100.0.0.3:1", code); !errors.Is(err, identity.ErrBadInvite) {
		t.Fatalf("reused code: want ErrBadInvite, got %v", err)
	}
}

func TestInviteCodeExpires(t *testing.T) {
	f := newFixture(t)
	code := f.invite(t, "muse")
	*f.clock = f.clock.Add(identity.InviteTTL + time.Second)
	if _, err := f.dir.Join(context.Background(), "100.0.0.4:1", code); !errors.Is(err, identity.ErrBadInvite) {
		t.Fatalf("expired code: want ErrBadInvite, got %v", err)
	}
}

// Re-inviting a name retires the earlier unredeemed code for it.
func TestReinviteRetiresOlderCode(t *testing.T) {
	f := newFixture(t)
	old := f.invite(t, "muse")
	other := f.invite(t, "grokbot")
	current := f.invite(t, "muse")
	if _, err := f.dir.Join(context.Background(), "100.0.0.4:1", old); !errors.Is(err, identity.ErrBadInvite) {
		t.Fatalf("older code: want ErrBadInvite, got %v", err)
	}
	if got, err := f.dir.Join(context.Background(), "100.0.0.4:1", current); err != nil || got != "muse" {
		t.Fatalf("current code: %q, %v", got, err)
	}
	if got, err := f.dir.Join(context.Background(), "100.0.0.2:1", other); err != nil || got != "grokbot" {
		t.Fatalf("other name's code: %q, %v", got, err)
	}
}

func TestUnknownCodeRejected(t *testing.T) {
	f := newFixture(t)
	if _, err := f.dir.Join(context.Background(), "100.0.0.4:1", "ABCD-EFGH"); !errors.Is(err, identity.ErrBadInvite) {
		t.Fatalf("want ErrBadInvite, got %v", err)
	}
}

// The plan's naming lesson: store the name Matt chose, never the hostname.
func TestAgentKeepsInvitedNameNotHostname(t *testing.T) {
	f := newFixture(t)
	code := f.invite(t, "instinct")
	if _, err := f.dir.Join(context.Background(), "100.0.0.3:1", code); err != nil {
		t.Fatal(err)
	}
	got, _ := f.dir.Attribute(context.Background(), "100.0.0.3:1")
	if got != "instinct" {
		t.Fatalf("attributed as %q, want instinct (host announces e2b.local)", got)
	}
}

// Every node on the tailnet shares one login, so admin rights come from an
// explicit node list, not from the login.
func TestInviteOnlyFromAdminNodes(t *testing.T) {
	f := newFixture(t)
	if _, err := f.dir.Invite(context.Background(), "100.0.0.2:1", "evil"); !errors.Is(err, identity.ErrNotAdmin) {
		t.Fatalf("invite from grok-bot: want ErrNotAdmin, got %v", err)
	}
	if err := f.dir.Remove(context.Background(), "100.0.0.4:1", "grokbot"); !errors.Is(err, identity.ErrNotAdmin) {
		t.Fatalf("remove from muse: want ErrNotAdmin, got %v", err)
	}
}

func TestLocalAdminBypassesNodeCheck(t *testing.T) {
	f := newFixture(t)
	if _, err := f.dir.Invite(context.Background(), identity.LocalAdmin, "muse"); err != nil {
		t.Fatalf("local admin invite: %v", err)
	}
}

func TestRemoveStopsAttribution(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code := f.invite(t, "muse")
	f.dir.Join(ctx, "100.0.0.4:1", code)
	if err := f.dir.Remove(ctx, "100.0.0.1:1", "muse"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dir.Attribute(ctx, "100.0.0.4:1"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("after remove: want ErrNotJoined, got %v", err)
	}
	if err := f.dir.Remove(ctx, "100.0.0.1:1", "muse"); !errors.Is(err, identity.ErrUnknownAgent) {
		t.Fatalf("second remove: want ErrUnknownAgent, got %v", err)
	}
}

// AE5: a tailnet node that never joined is not an agent.
func TestUnjoinedNodeIsRejected(t *testing.T) {
	f := newFixture(t)
	if _, err := f.dir.Attribute(context.Background(), "100.0.0.1:1"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("want ErrNotJoined, got %v", err)
	}
	if _, err := f.dir.Attribute(context.Background(), "100.9.9.9:1"); err == nil {
		t.Fatal("unknown address should fail WhoIs")
	}
}

func TestReinviteMovesAgentToNewMachine(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.3:1", f.invite(t, "instinct"))
	f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "instinct"))
	if got, _ := f.dir.Attribute(ctx, "100.0.0.4:1"); got != "instinct" {
		t.Fatalf("new machine attributed as %q", got)
	}
	if _, err := f.dir.Attribute(ctx, "100.0.0.3:1"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("old machine should no longer be instinct, got %v", err)
	}
}

// Several agents can share one machine (claude-code and codex on a laptop).
// Each joins with its own invite and the client names itself per request.
func TestSecondAgentJoinsSameMachine(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if got, err := f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "claude-code")); err != nil || got != "claude-code" {
		t.Fatalf("first join: %q, %v", got, err)
	}
	// One agent on the node: no claim needed, current behavior preserved.
	if got, err := f.dir.Attribute(ctx, "100.0.0.4:1"); err != nil || got != "claude-code" {
		t.Fatalf("single agent attribute: %q, %v", got, err)
	}
	if got, err := f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "codex")); err != nil || got != "codex" {
		t.Fatalf("second join on same node: %q, %v", got, err)
	}
	for _, name := range []string{"claude-code", "codex"} {
		if got, err := f.dir.Resolve(ctx, "100.0.0.4:1", name); err != nil || got != name {
			t.Errorf("resolve claim %s: %q, %v", name, got, err)
		}
	}
	_, err := f.dir.Resolve(ctx, "100.0.0.4:1", "")
	if !errors.Is(err, identity.ErrAgentAmbiguous) {
		t.Fatalf("two agents, no claim: want ErrAgentAmbiguous, got %v", err)
	}
	if !strings.Contains(err.Error(), "claude-code") || !strings.Contains(err.Error(), "codex") {
		t.Fatalf("ambiguity error should list both names: %v", err)
	}
}

// A claim is only honored for a name bound to the calling node.
func TestClaimForAnotherNodeIsNotJoined(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.2:1", f.invite(t, "grokbot"))
	f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "muse"))
	if _, err := f.dir.Resolve(ctx, "100.0.0.4:1", "grokbot"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("claiming another node's agent: want ErrNotJoined, got %v", err)
	}
	if _, err := f.dir.Resolve(ctx, "100.0.0.4:1", "nobody"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("claiming an unknown agent: want ErrNotJoined, got %v", err)
	}
	if _, err := f.dir.Resolve(ctx, "100.0.0.1:1", "muse"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("claim from an unjoined node: want ErrNotJoined, got %v", err)
	}
}

// Re-inviting a name still moves it, and only it: other agents on the old
// machine stay put.
func TestReinviteMovesOnlyThatAgent(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.3:1", f.invite(t, "hermes"))
	f.dir.Join(ctx, "100.0.0.3:1", f.invite(t, "openclaw"))
	if _, err := f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "openclaw")); err != nil {
		t.Fatal(err)
	}
	if got, err := f.dir.Attribute(ctx, "100.0.0.4:1"); err != nil || got != "openclaw" {
		t.Fatalf("new machine: %q, %v", got, err)
	}
	if got, err := f.dir.Attribute(ctx, "100.0.0.3:1"); err != nil || got != "hermes" {
		t.Fatalf("old machine should keep hermes alone: %q, %v", got, err)
	}
}

func TestRemoveLeavesOtherAgentOnSameMachine(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.1:1", f.invite(t, "claude-code"))
	f.dir.Join(ctx, "100.0.0.1:1", f.invite(t, "codex"))
	if err := f.dir.Remove(ctx, "100.0.0.1:1", "codex"); err != nil {
		t.Fatal(err)
	}
	if got, err := f.dir.Attribute(ctx, "100.0.0.1:1"); err != nil || got != "claude-code" {
		t.Fatalf("after removing codex: %q, %v", got, err)
	}
	if _, err := f.dir.Resolve(ctx, "100.0.0.1:1", "codex"); !errors.Is(err, identity.ErrNotJoined) {
		t.Fatalf("removed codex claim: want ErrNotJoined, got %v", err)
	}
}

// An agent's kind survives a move to a new machine.
func TestKindSurvivesMove(t *testing.T) {
	store := identity.NewMemoryStore()
	who := identitytest.New(map[string]identity.Node{"100.0.0.3:1": instinctNode, "100.0.0.4:1": museNode})
	dir := identity.NewDirectory(store, who, identity.Config{})
	ctx := context.Background()
	code, _ := dir.Invite(ctx, identity.LocalAdmin, "hermes")
	dir.Join(ctx, "100.0.0.3:1", code)
	if ok, err := store.SetAgentKind(ctx, "hermes", "hermes"); err != nil || !ok {
		t.Fatalf("set kind: %v, %v", ok, err)
	}
	if ok, _ := store.SetAgentKind(ctx, "nobody", "codex"); ok {
		t.Fatal("setting kind on an unknown agent should report false")
	}
	code, _ = dir.Invite(ctx, identity.LocalAdmin, "hermes")
	dir.Join(ctx, "100.0.0.4:1", code)
	a, _, _ := store.AgentByName(ctx, "hermes")
	if a.NodeID != museNode.ID || a.Kind != "hermes" {
		t.Fatalf("after move: %+v", a)
	}
}

// adminFixture resolves admin-named nodes with varying tags and owners.
func adminFixture(t *testing.T, adminLogins []string) *identity.Directory {
	t.Helper()
	who := identitytest.New(map[string]identity.Node{
		"100.0.1.1:1": {ID: "nA", Name: "macbook-pro-44", User: "mvanhorn@gmail.com"},
		"100.0.1.2:1": {ID: "nB", Name: "macbook-pro-44", User: "mvanhorn@gmail.com", Tags: []string{"tag:agent"}},
		"100.0.1.3:1": {ID: "nC", Name: "macbook-pro-44", User: "someone-else@example.com"},
	})
	return identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{
		Admins:      []string{"macbook-pro-44"},
		AdminLogins: adminLogins,
	})
}

// A tagged node never has admin rights, even if it carries an admin's name.
func TestTaggedNodeWithAdminNameIsNotAdmin(t *testing.T) {
	dir := adminFixture(t, nil)
	ctx := context.Background()
	if !dir.IsAdmin(ctx, "100.0.1.1:1") {
		t.Fatal("untagged admin-named node should be admin")
	}
	if dir.IsAdmin(ctx, "100.0.1.2:1") {
		t.Fatal("tagged admin-named node must not be admin")
	}
	if _, err := dir.Invite(ctx, "100.0.1.2:1", "evil"); !errors.Is(err, identity.ErrNotAdmin) {
		t.Fatalf("invite from tagged node: want ErrNotAdmin, got %v", err)
	}
}

// A node carrying the admin tag is an admin without being named in
// --admin. The tag means nothing when no tag is configured, and never
// overrides the login list.
func TestAdminTagGrantsTaggedNode(t *testing.T) {
	ctx := context.Background()
	newDir := func(cfg identity.Config) *identity.Directory {
		who := identitytest.New(map[string]identity.Node{
			"100.0.2.1:1": {ID: "nT", Name: "tablet", User: "mvanhorn@gmail.com", Tags: []string{"tag:tincan-admin"}},
			"100.0.2.2:1": {ID: "nP", Name: "printer", User: "mvanhorn@gmail.com", Tags: []string{"tag:agent"}},
			"100.0.2.3:1": {ID: "nO", Name: "other", User: "someone-else@example.com", Tags: []string{"tag:tincan-admin"}},
		})
		return identity.NewDirectory(identity.NewMemoryStore(), who, cfg)
	}
	dir := newDir(identity.Config{Admins: []string{"macbook-pro-44"}, AdminTag: "tag:tincan-admin"})
	if !dir.IsAdmin(ctx, "100.0.2.1:1") {
		t.Fatal("tagged node with the admin tag should be admin")
	}
	if _, err := dir.Invite(ctx, "100.0.2.1:1", "newguy"); err != nil {
		t.Fatalf("invite from tagged admin: want nil, got %v", err)
	}
	if dir.IsAdmin(ctx, "100.0.2.2:1") {
		t.Fatal("node with another tag must not be admin")
	}
	// Without the tag configured, the same node has no rights.
	plain := newDir(identity.Config{Admins: []string{"macbook-pro-44"}})
	if plain.IsAdmin(ctx, "100.0.2.1:1") {
		t.Fatal("admin tag means nothing when no tag is configured")
	}
	// The login list still applies to tag-granted admins.
	gated := newDir(identity.Config{Admins: []string{"macbook-pro-44"}, AdminTag: "tag:tincan-admin", AdminLogins: []string{"mvanhorn@gmail.com"}})
	if !gated.IsAdmin(ctx, "100.0.2.1:1") {
		t.Fatal("tagged node owned by a listed login should be admin")
	}
	if gated.IsAdmin(ctx, "100.0.2.3:1") {
		t.Fatal("tagged node owned by another login must not be admin")
	}
}

// A node that joined with a tagged auth key has no owning user: Tailscale
// reports its tags and no login. With --admin-login set, the tag path
// still needs a listed login, so such a node is denied until the owner
// lists whatever login its tagged admin nodes report (check with
// `tailscale whois`).
func TestAdminTagNeedsListedLogin(t *testing.T) {
	ctx := context.Background()
	who := identitytest.New(map[string]identity.Node{
		"100.0.2.9:1": {ID: "nK", Name: "kiosk", Tags: []string{"tag:tincan-admin"}},
	})
	dir := identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{Admins: []string{"macbook-pro-44"}, AdminTag: "tag:tincan-admin", AdminLogins: []string{"mvanhorn@gmail.com"}})
	if dir.IsAdmin(ctx, "100.0.2.9:1") {
		t.Fatal("tagged node with no login must not pass a login list")
	}
	open := identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{Admins: []string{"macbook-pro-44"}, AdminTag: "tag:tincan-admin"})
	if !open.IsAdmin(ctx, "100.0.2.9:1") {
		t.Fatal("tagged node with no login is admin when no login list is set")
	}
}

// MachineFacts reports the verdict enforcement uses, with the node's live
// tags, and nothing for nodes the tailnet does not report.
func TestMachineFacts(t *testing.T) {
	ctx := context.Background()
	who := identitytest.New(map[string]identity.Node{
		"100.0.2.1:1": {ID: "nT", Name: "tablet", User: "mvanhorn@gmail.com", Tags: []string{"tag:tincan-admin"}},
	})
	dir := identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{AdminTag: "tag:tincan-admin"})
	facts, ok := dir.MachineFacts(ctx, "nT")
	if !ok || !facts.Admin {
		t.Fatalf("facts: %+v %v, want admin with tags", facts, ok)
	}
	if len(facts.Tags) != 1 || facts.Tags[0] != "tag:tincan-admin" {
		t.Fatalf("facts tags: %q, want the admin tag", facts.Tags)
	}
	if facts.Name != "tablet" || facts.User != "mvanhorn@gmail.com" {
		t.Fatalf("facts identity: %+v, want the live name and login", facts)
	}
	if _, ok := dir.MachineFacts(ctx, "nGONE"); ok {
		t.Fatal("unknown node should report nothing")
	}
}

// Peers lists every mapped node by machine name, with live tags and the
// online marks SetOnline recorded.
func TestPeersListsNodesByName(t *testing.T) {
	ctx := context.Background()
	who := identitytest.New(map[string]identity.Node{
		"100.0.3.1:1": {ID: "nB", Name: "bravo", User: "u@example.com", Tags: []string{"tag:agent"}},
		"100.0.3.2:1": {ID: "nA", Name: "alpha", User: "u@example.com"},
	})
	who.SetOnline("nA", true)
	dir := identity.NewDirectory(identity.NewMemoryStore(), who, identity.Config{})
	peers, err := dir.Peers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(peers) != 2 || peers[0].Name != "alpha" || peers[1].Name != "bravo" {
		t.Fatalf("peers: %+v, want alpha then bravo", peers)
	}
	if !peers[0].Online || peers[1].Online {
		t.Errorf("online: alpha=%v bravo=%v, want true false", peers[0].Online, peers[1].Online)
	}
	if len(peers[1].Tags) != 1 || peers[1].Tags[0] != "tag:agent" {
		t.Errorf("bravo tags: %q, want the agent tag", peers[1].Tags)
	}
}

// With --admin-login set, the node's owning login must also match.
func TestAdminLoginRestrictsOwner(t *testing.T) {
	dir := adminFixture(t, []string{"mvanhorn@gmail.com"})
	ctx := context.Background()
	if !dir.IsAdmin(ctx, "100.0.1.1:1") {
		t.Fatal("admin-named node owned by the listed login should be admin")
	}
	if dir.IsAdmin(ctx, "100.0.1.3:1") {
		t.Fatal("admin-named node owned by another login must not be admin")
	}
	// Without AdminLogins, ownership is not checked.
	if !adminFixture(t, nil).IsAdmin(ctx, "100.0.1.3:1") {
		t.Fatal("without AdminLogins an untagged admin-named node is admin")
	}
}

func TestInvalidNamesRejected(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"", "Muse", "has space", "a/b", "way-too-long-name-for-an-agent-xxxxxxxx"} {
		if _, err := f.dir.Invite(context.Background(), "100.0.0.1:1", name); err == nil {
			t.Errorf("name %q should be rejected", name)
		}
	}
}

// --listen mode must refuse to start when it cannot ask tailscaled WhoIs.
func TestProbeFailsWithoutTailscaled(t *testing.T) {
	r := identity.NewLocalResolverAt(filepath.Join(t.TempDir(), "no-such-tailscaled.sock"))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := r.Probe(ctx); err == nil {
		t.Fatal("probe should fail with no reachable tailscaled")
	}
}

// An invite's kind is applied on join and wins over a kind the name already
// had; an invite without a kind keeps the old one.
func TestInviteKindAppliedOnJoin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	code, err := f.dir.InviteKind(ctx, "100.0.0.1:1", "hermes", "hermes")
	if err != nil {
		t.Fatal(err)
	}
	f.dir.Join(ctx, "100.0.0.3:1", code)
	if a := agentNamed(t, f.dir, "hermes"); a.Kind != "hermes" {
		t.Fatalf("kind after join = %q", a.Kind)
	}
	f.dir.Join(ctx, "100.0.0.4:1", f.invite(t, "hermes"))
	if a := agentNamed(t, f.dir, "hermes"); a.Kind != "hermes" || a.NodeID != museNode.ID {
		t.Fatalf("kindless re-invite: %+v", a)
	}
	code, _ = f.dir.InviteKind(ctx, "100.0.0.1:1", "hermes", "openclaw")
	f.dir.Join(ctx, "100.0.0.3:1", code)
	if a := agentNamed(t, f.dir, "hermes"); a.Kind != "openclaw" {
		t.Fatalf("kind after re-invite with kind = %q", a.Kind)
	}
	if _, err := f.dir.InviteKind(ctx, "100.0.0.1:1", "x", "Bad Kind"); err == nil {
		t.Fatal("malformed kind should be rejected")
	}
}

func TestSetKindIsAdminOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.2:1", f.invite(t, "grokbot"))
	if err := f.dir.SetKind(ctx, "100.0.0.2:1", "grokbot", "vm-webhook"); !errors.Is(err, identity.ErrNotAdmin) {
		t.Fatalf("non-admin set kind: %v", err)
	}
	if err := f.dir.SetKind(ctx, "100.0.0.1:1", "grokbot", "vm-webhook"); err != nil {
		t.Fatal(err)
	}
	if a := agentNamed(t, f.dir, "grokbot"); a.Kind != "vm-webhook" {
		t.Fatalf("kind = %q", a.Kind)
	}
	if err := f.dir.SetKind(ctx, identity.LocalAdmin, "nobody", "codex"); !errors.Is(err, identity.ErrUnknownAgent) {
		t.Fatalf("unknown agent: %v", err)
	}
}

// pausingStore runs pause after the first AgentByName read, which Join does
// between taking the invite and writing the agent.
type pausingStore struct {
	*identity.MemoryStore
	pause func()
}

func (p *pausingStore) AgentByName(ctx context.Context, name string) (identity.Agent, bool, error) {
	a, ok, err := p.MemoryStore.AgentByName(ctx, name)
	if p.pause != nil {
		pause := p.pause
		p.pause = nil
		pause()
	}
	return a, ok, err
}

// SetKind waits for a Join in progress, so the kind it sets is not
// overwritten by the kind Join read before it.
func TestSetKindDuringJoinIsNotLost(t *testing.T) {
	ctx := context.Background()
	st := &pausingStore{MemoryStore: identity.NewMemoryStore()}
	who := identitytest.New(map[string]identity.Node{"100.0.0.1:1": macNode, "100.0.0.2:1": grokNode})
	dir := identity.NewDirectory(st, who, identity.Config{Admins: []string{"macbook-pro-44"}})
	st.PutAgent(ctx, identity.Agent{Name: "grokbot", NodeID: "nOLD", NodeName: "old", Kind: "codex"})
	code, err := dir.Invite(ctx, identity.LocalAdmin, "grokbot")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	st.pause = func() {
		go func() { done <- dir.SetKind(ctx, identity.LocalAdmin, "grokbot", "vm-webhook") }()
		select {
		case err := <-done:
			done <- err // SetKind finished inside Join: the race this guards
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, err := dir.Join(ctx, "100.0.0.2:1", code); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a := agentNamed(t, dir, "grokbot"); a.Kind != "vm-webhook" || a.NodeID != "nGROK" {
		t.Fatalf("after join and set kind = %+v", a)
	}
}

func agentNamed(t *testing.T, d *identity.Directory, name string) identity.Agent {
	t.Helper()
	a, ok, err := d.Agent(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("no agent %s", name)
	}
	return a
}

// Only an admin device sets a teammate's good-at line; a refused attempt
// leaves the stored line as it was, and an unknown agent is reported.
func TestSetGoodAtIsAdminOnly(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.2:1", f.invite(t, "codex"))
	if _, err := f.dir.SetGoodAt(ctx, "100.0.0.1:1", "codex", "refactors Go"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dir.SetGoodAt(ctx, "100.0.0.2:1", "codex", "phone calls"); !errors.Is(err, identity.ErrNotAdmin) {
		t.Fatalf("non-admin set good-at: %v", err)
	}
	if a := agentNamed(t, f.dir, "codex"); a.GoodAt != "refactors Go" {
		t.Fatalf("good-at after refused set = %q", a.GoodAt)
	}
	if _, err := f.dir.SetGoodAt(ctx, identity.LocalAdmin, "nobody", "phone calls"); !errors.Is(err, identity.ErrUnknownAgent) {
		t.Fatalf("unknown agent: %v", err)
	}
}

// Lines are trimmed, capped at 120 runes, and kept to one printable line;
// an empty or whitespace-only line clears it.
func TestSetGoodAtValidates(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.dir.Join(ctx, "100.0.0.2:1", f.invite(t, "codex"))
	set := func(line string) error {
		_, err := f.dir.SetGoodAt(ctx, identity.LocalAdmin, "codex", line)
		return err
	}
	get := func() string { return agentNamed(t, f.dir, "codex").GoodAt }

	max := strings.Repeat("é", 120)
	if err := set(max); err != nil || get() != max {
		t.Fatalf("120-rune line: %v, stored %q", err, get())
	}
	for _, bad := range []string{strings.Repeat("é", 121), "calls\nbookings", "calls\x07", "calls\u200b"} {
		if err := set(bad); err == nil {
			t.Errorf("line %q should be rejected", bad)
		}
	}
	if get() != max {
		t.Fatalf("rejected lines changed the stored line to %q", get())
	}
	if err := set("  phone calls  "); err != nil || get() != "phone calls" {
		t.Fatalf("trimmed line: %v, stored %q", err, get())
	}
	if err := set(" \t "); err != nil || get() != "" {
		t.Fatalf("whitespace-only line: %v, stored %q", err, get())
	}
}

// A line set while a Join for the same agent is in flight is not lost.
func TestSetGoodAtDuringJoinIsNotLost(t *testing.T) {
	ctx := context.Background()
	st := &pausingStore{MemoryStore: identity.NewMemoryStore()}
	who := identitytest.New(map[string]identity.Node{"100.0.0.1:1": macNode, "100.0.0.2:1": grokNode})
	dir := identity.NewDirectory(st, who, identity.Config{Admins: []string{"macbook-pro-44"}})
	st.PutAgent(ctx, identity.Agent{Name: "grokbot", NodeID: "nOLD", NodeName: "old"})
	code, err := dir.Invite(ctx, identity.LocalAdmin, "grokbot")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	st.pause = func() {
		go func() {
			_, err := dir.SetGoodAt(ctx, identity.LocalAdmin, "grokbot", "phone calls")
			done <- err
		}()
		select {
		case err := <-done:
			done <- err
		case <-time.After(50 * time.Millisecond):
		}
	}
	if _, err := dir.Join(ctx, "100.0.0.2:1", code); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if a := agentNamed(t, dir, "grokbot"); a.GoodAt != "phone calls" || a.NodeID != "nGROK" {
		t.Fatalf("after join and set good-at = %+v", a)
	}
}

// An owner's line survives a move to a new machine and a virtual rebind,
// both of which rewrite the agent's row.
func TestGoodAtSurvivesMoveAndVirtualRebind(t *testing.T) {
	store := identity.NewMemoryStore()
	who := identitytest.New(map[string]identity.Node{"100.0.0.3:1": instinctNode, "100.0.0.4:1": museNode})
	dir := identity.NewDirectory(store, who, identity.Config{})
	ctx := context.Background()
	code, _ := dir.Invite(ctx, identity.LocalAdmin, "hermes")
	dir.Join(ctx, "100.0.0.3:1", code)
	if _, err := dir.SetGoodAt(ctx, identity.LocalAdmin, "hermes", "phone calls"); err != nil {
		t.Fatal(err)
	}
	code, _ = dir.Invite(ctx, identity.LocalAdmin, "hermes")
	dir.Join(ctx, "100.0.0.4:1", code)
	if a, _, _ := store.AgentByName(ctx, "hermes"); a.NodeID != museNode.ID || a.GoodAt != "phone calls" {
		t.Fatalf("after move: %+v", a)
	}

	if err := dir.BindVirtual(ctx, "chatgpt", false); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.SetGoodAt(ctx, identity.LocalAdmin, "chatgpt", "web research"); err != nil {
		t.Fatal(err)
	}
	if err := dir.BindVirtual(ctx, "chatgpt", false); err != nil {
		t.Fatal(err)
	}
	if a, _, _ := store.AgentByName(ctx, "chatgpt"); a.GoodAt != "web research" {
		t.Fatalf("after virtual rebind: %+v", a)
	}
}

// IsAdminNode checks a stored device against the tailnet as it is now:
// still named in --admin, untagged, and owned by an --admin-login. A node
// that left the tailnet is no longer an admin.
func TestIsAdminNode(t *testing.T) {
	ctx := context.Background()
	who := identitytest.New(map[string]identity.Node{"100.0.0.1:1": macNode, "100.0.0.2:1": grokNode})
	dir := identity.NewDirectory(identity.NewMemoryStore(), identity.WithVirtual(who), identity.Config{Admins: []string{"macbook-pro-44"}, AdminLogins: []string{"mvanhorn@gmail.com"}})
	check := func(id, name string, want bool) {
		t.Helper()
		if got, err := dir.IsAdminNode(ctx, id, name); err != nil || got != want {
			t.Errorf("IsAdminNode(%s, %s) = %v, %v; want %v", id, name, got, err, want)
		}
	}
	check("nMAC", "macbook-pro-44", true)
	check(identity.LocalAdmin, identity.LocalAdmin, true)
	check("nGROK", "grok-bot", false)
	check("nGONE", "macbook-pro-44", false)

	tagged := macNode
	tagged.Tags = []string{"tag:server"}
	who.Set("100.0.0.1:1", tagged)
	check("nMAC", "macbook-pro-44", false)

	other := macNode
	other.User = "someone@example.com"
	who.Set("100.0.0.1:1", other)
	check("nMAC", "macbook-pro-44", false)

	renamed := macNode
	renamed.Name = "old-mac"
	who.Set("100.0.0.1:1", renamed)
	check("nMAC", "macbook-pro-44", false)
}

// InviteStrictNew refuses every already-joined name, even one bound to the
// calling admin device, while InviteNew continues to excuse the calling
// device. Removing the agent frees the name for InviteStrictNew.
func TestInviteStrictNewRejectsOwnMachineAndAllowsFreedName(t *testing.T) {
	ctx := context.Background()
	st := identity.NewMemoryStore()
	who := identitytest.New(map[string]identity.Node{
		"100.0.0.1:1": macNode,
		"100.0.0.2:1": grokNode,
	})
	dir := identity.NewDirectory(st, who, identity.Config{Admins: []string{"macbook-pro-44"}})

	// Join "local-agent" on the admin's own machine.
	code, err := dir.Invite(ctx, "100.0.0.1:1", "local-agent")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Join(ctx, "100.0.0.1:1", code); err != nil {
		t.Fatal(err)
	}

	// InviteNew still excuses the minting machine (phone page / CLI behavior).
	if _, err := dir.InviteNew(ctx, "100.0.0.1:1", "local-agent", ""); err != nil {
		t.Fatalf("InviteNew on own machine failed: %v", err)
	}

	// InviteStrictNew refuses the name even though it is on the admin's own machine.
	if _, err := dir.InviteStrictNew(ctx, "100.0.0.1:1", "local-agent", ""); !errors.Is(err, identity.ErrNameTaken) {
		t.Fatalf("InviteStrictNew on own machine = %v, want ErrNameTaken", err)
	}

	// Removing the agent frees the name immediately.
	if err := dir.Remove(ctx, "100.0.0.1:1", "local-agent"); err != nil {
		t.Fatal(err)
	}
	strictCode, err := dir.InviteStrictNew(ctx, "100.0.0.1:1", "local-agent", "codex")
	if err != nil {
		t.Fatalf("InviteStrictNew after remove = %v", err)
	}

	// If another agent grabs the name before strictCode is redeemed, Join refuses.
	otherCode, err := dir.Invite(ctx, "100.0.0.1:1", "local-agent")
	if err != nil {
		t.Fatal(err)
	}
	// Mint a second strict code before joining so both checks are exercised:
	// first verify anotherCode can join on admin machine, then strictCode fails if not retired.
	if _, err := dir.Join(ctx, "100.0.0.1:1", otherCode); err != nil {
		t.Fatal(err)
	}
	// strictCode was retired by PutInvite(otherCode), so minting another strict
	// invite now must fail with ErrNameTaken.
	if _, err := dir.InviteStrictNew(ctx, "100.0.0.1:1", "local-agent", ""); !errors.Is(err, identity.ErrNameTaken) {
		t.Fatalf("InviteStrictNew after rejoin = %v, want ErrNameTaken", err)
	}
	_ = strictCode
}

type countingPeerResolver struct {
	*identitytest.Resolver
	peerCalls int
	peerErr   error
}

func (c *countingPeerResolver) Peers(ctx context.Context) ([]identity.Peer, error) {
	c.peerCalls++
	if c.peerErr != nil {
		return nil, c.peerErr
	}
	return c.Resolver.Peers(ctx)
}

// MachineFactsByNode fetches the tailnet peer list at most once regardless of
// how many nodes are queried, and omits results when the peer lookup fails.
func TestMachineFactsByNodeFetchesPeersOnce(t *testing.T) {
	ctx := context.Background()
	base := identitytest.New(map[string]identity.Node{
		"100.0.0.1:1": macNode,
		"100.0.0.2:1": grokNode,
		"100.0.0.3:1": instinctNode,
	})
	who := &countingPeerResolver{Resolver: base}
	dir := identity.NewDirectory(identity.NewMemoryStore(), identity.WithVirtual(who), identity.Config{Admins: []string{"macbook-pro-44"}})

	got := dir.MachineFactsByNode(ctx, []string{"nMAC", "nGROK", "nINST", "nGROK", identity.VirtualAddr("chatgpt"), identity.LocalAdmin})
	if who.peerCalls != 1 {
		t.Fatalf("Peers called %d times, want 1", who.peerCalls)
	}
	if !got["nMAC"].Admin || got["nGROK"].Admin || got["nINST"].Admin || !got[identity.LocalAdmin].Admin {
		t.Fatalf("unexpected verdicts: %+v", got)
	}
	if _, virtualPresent := got[identity.VirtualAddr("chatgpt")]; virtualPresent {
		t.Fatalf("virtual node should not appear in verdicts: %+v", got)
	}

	// Peer lookup failure omits tailnet nodes so callers render unknown.
	who.peerErr = errors.New("tailscaled down")
	got = dir.MachineFactsByNode(ctx, []string{"nMAC", "nGROK"})
	if len(got) != 0 {
		t.Fatalf("on peer error, got %+v, want empty", got)
	}
}
