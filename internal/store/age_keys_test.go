package store

import (
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/identity"
)

// A key survives a rewrite of its agent's row on the same node, and goes when
// the agent moves or is removed.
func TestAgeKeyLifecycle(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, now := t.Context(), time.Now()
	put := func(a identity.Agent) {
		t.Helper()
		if err := s.PutAgent(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	set := func(agent, node, key string, want bool) {
		t.Helper()
		if got, err := s.SetAgeKey(ctx, agent, node, key); err != nil || got != want {
			t.Fatalf("set %s on %s = %v, %v, want %v", agent, node, got, err, want)
		}
	}
	want := func(key string) {
		t.Helper()
		keys, err := s.AgeKeys(ctx, "")
		if err != nil || len(keys) == 0 || keys[0].Agent != "codex" || keys[0].Key != key {
			t.Fatalf("keys = %+v, %v, want codex with %q", keys, err, key)
		}
	}
	a := identity.Agent{Name: "codex", NodeID: "n1", NodeName: "mac", JoinedAt: now}
	put(a)
	put(identity.Agent{Name: "friend", NodeID: "n9", JoinedAt: now, Guest: identity.GuestTerms{Until: now.Add(time.Hour)}})
	want("")
	set("codex", "n1", "one", true)
	set("codex", "n1", "two", true)
	a.Kind = "codex"
	put(a)
	want("two")

	// Another node, a name not on the team and a guest set nothing.
	set("codex", "n2", "three", false)
	set("nobody", "n1", "three", false)
	set("friend", "n9", "three", false)
	if cleared, err := s.SetAgeKey(ctx, "codex", "n2", ""); err != nil || cleared {
		t.Fatalf("another node cleared the key: %v, %v", cleared, err)
	}
	want("two")

	a.NodeID = "n2"
	put(a)
	want("")
	// Moving back does not bring the old key back.
	a.NodeID = "n1"
	put(a)
	want("")
	a.NodeID = "n2"
	put(a)
	set("codex", "n2", "three", true)
	want("three")
	if _, err := s.DeleteAgent(ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	put(a)
	want("")
	set("codex", "n2", "four", true)
	if cleared, err := s.SetAgeKey(ctx, "codex", "n2", ""); err != nil || !cleared {
		t.Fatalf("clear = %v, %v", cleared, err)
	}
	want("")
}
