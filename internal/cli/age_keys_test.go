package cli

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// fakeAgeKey is a stand-in public key: the right prefix, length and
// alphabet, which is all Tincan checks.
func fakeAgeKey(prefix string, c byte) string {
	return prefix + strings.Repeat(string(c), 1900)
}

// ageKeys runs tincan age-keys, its output and its errors apart.
func ageKeys(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := ageKeysCmd()
	var o, e bytes.Buffer
	cmd.SetOut(&o)
	cmd.SetErr(&e)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return o.String(), e.String(), err
}

// The printed list names each machine's key once, names an agent without a
// key on stderr, and follows a room. A removed agent's key goes with it, and
// a machine that takes over the name does not get the old key.
func TestAgeKeysAgentsAndRoom(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	useConfig(t, client.Config{})
	admin := m.URL("admin")
	grokKey, museKey := fakeAgeKey("age1tagpq1", 'q'), fakeAgeKey("age1pq1", 'p')
	codex := m.JoinOnMachineOf(t, "grokbot", "codex")
	for _, c := range []struct {
		r   *client.Relay
		key string
	}{{m.Client(t, "grokbot"), grokKey}, {codex, grokKey}, {m.Client(t, "muse"), museKey}} {
		if err := client.SetAgeKey(t.Context(), c.r, c.key); err != nil {
			t.Fatal(err)
		}
	}

	out, stderr, err := ageKeys(t, "grokbot, codex,muse,instinct,muse", "--relay", admin)
	want := "# grokbot @ grok-bot, codex @ grok-bot\n" + grokKey + "\n# muse @ muse\n" + museKey + "\n"
	if err != nil || out != want || !strings.Contains(stderr, `Left out: "instinct" "has not set a key`) {
		t.Fatalf("age-keys = %q, %q, %v, want %q", out, stderr, err, want)
	}

	a := m.Client(t, "admin")
	if err := a.Raw(t.Context(), "POST", "/v1/admin/rooms", map[string]string{"name": "launch"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Raw(t.Context(), "POST", "/v1/admin/rooms/launch/members", map[string]string{"agent": "muse"}, nil); err != nil {
		t.Fatal(err)
	}
	out, _, err = ageKeys(t, "--room", "launch", "--relay", admin)
	if err != nil || out != "# muse @ muse\n"+museKey+"\n" {
		t.Fatalf("room = %q, %v", out, err)
	}
	if out, _, err := ageKeys(t, "--room", "nowhere", "--relay", admin); err == nil || out != "" {
		t.Fatalf("unknown room = %q, %v", out, err)
	}

	if err := a.Remove(t.Context(), "muse"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := ageKeys(t, "grokbot,muse", "--relay", admin); err == nil || out != "" || !strings.Contains(err.Error(), `not on the team: ["muse"]`) {
		t.Fatalf("removed agent = %q, %v", out, err)
	}
	m.JoinOnMachineOf(t, "grokbot", "muse")
	if out, _, err := ageKeys(t, "muse", "--relay", admin); err == nil || out != "" {
		t.Fatalf("reused name = %q, %v", out, err)
	}

	if err := client.ClearAgeKey(t.Context(), codex); err != nil {
		t.Fatal(err)
	}
	if out, _, err := ageKeys(t, "grokbot,codex", "--relay", admin); err != nil || out != "# grokbot @ grok-bot\n"+grokKey+"\n" {
		t.Fatalf("after clear = %q, %v", out, err)
	}
}

// tincan age-key set and clear work as the configured agent, and an older
// relay is named as one.
func TestAgeKeySetAndClear(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	key := fakeAgeKey("age1pq1", 'p')
	cmd := ageKeyCmd()
	cmd.SetIn(strings.NewReader(key + "\n"))
	if out, err := run(t, cmd, "set", "-"); err != nil {
		t.Fatalf("set = %q, %v", out, err)
	}
	if out, _, err := ageKeys(t, "muse", "--relay", m.URL("admin")); err != nil || !strings.Contains(out, key) {
		t.Fatalf("after set = %q, %v", out, err)
	}
	if out, err := run(t, ageKeyCmd(), "clear"); err != nil {
		t.Fatalf("clear = %q, %v", out, err)
	}
	if out, stderr, err := ageKeys(t, "muse", "--relay", m.URL("admin")); err == nil || out != "" || !strings.Contains(stderr, "muse") {
		t.Fatalf("after clear = %q, %q, %v", out, stderr, err)
	}

	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if _, _, err := ageKeys(t, "muse", "--relay", old.URL); !errors.Is(err, client.ErrAgeKeysUnsupported) {
		t.Fatalf("older relay = %v", err)
	}
}

func TestAgeKeysRefusals(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	useConfig(t, client.Config{})
	muse := m.Client(t, "muse")
	if _, _, err := ageKeys(t, "muse", "--relay", m.URL("muse")); !client.IsStatus(err, 403) {
		t.Fatalf("an agent listed keys: %v", err)
	}
	for _, args := range [][]string{{}, {"muse", "--room", "launch"}, {" , "}, {"muse,"}} {
		if _, _, err := ageKeys(t, append(args, "--relay", m.URL("admin"))...); err == nil {
			t.Fatalf("%q was accepted", args)
		}
	}
	for _, bad := range []string{"", "age1" + strings.Repeat("q", 58), "AGE-SECRET-KEY-PQ-1" + strings.Repeat("Q", 58),
		fakeAgeKey("age1pq1", 'b'), fakeAgeKey("age1pq1", 'q') + "\nage1x", "age1pq1qq", fakeAgeKey("age1pq1", 'q') + strings.Repeat("q", 4096)} {
		if err := client.SetAgeKey(t.Context(), muse, bad); !client.IsStatus(err, 400) {
			t.Fatalf("key %.30q = %v, want 400", bad, err)
		}
		cmd := ageKeyCmd()
		cmd.SetIn(strings.NewReader(bad))
		if _, err := run(t, cmd, "set", "-"); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("set %.30q = %v", bad, err)
		}
	}
	key := fakeAgeKey("age1pq1", 'q')
	for _, list := range []client.AgeKeyList{
		{Keys: []client.AgeKey{{Agent: "muse", Node: "mac", Key: key}}},
		{Keys: []client.AgeKey{{Agent: "muse", Key: key}, {Agent: "codex", Key: key}, {Agent: "evil", Key: key}}},
		{Keys: []client.AgeKey{{Agent: "muse", Key: key}, {Agent: "codex", Key: key}, {Agent: "muse", Key: fakeAgeKey("age1pq1", 'p')}}},
	} {
		if err := checkAgeKeyAnswer(list, []string{"muse", "codex"}); err == nil {
			t.Fatalf("accepted %+v", list)
		}
	}
	if out, err := ageRecipients([]client.AgeKey{{Agent: "muse", Key: key}}); err == nil {
		t.Fatalf("a key without a machine was printed: %q", out)
	}
	// A relay's answer cannot add a line to the recipients file.
	if out, err := ageRecipients([]client.AgeKey{{Agent: "muse", Node: "mac\nage1evil", Key: fakeAgeKey("age1pq1", 'q')}}); err == nil {
		t.Fatalf("a name with a newline was printed: %q", out)
	}
}
