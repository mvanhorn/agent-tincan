package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/wake"
	"github.com/mvanhorn/agent-tincan/internal/webhooksign"
)

func TestWakeSettingsAdminOnlyAndLive(t *testing.T) {
	h := newHarness(t, Config{})
	p := filepath.Join(t.TempDir(), "wake.json")
	w := wake.New(wake.Config{}, nil, wake.Options{})
	defer w.Stop()
	w.SetConfigPath(p)
	h.srv.SetWakeSettings(w)
	h.srv.SetWakeNamer(w)
	body := `{"webhook":"https://example.com/private-hook","bearer_token":"private-token"}`
	h.do(grokAddr, "PUT", "/v1/admin/wake-config/grokbot", body, http.StatusForbidden, nil)
	h.do(grokAddr, "GET", "/v1/admin/wake-config", "", http.StatusForbidden, nil)
	h.do(macAddr, "PUT", "/v1/admin/wake-config/missing", body, http.StatusNotFound, nil)
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", body, http.StatusOK, nil)
	var methods map[string]string
	h.do(macAddr, "GET", "/v1/admin/wake-config", "", http.StatusOK, &methods)
	if methods["grokbot"] != "webhook" || w.WakeMethod("grokbot") != "webhook" {
		t.Fatal(methods)
	}
	raw, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(raw), "private-token") {
		t.Fatalf("not persisted: %v", err)
	}
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", `{"webhook":"file:///private-token"}`, http.StatusBadRequest, nil)
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", `{"webhook":`, http.StatusBadRequest, nil)
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", `{"webhook":"https://example.com","unknown":"private-token"}`, http.StatusBadRequest, nil)
}

func TestWakeSettingsConfiguresOpenBotWithoutRestart(t *testing.T) {
	h := newHarness(t, Config{})
	const secret = "whsec_M2FzY29tbWVudG9yeS1wYXNzd29yZA=="
	type delivery struct {
		header http.Header
		body   []byte
		err    error
	}
	deliveries := make(chan delivery, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		select {
		case deliveries <- delivery{r.Header.Clone(), body, err}:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer hook.Close()
	p := filepath.Join(t.TempDir(), "wake.json")
	if err := os.WriteFile(p, []byte(`{"other":{"method":"wait"},"grokbot":{"method":"webhook","url":"https://old.example/hook","hmac_secret":"keep-me","max_per_hour":3}}`), 0600); err != nil {
		t.Fatal(err)
	}
	w := wake.New(wake.Config{}, nil, wake.Options{Debounce: time.Millisecond, Queued: h.srv.QueuedCount})
	defer w.Stop()
	w.SetConfigPath(p)
	h.srv.SetWakeSettings(w)
	h.srv.SetWakeNamer(w)
	h.srv.SetEvents(w)
	body := `{"webhook":"` + hook.URL + `","format":"standard-webhooks","signing_secret":"` + secret + `","replace_auth":true}`
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", body, http.StatusOK, nil)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]wake.Target
	if err := json.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	target := config["grokbot"]
	if w.WakeMethod("grokbot") != "webhook" {
		t.Fatal("new signed wake not applied")
	}
	if target.Format != wake.FormatStandardWebhooks || target.SigningSecret == "" || target.MaxPerHour != 3 || target.HMACSecret != "" {
		t.Fatal(target)
	}
	if config["other"].Method != "wait" || config["grokbot"].MaxPerHour != 3 || config["grokbot"].HMACSecret != "" {
		t.Fatalf("lost existing settings: %#v", config)
	}
	h.do(instinctAddr, "POST", "/v1/send", `{"to":"grokbot","body":"hello"}`, http.StatusCreated, nil)
	select {
	case got := <-deliveries:
		id := got.header.Get("webhook-id")
		ts, err := strconv.ParseInt(got.header.Get("webhook-timestamp"), 10, 64)
		if got.err != nil || err != nil || id == "" || !webhooksign.Verify(secret, id, ts, got.body, got.header.Get("webhook-signature")) {
			t.Fatal("running relay did not send a valid Standard Webhooks signature")
		}
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(got.body, &event); err != nil || event.Type != "tincan.request" {
			t.Fatalf("unexpected wake payload: %s (%v)", got.body, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no webhook delivered after live configuration")
	}
}

func TestWakeSettingsRejectsImplicitAuthReplacement(t *testing.T) {
	h := newHarness(t, Config{})
	p := filepath.Join(t.TempDir(), "wake.json")
	before := `{"grokbot":{"method":"webhook","url":"https://old.example/hook","hmac_secret":"keep-me"}}`
	if err := os.WriteFile(p, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	w := wake.New(wake.Config{}, nil, wake.Options{})
	defer w.Stop()
	w.SetConfigPath(p)
	h.srv.SetWakeSettings(w)
	body := `{"webhook":"https://signal.openbot.run/v1/webhooks/test","format":"standard-webhooks","signing_secret":"whsec_M2FzY29tbWVudG9yeS1wYXNzd29yZA=="}`
	h.do(macAddr, "PUT", "/v1/admin/wake-config/grokbot", body, http.StatusBadRequest, nil)
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != before {
		t.Fatalf("implicit replacement changed config: %s", raw)
	}
}
