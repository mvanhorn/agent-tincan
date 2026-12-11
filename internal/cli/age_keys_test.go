package cli

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
)

// newAgeKey is a new post-quantum age public key.
func newAgeKey(t *testing.T) string {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id.Recipient().String()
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
	grokKey, museKey := newAgeKey(t), newAgeKey(t)
	for _, c := range []struct {
		r   *client.Relay
		key string
	}{{m.Client(t, "grokbot"), grokKey}, {m.JoinOnMachineOf(t, "grokbot", "codex"), grokKey}, {m.Client(t, "muse"), museKey}} {
		if err := client.SetAgeKey(t.Context(), c.r, c.key); err != nil {
			t.Fatal(err)
		}
	}

	out, stderr, err := ageKeys(t, "grokbot, codex,muse,instinct,muse", "--relay", admin)
	want := "# grokbot @ grok-bot, codex @ grok-bot\n" + grokKey + "\n# muse @ muse\n" + museKey + "\n"
	if err != nil || out != want || !strings.Contains(stderr, `Left out: "instinct" "has no key yet`) {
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

	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if _, _, err := ageKeys(t, "muse", "--relay", old.URL); !errors.Is(err, client.ErrAgeKeysUnsupported) {
		t.Fatalf("older relay = %v", err)
	}
}

// secret runs tincan secret with input, its output and its errors apart.
func secret(t *testing.T, input string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := secretCmd()
	var o, e bytes.Buffer
	cmd.SetIn(strings.NewReader(input))
	cmd.SetOut(&o)
	cmd.SetErr(&e)
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return o.String(), e.String(), err
}

// The whole journey with nothing set up by hand: two agents on one machine
// join, each gets a key of its own, the owner encrypts to one, and only that
// one reads it.
func TestSecretJourney(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	dir := t.TempDir()
	t.Setenv("TINCAN_RELAY", "")
	t.Setenv("TINCAN_PROXY", "")
	as := func(agent string) { t.Setenv("TINCAN_CONFIG", filepath.Join(dir, agent+".json")) }
	for _, agent := range []string{"one", "two"} {
		as(agent)
		if out, err := run(t, joinCmd(), m.Invite(t, agent), "--relay", m.URL("muse")); err != nil {
			t.Fatalf("join %s = %q, %v", agent, out, err)
		}
		st, err := os.Stat(filepath.Join(dir, agent+".age-key"))
		if err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
			t.Fatalf("%s key file = %v, %v", agent, st, err)
		}
	}
	admin := m.URL("admin")
	const plain = "# keys\nAPI_KEY=a=b c\n"
	sealed, stderr, err := secret(t, plain, "encrypt", "--to", "one", "--relay", admin)
	if err != nil || !strings.HasPrefix(sealed, armor.Header) || stderr != "Encrypting to one @ muse\n" {
		t.Fatalf("encrypt = %q, %q, %v", sealed, stderr, err)
	}

	as("one")
	if out, _, err := secret(t, sealed, "decrypt"); err != nil || out != plain {
		t.Fatalf("decrypt = %q, %v", out, err)
	}
	for _, bad := range []string{sealed[:len(sealed)/2], "", plain} {
		if out, _, err := secret(t, bad, "decrypt"); err == nil || out != "" || strings.Contains(err.Error(), "API_KEY") || strings.Contains(err.Error(), "# keys") {
			t.Fatalf("decrypt of a bad file = %q, %v", out, err)
		}
	}
	file := filepath.Join(dir, "app.env.age")
	if err := os.WriteFile(file, []byte(sealed), 0o600); err != nil {
		t.Fatal(err)
	}
	// The test binary prints API_KEY and exits 7 when it is the child.
	t.Setenv("TINCAN_TEST_SECRET_CHILD", "1")
	out, _, err := secret(t, "", "run", file, "--", os.Args[0], "-test.run=^TestSecretChild$")
	var exit *ExitError
	if out != "a=b c" || !errors.As(err, &exit) || exit.Code != 7 || !exit.Silent {
		t.Fatalf("run = %q, %v", out, err)
	}
	// Rejoining keeps the key.
	if out, err := run(t, rejoinCmd()); err != nil {
		t.Fatalf("rejoin = %q, %v", out, err)
	}
	if out, _, err := secret(t, sealed, "decrypt"); err != nil || out != plain {
		t.Fatalf("decrypt after rejoin = %q, %v", out, err)
	}

	as("two")
	if out, _, err := secret(t, sealed, "decrypt"); err == nil || out != "" || !strings.Contains(err.Error(), "not encrypted to two") {
		t.Fatalf("the other agent read it: %q, %v", out, err)
	}
	as("three")
	if _, _, err := secret(t, sealed, "decrypt"); err == nil {
		t.Fatal("a machine with no agent read it")
	}

	// A named agent with no key stops the whole thing.
	if out, _, err := secret(t, plain, "encrypt", "--to", "one,instinct", "--relay", admin); err == nil || out != "" || !strings.Contains(err.Error(), "instinct") {
		t.Fatalf("encrypt to an agent with no key = %q, %v", out, err)
	}
	if _, _, err := secret(t, plain, "encrypt", "--to", "one", "--relay", m.URL("muse")); !client.IsStatus(err, 403) {
		t.Fatalf("an agent listed keys: %v", err)
	}
}

func TestSecretChild(t *testing.T) {
	if os.Getenv("TINCAN_TEST_SECRET_CHILD") == "" {
		t.Skip("run by TestSecretJourney")
	}
	os.Stdout.WriteString(os.Getenv("API_KEY"))
	os.Exit(7)
}

// An agent that joined before this release gets its key from the daily
// refresh, and one whose relay lost the key gives the same one again.
func TestAgeKeyForAJoinedAgent(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	useConfig(t, client.Config{Relay: m.URL("muse"), Agent: "muse"})
	list := func() string {
		t.Helper()
		out, _, err := ageKeys(t, "muse", "--relay", m.URL("admin"))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if _, _, err := connect(); err != nil {
		t.Fatal(err)
	}
	first := list()
	if err := client.SetAgeKey(t.Context(), m.Client(t, "muse"), newAgeKey(t)); err != nil {
		t.Fatal(err)
	}
	cfg, err := client.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	r, err := client.NewRelayFor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c := secretKeyCheck(t.Context(), r); c.Status != "ok" || list() != first {
		t.Fatalf("check = %+v, key changed: %v", c, list() != first)
	}

	// A damaged key file is reported and never replaced.
	path, err := client.AgeIdentityPath(client.ConfigPath(), "muse")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("AGE-SECRET-KEY-PQ-1BROKEN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c := secretKeyCheck(t.Context(), r); c.Status != "warn" || strings.Contains(c.Detail, "BROKEN") {
		t.Fatalf("check = %+v", c)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "AGE-SECRET-KEY-PQ-1BROKEN\n" {
		t.Fatalf("key file = %q, %v", b, err)
	}

	// With TINCAN_RELAY nothing is saved, so doctor does not claim a key.
	t.Setenv("TINCAN_RELAY", m.URL("muse"))
	if r, err = client.NewRelayFor(cfg); err != nil {
		t.Fatal(err)
	}
	if c := secretKeyCheck(t.Context(), r); c.Status != "warn" || !strings.Contains(c.Detail, "TINCAN_RELAY") {
		t.Fatalf("check = %+v", c)
	}
	t.Setenv("TINCAN_RELAY", "")

	// An older relay does not matter to the agent.
	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	useConfig(t, client.Config{Relay: old.URL, Agent: "muse"})
	if _, _, err := connect(); err != nil {
		t.Fatalf("connect to an older relay = %v", err)
	}
}

func TestEnvLines(t *testing.T) {
	env, err := envLines("\n# c\r\nA=1\r\nB=\"x y\"\n")
	if err != nil || !slices.Equal(env, []string{"A=1", `B="x y"`}) {
		t.Fatalf("env = %q, %v", env, err)
	}
	for _, bad := range []string{"", "hunter2", "=x", "export A=1", "A=1\nA\x00=2"} {
		if _, err := envLines(bad); err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Fatalf("%q = %v", bad, err)
		}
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
	x, err := age.GenerateX25519Identity() //nolint:staticcheck // the classic key the relay must refuse
	if err != nil {
		t.Fatal(err)
	}
	// Only a post-quantum key is taken, so no secret goes to a classic one.
	key := newAgeKey(t)
	for _, bad := range []string{"", x.Recipient().String(), x.String(), key[:len(key)-1], key + "\n", strings.ToUpper(key)} {
		if err := client.SetAgeKey(t.Context(), muse, bad); !client.IsStatus(err, 400) {
			t.Fatalf("key %.30q = %v, want 400", bad, err)
		}
		if _, err := ageRecipients([]client.AgeKey{{Agent: "muse", Node: "mac", Key: bad}}); err == nil {
			t.Fatalf("the list took %.30q", bad)
		}
	}
	for _, list := range []client.AgeKeyList{
		{Keys: []client.AgeKey{{Agent: "muse", Node: "mac", Key: key}}},
		{Keys: []client.AgeKey{{Agent: "muse", Key: key}, {Agent: "codex", Key: key}, {Agent: "evil", Key: key}}},
		{Keys: []client.AgeKey{{Agent: "muse", Key: key}, {Agent: "codex", Key: key}, {Agent: "muse", Key: key}}},
	} {
		if err := checkAgeKeyAnswer(list, []string{"muse", "codex"}); err == nil {
			t.Fatalf("accepted %+v", list)
		}
	}
	if out, err := ageRecipients([]client.AgeKey{{Agent: "muse", Key: key}}); err == nil {
		t.Fatalf("a key without a machine was printed: %q", out)
	}
	// A relay's answer cannot add a line to the recipients file.
	if out, err := ageRecipients([]client.AgeKey{{Agent: "muse", Node: "mac\nage1evil", Key: key}}); err == nil {
		t.Fatalf("a name with a newline was printed: %q", out)
	}
}
