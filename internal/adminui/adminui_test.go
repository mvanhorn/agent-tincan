package adminui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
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
	if strings.Contains(body, "--format openclaw") || strings.Contains(body, "signedWebhookFormat") {
		t.Error("app.js suggests an unsupported --format flag or references removed signedWebhookFormat")
	}
}

// Execute app.js in a minimal DOM harness under Node to catch ReferenceErrors
// and verify agent list rendering across wake formats (none, generic webhook,
// openclaw, and standard-webhooks).
func TestPageRendersAgentList(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := get(t, Prefix+"app.js").Body.String()
	harness := `
const fs = require("fs");
const vm = require("vm");
const script = fs.readFileSync(0, "utf8");

function makeEl(tag, id) {
  const attrs = {};
  const node = {
    tagName: String(tag || "div").toUpperCase(),
    id: id || "",
    className: "",
    textContent: "",
    value: "",
    type: "",
    htmlFor: "",
    checked: false,
    disabled: false,
    hidden: false,
    open: false,
    dataset: {},
    children: [],
    listeners: {},
    setAttribute(k, v) { attrs[k] = String(v); if (k === "id") this.id = String(v); },
    getAttribute(k) { return attrs[k]; },
    addEventListener(ev, fn) { (this.listeners[ev] ||= []).push(fn); },
    append(...items) {
      for (const it of items) {
        if (it !== null && it !== undefined) this.children.push(it);
      }
    },
    replaceChildren(...items) { this.children = []; this.append(...items); },
    querySelectorAll() { return []; },
    querySelector() { return null; },
    focus() {},
  };
  return node;
}

const byId = new Map();
const document = {
  hidden: false,
  getElementById(id) {
    if (!byId.has(id)) byId.set(id, makeEl("div", id));
    return byId.get(id);
  },
  createElement(tag) { return makeEl(tag, ""); },
  addEventListener() {},
};

const agentsPayload = {
  relay_version: "0.36.0",
  admin_tag: "tag:tincan-admin",
  agents: [
    { name: "plain", kind: "claude", wake: "none" },
    { name: "generic", kind: "generic", wake: "webhook", wake_format: "" },
    { name: "claw", kind: "openclaw", wake: "webhook", wake_format: "openclaw" },
    { name: "signed", kind: "generic", wake: "webhook", wake_format: "standard-webhooks" },
  ],
};

function findAll(node, pred, out = []) {
  if (!node || typeof node !== "object") return out;
  if (pred(node)) out.push(node);
  for (const ch of (node.children || [])) findAll(ch, pred, out);
  return out;
}

function collectText(node) {
  if (!node) return "";
  if (typeof node === "string") return node;
  return [node.textContent || "", ...(node.children || []).map(collectText)].join("\n");
}

const sandbox = {
  document,
  window: { confirm: () => true, location: { origin: "http://relay.test" } },
  navigator: { clipboard: { writeText: async () => {} } },
  AbortController,
  URL,
  setTimeout: () => 0,
  clearTimeout: () => {},
  fetch: async (path) => {
    const body = path === "/v1/agents" ? agentsPayload
      : path === "/v1/admin/urls" ? { relay_urls: ["http://relay.test"] }
      : path === "/v1/admin/kinds" ? { kinds: ["claude", "generic", "openclaw"] }
      : {};
    return { status: 200, ok: true, json: async () => body, text: async () => JSON.stringify(body) };
  },
  console,
};

vm.runInNewContext(script, sandbox, { filename: "app.js" });

setImmediate(async () => {
  await new Promise((r) => setTimeout(r, 20));
  const conn = document.getElementById("conn").textContent;
  const banner = document.getElementById("banner");
  if (conn !== "Connected" || !banner.hidden) {
    console.error("render failed:", { conn, bannerHidden: banner.hidden, bannerText: banner.textContent });
    process.exit(1);
  }
  const list = document.getElementById("agents-list");
  const detailsByAgent = new Map();
  for (const d of findAll(list, (n) => n.tagName === "LI" && n.dataset && n.dataset.agent)) {
    detailsByAgent.set(d.dataset.agent, d);
  }
  for (const name of ["plain", "generic", "claw", "signed"]) {
    if (!detailsByAgent.has(name)) {
      console.error("missing rendered agent:", name);
      process.exit(1);
    }
  }
  for (const name of ["plain", "generic", "claw"]) {
    const inputs = findAll(detailsByAgent.get(name), (n) => n.id === "webhook-" + name);
    if (inputs.length !== 1) {
      console.error("expected editable webhook input for", name);
      process.exit(1);
    }
  }
  const genericText = collectText(detailsByAgent.get("generic"));
  if (!genericText.includes("Clear saved bearer token")) {
    console.error("generic webhook missing clear option");
    process.exit(1);
  }
  const clawText = collectText(detailsByAgent.get("claw"));
  if (clawText.includes("Clear saved bearer token") || clawText.includes("--format openclaw")) {
    console.error("openclaw webhook rendered forbidden clear/format text:", clawText);
    process.exit(1);
  }
  const signedDetails = detailsByAgent.get("signed");
  if (findAll(signedDetails, (n) => n.id === "webhook-signed").length !== 0) {
    console.error("standard-webhooks should not render bearer webhook input");
    process.exit(1);
  }
  const signedText = collectText(signedDetails);
  if (!signedText.includes("--format standard-webhooks")) {
    console.error("standard-webhooks missing CLI hint:", signedText);
    process.exit(1);
  }
});
`
	cmd := exec.Command(nodePath, "-e", harness)
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("app.js renderer test failed: %v\n%s", err, out)
	}
}
