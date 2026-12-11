package relay_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/policy"
)

// A room's key list leaves out a member that approval.json starts holding,
// as its reads and posts do. Naming the agent still lists its key.
func TestAgeKeysLeaveOutGatedRoomMember(t *testing.T) {
	m := roomMesh(t)
	path := filepath.Join(t.TempDir(), "approval.json")
	a, err := policy.LoadApproval(path)
	if err != nil {
		t.Fatal(err)
	}
	m.Server.SetPreparer(policy.New(m.Store, policy.Config{Approval: a}))
	for _, name := range []string{"muse", "grokbot"} {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		if err := client.SetAgeKey(t.Context(), m.Client(t, name), id.Recipient().String()); err != nil {
			t.Fatal(err)
		}
	}
	admin := m.Client(t, "admin")
	if list, err := client.AgeKeys(t.Context(), admin, nil, "launch"); err != nil || len(list.Keys) != 2 {
		t.Fatalf("keys = %+v, %v", list, err)
	}
	if err := os.WriteFile(path, []byte(`{"gate":{"grokbot":{"from":"*"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	list, err := client.AgeKeys(t.Context(), admin, nil, "launch")
	if err != nil || len(list.Keys) != 1 || list.Keys[0].Agent != "muse" || len(list.Missing) != 1 ||
		list.Missing[0].Agent != "grokbot" || !strings.Contains(list.Missing[0].Why, "not allowed in rooms") {
		t.Fatalf("gated keys = %+v, %v", list, err)
	}
	if list, err := client.AgeKeys(t.Context(), admin, []string{"grokbot"}, ""); err != nil || len(list.Keys) != 1 {
		t.Fatalf("named = %+v, %v", list, err)
	}
}
