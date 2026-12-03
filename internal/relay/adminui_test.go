package relay_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/identity"
	"github.com/mvanhorn/agent-tincan/internal/identity/identitytest"
	"github.com/mvanhorn/agent-tincan/internal/onboard"
	"github.com/mvanhorn/agent-tincan/internal/policy"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/store"
	"github.com/mvanhorn/agent-tincan/internal/testrelay"
	"github.com/mvanhorn/agent-tincan/internal/wake"
)

// adminSetupRoutes are the page, its files, and the data the setup
// console reads. /v1/agents is read by joined agents too, so it is
// covered separately below.
var adminSetupRoutes = []string{"/admin/", "/admin/app.js", "/admin/style.css", "/v1/admin/urls", "/v1/admin/kinds", "/v1/admin/peers"}

// An admin device loads the setup console and its data; a joined agent and
// a stranger get 403 on every route, static files included.
func TestAdminPageAdminOnly(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	admin := hardened(t, m, "admin")
	code, body, hdr := browserCall(t, "GET", admin, "/admin/", "127.0.0.1", "", map[string]string{"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate"})
	if code != http.StatusOK || !strings.Contains(body, "<html") {
		t.Fatalf("admin opening /admin/: %d %.200s", code, body)
	}
	csp := hdr.Get("Content-Security-Policy")
	for _, d := range []string{"script-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "default-src 'none'"} {
		if !strings.Contains(csp, d) {
			t.Errorf("page CSP %q lacks %q", csp, d)
		}
	}
	for _, p := range adminSetupRoutes {
		if code, body, _ := browserCall(t, "GET", admin, p, "127.0.0.1", "", sameSite); code != http.StatusOK {
			t.Errorf("admin GET %s: %d %.200s", p, code, body)
		}
	}
	if code, _, _ := browserCall(t, "GET", admin, "/admin/nope.js", "127.0.0.1", "", sameSite); code != http.StatusNotFound {
		t.Errorf("missing static file: %d, want 404", code)
	}

	for who, base := range map[string]string{"joined agent": hardened(t, m, "grokbot"), "stranger": hardened(t, m, "stranger")} {
		for _, p := range adminSetupRoutes {
			if code, _, _ := browserCall(t, "GET", base, p, "127.0.0.1", "", sameSite); code != http.StatusForbidden {
				t.Errorf("%s GET %s: %d, want 403", who, p, code)
			}
		}
		if code, _, _ := browserCall(t, "GET", base, "/admin/", "127.0.0.1", "", map[string]string{"Sec-Fetch-Site": "none"}); code != http.StatusForbidden {
			t.Errorf("%s opening /admin/: %d, want 403", who, code)
		}
	}
	// The roster stays readable to joined agents; strangers get nothing.
	if code, _, _ := browserCall(t, "GET", hardened(t, m, "grokbot"), "/v1/agents", "127.0.0.1", "", sameSite); code != http.StatusOK {
		t.Errorf("joined agent GET /v1/agents: %d, want 200", code)
	}
	if code, _, _ := browserCall(t, "GET", hardened(t, m, "stranger"), "/v1/agents", "127.0.0.1", "", sameSite); code != http.StatusForbidden {
		t.Errorf("stranger GET /v1/agents: %d, want 403", code)
	}
}

// The kinds listing matches the kinds the relay accepts on invite, so the
// console's dropdown never drifts from the server.
func TestAdminKindsMatchInvite(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "GET", admin, "/v1/admin/kinds", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("kinds: %d %s", code, body)
	}
	var out struct {
		Kinds []string `json:"kinds"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Kinds, ",") != strings.Join(onboard.Kinds, ",") {
		t.Errorf("kinds %q, want onboard.Kinds %q", out.Kinds, onboard.Kinds)
	}
}

// The roster carries each agent's live admin verdict: the tagged machine
// is admin by tag, an agent joined on the admin machine by name, and the
// rest are not; the relay's admin tag rides alongside the roster.
func TestAdminVerdictOnRoster(t *testing.T) {
	const tag = "tag:tincan-admin"
	m := testrelay.NewWithAdminTag(t, relay.Config{}, tag)
	m.Who.Set(m.Addr("grokbot"), identity.Node{ID: "nGROK", Name: "grok-bot", User: testrelay.Login, Tags: []string{tag}})
	m.JoinOnMachineOf(t, "admin", "laptop-agent")
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "GET", admin, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("agents: %d %s", code, body)
	}
	var out struct {
		Agents   []client.AgentInfo `json:"agents"`
		AdminTag string             `json:"admin_tag"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.AdminTag != tag {
		t.Errorf("admin_tag: %q, want %q", out.AdminTag, tag)
	}
	byName := map[string]client.AgentInfo{}
	for _, a := range out.Agents {
		byName[a.Name] = a
	}
	adminStr := func(b *bool) string {
		if b == nil {
			return "unknown"
		}
		if *b {
			return "true"
		}
		return "false"
	}
	if got := byName["grokbot"]; got.NodeAdmin == nil || !*got.NodeAdmin || len(got.NodeTags) != 1 || got.NodeTags[0] != tag {
		t.Errorf("grokbot: admin=%s tags=%q, want admin with the tag", adminStr(got.NodeAdmin), got.NodeTags)
	}
	if got := byName["laptop-agent"]; got.NodeAdmin == nil || !*got.NodeAdmin || got.NodeName != "macbook-pro-44" {
		t.Errorf("laptop-agent: admin=%s node=%q, want admin by machine name", adminStr(got.NodeAdmin), got.NodeName)
	}
	// muse's machine answers the check and is not an admin: an explicit
	// false, distinct from a lookup failure, which omits the field.
	if got := byName["muse"]; got.NodeAdmin == nil || *got.NodeAdmin {
		t.Errorf("muse: admin=%s, want an explicit false", adminStr(got.NodeAdmin))
	}
}

// A rename after joining shows the live machine name: the roster carries
// it alongside the saved name, so the console tells the owner to tag the
// name Tailscale shows now.
func TestAdminVerdictShowsLiveNameAfterRename(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	m.Who.Set(m.Addr("grokbot"), identity.Node{ID: "nGROK", Name: "grok-box", User: "someone-else@example.com", Tags: []string{"tag:agent"}})
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "GET", admin, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("agents: %d %s", code, body)
	}
	var out struct {
		Agents []client.AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]client.AgentInfo{}
	for _, a := range out.Agents {
		byName[a.Name] = a
	}
	got := byName["grokbot"]
	if got.NodeName != "grok-bot" || got.NodeLiveName != "grok-box" {
		t.Errorf("grokbot: saved=%q live=%q, want saved grok-bot and live grok-box", got.NodeName, got.NodeLiveName)
	}
	if got.NodeUser != testrelay.Login || got.NodeLiveUser == nil || *got.NodeLiveUser != "someone-else@example.com" {
		t.Errorf("grokbot: saved owner=%q live owner=%v", got.NodeUser, got.NodeLiveUser)
	}

	// Re-authenticating with a tagged auth key clears the owning user:
	// NodeLiveUser must be sent as "" (non-nil) so the UI does not show the
	// old saved owner as live.
	m.Who.Set(m.Addr("grokbot"), identity.Node{ID: "nGROK", Name: "grok-box", User: "", Tags: []string{"tag:agent"}})
	// Removing muse from the tailnet causes its lookup to miss: NodeAdmin
	// must be omitted (nil) so the UI shows "unknown" rather than "no".
	m.Who.Remove(m.Addr("muse"))
	code, body, _ = browserCall(t, "GET", admin, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("agents (re-auth/missing): %d %s", code, body)
	}
	var out2 struct {
		Agents []client.AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &out2); err != nil {
		t.Fatal(err)
	}
	byName = map[string]client.AgentInfo{}
	for _, a := range out2.Agents {
		byName[a.Name] = a
	}
	if got := byName["grokbot"]; got.NodeLiveUser == nil || *got.NodeLiveUser != "" {
		t.Errorf("grokbot after tagged re-auth: NodeLiveUser=%v, want pointer to empty string", got.NodeLiveUser)
	}
	if got := byName["muse"]; got.NodeAdmin != nil {
		t.Errorf("muse missing from tailnet: NodeAdmin=%v, want nil (unknown)", *got.NodeAdmin)
	}
}

// The peer list names every tailnet node with its live tags and online
// state, for admin eyes only.
func TestAdminPeersListsTailnet(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	m.Who.Set(m.Addr("grokbot"), identity.Node{ID: "nGROK", Name: "grok-bot", User: testrelay.Login, Tags: []string{"tag:agent"}})
	m.Who.SetOnline("nGROK", true)
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "GET", admin, "/v1/admin/peers", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("peers: %d %s", code, body)
	}
	var out struct {
		Peers []struct {
			ID     string   `json:"id"`
			Name   string   `json:"name"`
			Tags   []string `json:"tags"`
			User   string   `json:"user"`
			Online bool     `json:"online"`
			Self   bool     `json:"self"`
		} `json:"peers"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, p := range out.Peers {
		byName[p.Name] = i
	}
	grok, ok := byName["grok-bot"]
	if !ok {
		t.Fatalf("peers: %v, want grok-bot", out.Peers)
	}
	if !out.Peers[grok].Online || len(out.Peers[grok].Tags) != 1 || out.Peers[grok].Tags[0] != "tag:agent" {
		t.Errorf("grok-bot: %+v, want online with the agent tag", out.Peers[grok])
	}
	if _, ok := byName["macbook-pro-44"]; !ok {
		t.Errorf("peers: %v, want the admin machine", out.Peers)
	}
	for who, base := range map[string]string{"joined agent": hardened(t, m, "grokbot"), "stranger": hardened(t, m, "stranger")} {
		if code, _, _ := browserCall(t, "GET", base, "/v1/admin/peers", "127.0.0.1", "", sameSite); code != http.StatusForbidden {
			t.Errorf("%s GET /v1/admin/peers: %d, want 403", who, code)
		}
	}
}

// The console's add-agent flow: mint an invite from the page's own
// requests, then join with the printed code.
func TestAdminInviteJoinFlow(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "POST", admin, "/v1/admin/invite", "127.0.0.1", `{"name":"newguy","kind":"codex","new_only":true}`, browserJSON)
	if code != http.StatusOK {
		t.Fatalf("invite: %d %s", code, body)
	}
	var inv struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Name != "newguy" || inv.Kind != "codex" || inv.Code == "" {
		t.Fatalf("invite: %+v, want name newguy kind codex and a code", inv)
	}
	stranger := hardened(t, m, "stranger")
	code, body, _ = browserCall(t, "POST", stranger, "/v1/join", "127.0.0.1", `{"code":"`+inv.Code+`"}`, browserJSON)
	if code != http.StatusOK {
		t.Fatalf("join: %d %s", code, body)
	}
}

// strict_new rejects every already-joined name, including one bound to the
// admin's own device, without changing existing new_only callers; removing
// the agent frees the name for strict_new.
func TestAdminInviteStrictNewRejectsOwnMachine(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	m.JoinOnMachineOf(t, "admin", "laptop-agent")
	admin := hardened(t, m, "admin")

	// Existing new_only callers (phone page) still allow re-inviting own device.
	if code, body, _ := browserCall(t, "POST", admin, "/v1/admin/invite", "127.0.0.1", `{"name":"laptop-agent","new_only":true}`, browserJSON); code != http.StatusOK {
		t.Fatalf("new_only on own machine: %d %s, want 200", code, body)
	}
	// Console's strict_new rejects even an agent on the admin's own machine.
	if code, body, _ := browserCall(t, "POST", admin, "/v1/admin/invite", "127.0.0.1", `{"name":"laptop-agent","new_only":true,"strict_new":true}`, browserJSON); code != http.StatusConflict {
		t.Fatalf("strict_new on own machine: %d %s, want 409", code, body)
	}
	// Removing the agent frees the name for strict_new.
	if code, body, _ := browserCall(t, "POST", admin, "/v1/admin/remove", "127.0.0.1", `{"name":"laptop-agent"}`, browserJSON); code != http.StatusOK {
		t.Fatalf("remove: %d %s", code, body)
	}
	if code, body, _ := browserCall(t, "POST", admin, "/v1/admin/invite", "127.0.0.1", `{"name":"laptop-agent","new_only":true,"strict_new":true}`, browserJSON); code != http.StatusOK {
		t.Fatalf("strict_new after remove: %d %s, want 200", code, body)
	}
}

type blockingPeerResolver struct {
	*identitytest.Resolver
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (b *blockingPeerResolver) Peers(ctx context.Context) ([]identity.Peer, error) {
	if b.calls.Add(1) == 1 && b.entered != nil {
		close(b.entered)
		<-b.release
	}
	return b.Resolver.Peers(ctx)
}

// An admin roster read fetches the Tailscale peer list once before taking
// s.mu, so slow Tailscale status calls never stall concurrent agent traffic.
func TestRosterFetchesPeersOnceWithoutStallingTraffic(t *testing.T) {
	st, err := store.OpenTestFixture()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	base := identitytest.New(map[string]identity.Node{
		"100.0.0.1:1": testrelay.TailnetNode("nMAC", "macbook-pro-44", testrelay.Login),
		"100.0.0.2:1": testrelay.TailnetNode("nGROK", "grok-bot", testrelay.Login),
		"100.0.0.3:1": testrelay.TailnetNode("nINST", "instinct", testrelay.Login),
		"100.0.0.4:1": testrelay.TailnetNode("nMUSE", "muse", testrelay.Login),
	})
	who := &blockingPeerResolver{
		Resolver: base,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	dir := identity.NewDirectory(st, identity.WithVirtual(who), identity.Config{Admins: []string{"macbook-pro-44"}})
	srv := relay.New(dir, st, relay.Config{TaskBriefing: "off"})
	srv.SetPreparer(policy.New(st, policy.Config{}))
	h := srv.Handler()

	// Join three agents.
	for name, addr := range map[string]string{"grokbot": "100.0.0.2:1", "instinct": "100.0.0.3:1", "muse": "100.0.0.4:1"} {
		code, err := dir.Invite(t.Context(), "100.0.0.1:1", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dir.Join(t.Context(), addr, code); err != nil {
			t.Fatal(err)
		}
	}

	// Start admin roster request; it will block inside Peers().
	rosterDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest("GET", "/v1/agents", nil)
		req.RemoteAddr = "100.0.0.1:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		rosterDone <- w.Code
	}()

	select {
	case <-who.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("roster never called Peers")
	}

	// While Peers() is blocked, an unrelated agent request needing s.mu
	// (GET /v1/poll?hold=0) must complete immediately.
	pollDone := make(chan int, 1)
	go func() {
		req := httptest.NewRequest("GET", "/v1/poll?hold=0", nil)
		req.RemoteAddr = "100.0.0.2:1"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		pollDone <- w.Code
	}()
	select {
	case code := <-pollDone:
		if code != http.StatusNoContent && code != http.StatusOK {
			close(who.release)
			<-rosterDone
			t.Fatalf("concurrent agent poll: %d, want 204 or 200", code)
		}
	case <-time.After(2 * time.Second):
		close(who.release)
		<-rosterDone
		t.Fatal("agent traffic stalled while admin roster fetched Tailscale peers")
	}

	close(who.release)
	if code := <-rosterDone; code != http.StatusOK {
		t.Fatalf("admin roster: %d, want 200", code)
	}
	if got := who.calls.Load(); got != 1 {
		t.Fatalf("Peers called %d times for 3 agents, want 1", got)
	}
}

// An admin roster read includes each webhook agent's configured wake_format
// (empty for generic webhooks, "openclaw" for OpenClaw, "standard-webhooks"
// for signed webhooks), ordinary joined agents never receive wake_format,
// and both generic and OpenClaw webhooks remain editable via the admin
// wake-config endpoint.
func TestRosterWakeFormatAdminOnly(t *testing.T) {
	m := testrelay.New(t, relay.Config{})
	cfgPath := filepath.Join(t.TempDir(), "wake.json")
	cfg := wake.Config{
		"grokbot":  {Method: wake.Webhook, URL: "https://generic.example/wake", BearerToken: "gen-tok"},
		"instinct": {Method: wake.Webhook, Format: wake.FormatOpenClaw, URL: "https://claw.example/hooks/agent", BearerToken: "claw-tok"},
		"muse":     {Method: wake.Webhook, Format: wake.FormatStandardWebhooks, URL: "https://signed.example/hook", SigningSecret: "whsec_M2FzY29tbWVudG9yeS1wYXNzd29yZA=="},
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	w := wake.New(cfg, nil, wake.Options{})
	t.Cleanup(w.Stop)
	w.SetConfigPath(cfgPath)
	m.Server.SetWakeNamer(w)
	m.Server.SetWakeSettings(w)

	// Admin caller sees wake_format for each webhook agent.
	admin := hardened(t, m, "admin")
	code, body, _ := browserCall(t, "GET", admin, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("admin agents: %d %s", code, body)
	}
	var adminOut struct {
		Agents []client.AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &adminOut); err != nil {
		t.Fatal(err)
	}
	byName := map[string]client.AgentInfo{}
	for _, a := range adminOut.Agents {
		byName[a.Name] = a
	}
	for name, wantFmt := range map[string]string{
		"grokbot":  wake.FormatGeneric,
		"instinct": wake.FormatOpenClaw,
		"muse":     wake.FormatStandardWebhooks,
	} {
		got := byName[name]
		if got.Wake != wake.Webhook || got.WakeFormat != wantFmt {
			t.Errorf("admin roster %s: wake=%q wake_format=%q, want webhook / %q", name, got.Wake, got.WakeFormat, wantFmt)
		}
	}

	// Ordinary non-admin agent caller never receives wake_format.
	agentBase := hardened(t, m, "grokbot")
	code, body, _ = browserCall(t, "GET", agentBase, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("agent roster: %d %s", code, body)
	}
	if strings.Contains(body, "wake_format") || strings.Contains(body, "standard-webhooks") || strings.Contains(body, "openclaw") {
		t.Fatalf("non-admin roster leaked wake_format: %s", body)
	}

	// Both generic and OpenClaw webhooks remain editable via the admin
	// bearer-token wake-config API without passing format.
	for name, payload := range map[string]string{
		"grokbot":  `{"webhook":"https://generic-new.example/wake","bearer_token":""}`,
		"instinct": `{"webhook":"https://claw-new.example/hooks/agent","bearer_token":"new-claw-tok"}`,
	} {
		if code, respBody, _ := browserCall(t, "PUT", admin, "/v1/admin/wake-config/"+name, "127.0.0.1", payload, browserJSON); code != http.StatusOK {
			t.Fatalf("updating %s webhook: %d %s, want 200", name, code, respBody)
		}
	}
	if got := w.WakeFormat("grokbot"); got != wake.FormatGeneric {
		t.Errorf("grokbot format after edit = %q, want empty", got)
	}
	if got := w.WakeFormat("instinct"); got != wake.FormatOpenClaw {
		t.Errorf("instinct format after edit = %q, want %q", got, wake.FormatOpenClaw)
	}

	// Also verify fallback lookup via s.wake alone when wakeSettings is nil.
	m.Server.SetWakeSettings(nil)
	code, body, _ = browserCall(t, "GET", admin, "/v1/agents", "127.0.0.1", "", sameSite)
	if code != http.StatusOK {
		t.Fatalf("admin agents (wake-only): %d %s", code, body)
	}
	var fallbackOut struct {
		Agents []client.AgentInfo `json:"agents"`
	}
	if err := json.Unmarshal([]byte(body), &fallbackOut); err != nil {
		t.Fatal(err)
	}
	for _, a := range fallbackOut.Agents {
		if a.Name == "muse" && a.WakeFormat != wake.FormatStandardWebhooks {
			t.Errorf("wake-only fallback muse wake_format = %q, want %q", a.WakeFormat, wake.FormatStandardWebhooks)
		}
	}
}
