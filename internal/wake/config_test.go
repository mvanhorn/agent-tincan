package wake

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

func TestConfigureWebhookRejectsEmptySigningSecret(t *testing.T) {
	p := filepath.Join(t.TempDir(), "wake.json")
	original := `{"openbot":{"method":"webhook","url":"https://old.example/hook"}}`
	if err := os.WriteFile(p, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	w := New(cfg, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(p)
	if err := w.ConfigureWebhook("openbot", "https://new.example/hook", "", false, "", "", true, false); err == nil {
		t.Fatal("accepted an explicitly empty signing secret")
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != original || w.cfg["openbot"].URL != "https://old.example/hook" {
		t.Fatalf("rejected update changed disk or live settings: %q, %v", got, err)
	}
}

func TestConfigureWebhookPersistsAndApplies(t *testing.T) {
	p := filepath.Join(t.TempDir(), "wake.json")
	if err := os.WriteFile(p, []byte(`{"other":{"method":"wait"},"grokbot":{"method":"webhook","url":"https://old.example/hook","hmac_secret":"keep-me","max_per_hour":3}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	w := New(cfg, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(p)
	if err := w.ConfigureWebhook("grokbot", "https://new.example/hook", "private-token", true, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if saved["other"].Method != Wait || saved["grokbot"].HMACSecret != "keep-me" || saved["grokbot"].MaxPerHour != 3 || saved["grokbot"].BearerToken != "private-token" {
		t.Fatalf("lost settings: %#v", saved)
	}
	info, _ := os.Stat(p)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 30 {
				_ = w.WakeMethod("grokbot")
				_ = w.CheckEvery("other")
				_ = w.WakeMethods()
			}
		})
	}
	for range 5 {
		if err := w.ConfigureWebhook("grokbot", "http://localhost:8080/hook", "", false, "", "", false, false); err != nil {
			t.Fatal(err)
		}
	}
	wg.Wait()
	if w.WakeMethod("grokbot") != Webhook || w.target("grokbot").BearerToken != "private-token" {
		t.Fatal("not applied or token lost")
	}
	for _, bad := range []string{"file:///tmp/key", "https://user:secret@example.com", "https://", "https://example.com/#secret"} {
		if err := w.ConfigureWebhook("grokbot", bad, "", false, "", "", false, false); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe URL or error: %v", err)
		}
	}
	before, _ := os.ReadFile(p)
	if err := w.ConfigureWebhook("bad/name", "https://example.com", "", false, "", "", false, false); err == nil {
		t.Fatal("bad name accepted")
	}
	after, _ := os.ReadFile(p)
	if string(before) != string(after) {
		t.Fatal("failed update changed file")
	}
}

func TestConfigureWebhookFailureKeepsLiveConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "wake.json")
	w := New(Config{"agent": {Method: None}}, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(path)
	if err := w.ConfigureWebhook("agent", "https://example.com/hook", "secret-value", true, "", "", false, false); err == nil {
		t.Fatal("missing directory accepted")
	}
	if w.WakeMethod("agent") != None {
		t.Fatal("failed save changed live config")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.ConfigureWebhook("agent", "https://example.com/hook", "secret-value", true, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	if w.WakeMethod("agent") != Webhook {
		t.Fatal("none to webhook not applied")
	}
	if err := w.ConfigureWebhook("agent", "https://example.com/hook", "", true, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil || cfg["agent"].BearerToken != "" {
		t.Fatal("empty token did not clear")
	}
	if err := os.WriteFile(path, []byte("broken secret-value"), 0600); err != nil {
		t.Fatal(err)
	}
	err = w.ConfigureWebhook("agent", "https://example.com/hook", "", false, "", "", false, false)
	if err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("bad error: %v", err)
	}
	if w.WakeMethod("agent") != Webhook {
		t.Fatal("invalid disk config changed runtime")
	}
}

func TestConfigureWebhookChangesActualWakeDestination(t *testing.T) {
	old, newDest := &recorder{}, &recorder{}
	oldServer, newServer := old.server(t), newDest.server(t)
	path := filepath.Join(t.TempDir(), "wake.json")
	cfg := Config{"agent": {Method: Webhook, URL: oldServer.URL}}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	w := New(cfg, nil, Options{Debounce: time.Millisecond})
	defer w.Stop()
	w.SetConfigPath(path)
	if err := w.ConfigureWebhook("agent", newServer.URL+"/updated", "new-token", true, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	w.Queued(t.Context(), envelope.Request{ID: "request", To: "agent", Kind: envelope.KindAsk})
	deadline := time.Now().Add(3 * time.Second)
	for newDest.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if old.count() != 0 || newDest.count() != 1 {
		t.Fatalf("old=%d new=%d", old.count(), newDest.count())
	}
	if newDest.path(0) != "/updated" || newDest.auth[0] != "Bearer new-token" {
		t.Fatal("new settings not used by webhook")
	}
}

func TestConfigureWebhookRequiresReplaceAuthForLiveAuth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake.json")
	w := New(Config{"agent": {Method: Webhook, URL: "https://old.example/hook", BearerToken: "live-secret"}}, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(path)
	err := w.ConfigureWebhook("agent", "https://signal.openbot.run/v1/webhooks/test", "", true, FormatStandardWebhooks, "whsec_M2FzY29tbWVudG9yeS1wYXNzd29yZA==", true, false)
	if err == nil || !strings.Contains(err.Error(), "--replace-auth") {
		t.Fatalf("implicit live auth replacement: %v", err)
	}
	if got := w.target("agent").BearerToken; got != "live-secret" {
		t.Fatalf("live bearer changed: %q", got)
	}
}

func TestConfigureWebhookDoesNotActivateUnrelatedDiskEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake.json")
	startup := Config{
		"mail":    {Method: Email, EmailTo: "old@example.com", AgentMailFrom: "old-inbox", AgentMailKey: "key", IncludeRequests: true},
		"hook":    {Method: Webhook, URL: "https://old.example/hook", BearerToken: "live-token", MaxPerHour: 3},
		"removed": {Method: Wait},
	}
	raw, err := json.Marshal(startup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	w := New(startup, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(path)
	pending, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	mail := pending["mail"]
	mail.EmailTo, mail.AgentMailFrom = "new@example.com", "new-inbox"
	pending["mail"] = mail
	hook := pending["hook"]
	hook.MaxPerHour, hook.BearerToken = 8, "pending-token"
	pending["hook"] = hook
	delete(pending, "removed")
	pending["added"] = Target{Method: Command}
	raw, err = json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := w.ConfigureWebhook("hook", "https://updated.example/hook", "", false, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved["mail"].EmailTo != "new@example.com" || saved["mail"].AgentMailFrom != "new-inbox" || saved["added"].Method != Command || saved["removed"].Method != "" || saved["hook"].BearerToken != "pending-token" {
		t.Fatalf("pending disk edits lost: %#v", saved)
	}
	if w.target("mail").EmailTo != "old@example.com" || w.target("mail").AgentMailFrom != "old-inbox" || w.WakeMethod("removed") != Wait || w.WakeMethod("added") != None {
		t.Fatal("unrelated disk edits activated before restart")
	}
	live := w.target("hook")
	if live.URL != "https://updated.example/hook" || live.BearerToken != "live-token" || live.MaxPerHour != 3 {
		t.Fatalf("unexpected live webhook: %#v", live)
	}
	if err := w.ConfigureWebhook("hook", "https://updated.example/hook", "explicit-token", true, "", "", false, false); err != nil {
		t.Fatal(err)
	}
	saved, err = LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved["hook"].BearerToken != "explicit-token" || w.target("hook").BearerToken != "explicit-token" {
		t.Fatal("explicit token did not update both settings")
	}
}

// WakeFormat reports each target's configured webhook format ("", "openclaw",
// or "standard-webhooks"), and updating an OpenClaw target without passing
// --format keeps its openclaw format while updating URL and bearer token.
func TestWakeFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wake.json")
	initial := Config{
		"generic": {Method: Webhook, URL: "https://generic.example/wake", BearerToken: "gen-tok"},
		"claw":    {Method: Webhook, Format: FormatOpenClaw, URL: "https://claw.example/hooks/agent", BearerToken: "claw-tok"},
		"signed":  {Method: Webhook, Format: FormatStandardWebhooks, URL: "https://signed.example/hook", SigningSecret: "whsec_M2FzY29tbWVudG9yeS1wYXNzd29yZA=="},
		"waiter":  {Method: Wait},
	}
	raw, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	w := New(initial, nil, Options{})
	defer w.Stop()
	w.SetConfigPath(path)

	for agent, want := range map[string]string{
		"generic": FormatGeneric,
		"claw":    FormatOpenClaw,
		"signed":  FormatStandardWebhooks,
		"waiter":  "",
		"unknown": "",
	} {
		if got := w.WakeFormat(agent); got != want {
			t.Errorf("WakeFormat(%q) = %q, want %q", agent, got, want)
		}
	}

	// OpenClaw uses a bearer token: updating URL and token with format=""
	// succeeds and keeps FormatOpenClaw intact.
	if err := w.ConfigureWebhook("claw", "https://claw-new.example/hooks/agent", "claw-tok-2", true, "", "", false, false); err != nil {
		t.Fatalf("updating openclaw webhook failed: %v", err)
	}
	if got := w.WakeFormat("claw"); got != FormatOpenClaw {
		t.Fatalf("WakeFormat(claw) after update = %q, want %q", got, FormatOpenClaw)
	}
	if got := w.target("claw"); got.URL != "https://claw-new.example/hooks/agent" || got.BearerToken != "claw-tok-2" {
		t.Fatalf("updated openclaw target = %+v", got)
	}
	// Passing format="openclaw" explicitly is rejected by ConfigureWebhook,
	// so UI/CLI guidance must not suggest --format openclaw.
	if err := w.ConfigureWebhook("claw", "https://claw-new.example/hooks/agent", "claw-tok-2", true, FormatOpenClaw, "", false, false); err == nil {
		t.Fatal("ConfigureWebhook accepted format=openclaw, want unsupported error")
	}
}
