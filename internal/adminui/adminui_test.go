package adminui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

// Every file is served under Prefix with its type, the page's CSP and no
// sniffing; anything else is 404.
func TestHandlerServesTheFiles(t *testing.T) {
	want := map[string]string{
		Prefix:               "text/html",
		Prefix + "app.js":    "text/javascript",
		Prefix + "style.css": "text/css",
	}
	for p, ctype := range want {
		w := get(t, p)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), ctype) {
			t.Errorf("GET %s: %d %q, want 200 %s", p, w.Code, w.Header().Get("Content-Type"), ctype)
		}
		if w.Header().Get("Content-Security-Policy") != CSP || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("GET %s headers: %v", p, w.Header())
		}
	}
	for _, p := range []string{Prefix + "missing.js", Prefix + "icons", "/elsewhere/app.js"} {
		if w := get(t, p); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, w.Code)
		}
	}
}

// The CSP allows only the page's own script, styles and fetches, and no
// framing.
func TestCSP(t *testing.T) {
	for _, d := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "form-action 'none'", "base-uri 'none'"} {
		if !strings.Contains(CSP, d) {
			t.Errorf("CSP lacks %q", d)
		}
	}
	for _, bad := range []string{"unsafe-inline", "unsafe-eval", "data:", "http:", "https:"} {
		if strings.Contains(CSP, bad) {
			t.Errorf("CSP allows %q", bad)
		}
	}
}

// The page loads its data from the relay's existing admin routes.
func TestPageReadsAdminRoutes(t *testing.T) {
	w := get(t, Prefix+"app.js")
	body := w.Body.String()
	for _, route := range []string{"/v1/agents", "/v1/admin/urls", "/v1/admin/kinds", "/v1/admin/peers", "/v1/admin/invite", "/v1/admin/remove"} {
		if !strings.Contains(body, route) {
			t.Errorf("page does not read %s", route)
		}
	}
}

// The device list loads the tailnet peers on demand, with a filter and
// per-device invite pre-fill.
func TestPageListsTailnetDevices(t *testing.T) {
	w := get(t, Prefix+"app.js")
	body := w.Body.String()
	for _, key := range []string{"devices-list", "devices-filter", "devices-toggle", "Invite "} {
		if !strings.Contains(body, key) {
			t.Errorf("page does not show %q", key)
		}
	}
}

// The roster section shows each agent's machine verdict from the new
// roster fields, and names the relay's admin tag when one is set.
func TestPageShowsAdminVerdict(t *testing.T) {
	w := get(t, Prefix+"app.js")
	body := w.Body.String()
	for _, key := range []string{"node_admin", "node_tags", "node_name", "admin_tag"} {
		if !strings.Contains(body, key) {
			t.Errorf("page does not show %s", key)
		}
	}
}

// A lookup the relay could not make renders as unknown, never "no"; a
// saved bearer token requires explicit keep/replace/clear and never silently
// follows a changed webhook URL; and both lists refresh without losing edits.
func TestPageUnknownVerdictTokenClearAndRefresh(t *testing.T) {
	w := get(t, Prefix+"app.js")
	body := w.Body.String()
	for _, key := range []string{
		"unknown - the relay could not check",
		"(last known)",
		"Clear saved bearer token",
		"Keep saved bearer token for this URL",
		"Replace with a new bearer token",
		"captureAgentDrafts",
		"manualRefresh",
		"visibilitychange",
		"agents-refresh",
		"devices-refresh",
	} {
		if !strings.Contains(body, key) {
			t.Errorf("page does not show %q", key)
		}
	}
	html := get(t, Prefix).Body.String()
	for _, id := range []string{`id="refresh"`, `id="agents-refresh"`, `id="devices-refresh"`, `id="invite-url-note"`} {
		if !strings.Contains(html, id) {
			t.Errorf("page lacks %s", id)
		}
	}
}

// A rename after joining shows the live machine name and labels the saved
// one as last known; the printed join command never guesses a relay URL;
// new-only invites send strict_new; and tag advice explains guest and
// --admin-login limits.
func TestPageShowsLiveNameAndInviteAddress(t *testing.T) {
	w := get(t, Prefix+"app.js")
	body := w.Body.String()
	for _, key := range []string{
		"node_live_name",
		"node_live_user",
		"last known as",
		"relayURLForInvite",
		"loadRelayURLs",
		"lastInvite",
		"strict_new",
		"machineCarriesGuest",
		"--admin-login",
	} {
		if !strings.Contains(body, key) {
			t.Errorf("page does not show %q", key)
		}
	}
	if strings.Contains(body, "http://tincan-relay") {
		t.Error("app.js still guesses http://tincan-relay instead of waiting for or omitting unknown relay URLs")
	}
}

// The console script never uses HTML or code-execution sinks, so relay data
// reaches the DOM only through textContent or element attributes.
func TestPageNoUnsafeHTMLSinks(t *testing.T) {
	body := get(t, Prefix+"app.js").Body.String()
	for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"} {
		if strings.Contains(body, sink) {
			t.Errorf("app.js contains forbidden sink %q", sink)
		}
	}
}

// Generic and OpenClaw webhooks stay editable in the console; signed
// standard-webhooks are guarded with a valid CLI command, and no advice
// ever suggests the unsupported --format openclaw flag.
func TestPageWebhookFormatGuard(t *testing.T) {
	body := get(t, Prefix+"app.js").Body.String()
	for _, want := range []string{
		`wakeFormat === "openclaw"`,
		`wakeFormat === "standard-webhooks"`,
		`unsupportedWakeFormat = wakeFormat !== "" && !isOpenClaw`,
		"--webhook <url> --format standard-webhooks --signing-secret-stdin",
		"--webhook <url> --bearer-token-stdin",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("app.js lacks %q", want)
		}
	}
	if strings.Contains(body, "--format openclaw") || strings.Contains(body, "--format \" + signedWebhookFormat") {
		t.Error("app.js suggests an unsupported --format flag")
	}
}
