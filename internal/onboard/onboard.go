// Package onboard builds the Agent Tincan onboarding kit: a standing prompt for
// the operator role, a block for every agent on the roster, and recipes for
// adding agents and hosting the relay. It is a pure function of its inputs.
// The roster it reads carries only names, wake method names and kinds, so the
// kit can never contain wake secrets.
package onboard

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/template"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var tmpl = template.Must(template.New("onboard").Funcs(template.FuncMap{
	"join":      strings.Join,
	"isWebKind": isWebKind,
}).ParseFS(templateFS, "templates/*.tmpl"))

// Kinds an agent block or recipe can be tailored to.
const (
	KindVMWebhook     = "vm-webhook"
	KindE2BEmail      = "e2b-email"
	KindProxySandbox  = "proxy-sandbox"
	KindManusCue      = "manus-cue"
	KindClaudeCode    = "claude-code"
	KindChatGPT       = "chatgpt"
	KindSesame        = "sesame"
	KindOpenBot       = "openbot"
	KindHermes        = "hermes"
	KindOpenClaw      = "openclaw"
	KindCodex         = "codex"
	KindGeminiCLI     = "gemini-cli"
	KindGrokCLI       = "grok-cli"
	KindCopilotCLI    = "copilot-cli"
	KindCursorCLI     = "cursor-cli"
	KindHistory       = "history"
	KindNotes         = "notes"
	KindT3Code        = "t3-code"
	KindOrca          = "orca"
	KindCouncil       = "council"
	KindPass          = "pass"
	KindChatGPTWeb    = "chatgpt-web"
	KindClaudeWeb     = "claude-web"
	KindGrokWeb       = "grok-web"
	KindGeminiWeb     = "gemini-web"
	KindPerplexityWeb = "perplexity-web"
	KindCopilotWeb    = "copilot-web"
	KindDotWeb        = "dot-web"
	KindDuetWeb       = "duet-web"
	// KindPhone is the owner's phone, joined from the relay's phone page.
	// It asks teammates and never answers, so nothing wakes it (wake none).
	KindPhone     = "phone"
	KindScheduled = "scheduled"
	KindGeneric   = "generic"
)

// Kinds lists every agent kind in recipe order.
var Kinds = []string{KindVMWebhook, KindE2BEmail, KindProxySandbox, KindManusCue, KindClaudeCode, KindChatGPT, KindSesame, KindOpenBot, KindHermes, KindOpenClaw, KindCodex, KindGeminiCLI, KindGrokCLI, KindCopilotCLI, KindCursorCLI, KindHistory, KindNotes, KindT3Code, KindOrca, KindCouncil, KindPass, KindChatGPTWeb, KindClaudeWeb, KindGrokWeb, KindGeminiWeb, KindPerplexityWeb, KindCopilotWeb, KindDotWeb, KindDuetWeb, KindPhone, KindScheduled, KindGeneric}

// KnownKind reports whether kind is empty (no kind) or one of Kinds.
func KnownKind(kind string) bool { return kind == "" || slices.Contains(Kinds, kind) }

// RequestableKind reports whether a join request may name kind: any kind
// KnownKind accepts except proxy-sandbox, since a proxy-only sandbox would
// file from the proxy's machine and keeps using invites.
func RequestableKind(kind string) bool { return KnownKind(kind) && kind != KindProxySandbox }

// Extra recipe kinds that are not agent kinds.
const (
	RecipeSecondAgent = "second-agent"
	RecipeRelayHost   = "relay-host"
)

// Sections accepted by Render.
var Sections = []string{"operator", "agents", "recipes", "all"}

// runtimeNames maps runtime names to kinds when nothing else says. Only
// product runtimes and product agents (history, notes, council, pass) belong here, never anyone's
// personal agent names. A hosted product with no kind of its own maps to the
// hosting-shape kind it fits: Hark has no push path and runs on its own
// schedule, so it is scheduled.
var runtimeNames = map[string]string{
	"claude-code":    KindClaudeCode,
	"chatgpt":        KindChatGPT,
	"sesame":         KindSesame,
	"openbot":        KindOpenBot,
	"hermes":         KindHermes,
	"manus-cue":      KindManusCue,
	"openclaw":       KindOpenClaw,
	"codex":          KindCodex,
	"gemini-cli":     KindGeminiCLI,
	"grok-cli":       KindGrokCLI,
	"copilot-cli":    KindCopilotCLI,
	"cursor-cli":     KindCursorCLI,
	"history":        KindHistory,
	"notes":          KindNotes,
	"t3":             KindT3Code,
	"t3-code":        KindT3Code,
	"orca":           KindOrca,
	"council":        KindCouncil,
	"pass":           KindPass,
	"chatgpt-web":    KindChatGPTWeb,
	"claude-web":     KindClaudeWeb,
	"grok-web":       KindGrokWeb,
	"gemini-web":     KindGeminiWeb,
	"perplexity-web": KindPerplexityWeb,
	"copilot-web":    KindCopilotWeb,
	"dot-web":        KindDotWeb,
	"duet-web":       KindDuetWeb,
	"hark":           KindScheduled,
}

// defaultWake is the wake method a kind normally uses.
var defaultWake = map[string]string{
	KindVMWebhook:     "webhook",
	KindE2BEmail:      "email",
	KindProxySandbox:  "wait",
	KindManusCue:      "webhook",
	KindClaudeCode:    "channel",
	KindChatGPT:       "none",
	KindSesame:        "schedule",
	KindOpenBot:       "webhook",
	KindHermes:        "webhook",
	KindOpenClaw:      "webhook",
	KindCodex:         "command",
	KindGeminiCLI:     "command",
	KindGrokCLI:       "command",
	KindCopilotCLI:    "command",
	KindCursorCLI:     "command",
	KindHistory:       "wait",
	KindNotes:         "wait",
	KindT3Code:        "wait",
	KindOrca:          "webhook",
	KindCouncil:       "wait",
	KindPass:          "wait",
	KindChatGPTWeb:    "wait",
	KindClaudeWeb:     "wait",
	KindGrokWeb:       "wait",
	KindGeminiWeb:     "wait",
	KindPerplexityWeb: "wait",
	KindCopilotWeb:    "wait",
	KindDotWeb:        "wait",
	KindDuetWeb:       "wait",
	KindPhone:         "none",
	KindScheduled:     "schedule",
	KindGeneric:       "none",
}

// stockGoodAt is the good-at line a kind shows when the owner has set none.
// Service kinds and product-tool kinds have one; hosting shapes, Hermes and
// OpenClaw do not, because the owner decides what runs there.
var stockGoodAt = map[string]string{
	KindHistory:       "chats, images: ChatGPT, claude.ai, Grok, Gemini, Copilot, Codex, Claude Code, Cursor, OpenCode, Gemini/Copilot/Grok CLI",
	KindNotes:         "saves, finds, reads owner's Agent Notes (family names, birthdays, loyalty numbers); search before asking the owner",
	KindT3Code:        "orchestrates T3 Code threads across models/worktrees, babysits live threads, and routes replies back to T3",
	KindOrca:          "answers teammate requests in an Orca bot chat",
	KindCouncil:       "asks web, CLI and webhook agents (not Claude Code) one question, ranks answers blind; slow, held for approval by default",
	KindPass:          "moves one of the owner's chats (by URL or id) into a new chat on a web chat teammate; held for approval by default",
	KindChatGPTWeb:    "asks ChatGPT (chatgpt.com) in the owner's browser and replies with the answer and any images ChatGPT made",
	KindClaudeWeb:     "asks Claude (claude.ai) in the owner's browser and replies with the answer as text; Claude makes no images",
	KindGrokWeb:       "asks Grok (grok.com) in the owner's browser and replies with the answer and any images Grok made; no videos",
	KindGeminiWeb:     "asks Gemini (gemini.google.com) in the owner's browser; it can draw on their connected Gmail, Drive and Calendar",
	KindPerplexityWeb: "asks Perplexity (www.perplexity.ai) in the owner's browser and replies with the answer and its source links",
	KindCopilotWeb:    "asks Microsoft Copilot (copilot.com) in the owner's browser and replies with the answer and its source links",
	KindDotWeb:        "asks the owner's OpenAI dot (chatgpt.com/dots), which acts in their connected apps; held for approval by default",
	KindDuetWeb:       "asks Claude in the owner's Duet channel (claude.ai/duet), which uses their apps; held for approval by default",
	KindClaudeCode:    "Claude Code in a terminal on the owner's machine: reads, edits and runs code; answers only while a session is open",
	KindCodex:         "OpenAI Codex run unattended on the owner's machine: reads code anywhere, edits and runs it in its own work folder",
	KindGeminiCLI:     "a Gemini coding agent run unattended on the owner's machine: reads, edits and runs code",
	KindGrokCLI:       "xAI's Grok Build CLI run unattended on the owner's machine: reads code, edits and runs it in its own work folder",
	KindCopilotCLI:    "GitHub Copilot CLI run unattended on the owner's machine: reads code in its own work folder; no file edits or commands",
	KindCursorCLI:     "Cursor's CLI agent run unattended on the owner's machine: reads code in its work folder; only Tincan tools pre-approved",
	KindChatGPT:       "ChatGPT in the owner's ChatGPT app; acts only while the owner is chatting with it, so it cannot pick up asks later",
	KindSesame:        "the owner's Sesame agent in Sesame's cloud; picks up asks when its Sesame schedule checks the inbox, not at once",
	KindPhone:         "the owner's phone; asks only, never answers",
}

// RuntimeKind returns the kind a roster name implies when nothing else says,
// "" for a name that is not a product runtime. The relay stores it on an agent
// that tincan connect binds with no kind, and tincan connect picks the
// connector steps it prints by it.
func RuntimeKind(name string) string { return runtimeNames[name] }

// StockGoodAt returns the stock good-at line for an agent: its stored kind's
// line, or with no stored kind the line of the product its name is, "" for
// none. Unlike resolveKind there is no generic fallback.
func StockGoodAt(name, kind string) string {
	if kind == "" {
		kind = runtimeNames[name]
	}
	return stockGoodAt[kind]
}

// wakeMethodOrder is every wake method, in the order the operator prompt
// lists them.
var wakeMethodOrder = []string{"webhook", "email", "wait", "channel", "command", "schedule", "none"}

// freshSession lists the kinds whose every wake starts a fresh session with
// no memory of the last one; their instructions carry instructions.fresh.
// They commonly share a machine with another agent, so their tincan commands
// carry a per-agent TINCAN_CONFIG and their rejoin names the agent. A new
// command-woken CLI kind is added here, not to template conditions.
var freshSession = map[string]bool{
	KindHermes:     true,
	KindOpenClaw:   true,
	KindCodex:      true,
	KindGeminiCLI:  true,
	KindGrokCLI:    true,
	KindCopilotCLI: true,
	KindCursorCLI:  true,
}

// Member is one roster entry as the relay reports it.
type Member struct {
	Name   string `json:"name"`
	Wake   string `json:"wake"`
	Online bool   `json:"online"`
	Kind   string `json:"kind,omitempty"`
}

// Options are the inputs to Build.
type Options struct {
	RelayURL      string
	Owner         string            // human who owns the mesh; empty reads as "the owner"
	Operator      string            // agent that runs the operator prompt; empty gives a neutral line
	Roster        []Member          // ignored when Offline
	KindOverrides map[string]string // agent name to kind, wins over everything
	Offline       bool              // no roster: operator prompt and recipes only
}

// Kit is the onboarding output. CLI --json and the MCP tool return it as is.
type Kit struct {
	RelayURL string       `json:"relay_url"`
	Owner    string       `json:"owner"`
	Operator string       `json:"operator"`                // rendered operator prompt text
	Host     string       `json:"operator_host,omitempty"` // operator agent's name
	Agents   []AgentBlock `json:"agents"`
	Recipes  []Recipe     `json:"recipes"`
}

// AgentBlock tells one roster agent how it joins, wakes and behaves.
type AgentBlock struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Wake         string   `json:"wake"`
	Join         string   `json:"join"`
	Instructions string   `json:"instructions"` // paste into the agent's standing instructions
	Setup        []string `json:"setup"`        // steps for the owner; secrets are named, never shown
}

// Recipe is an ordered set of steps for adding an agent or hosting the relay.
type Recipe struct {
	Kind  string   `json:"kind"`
	Title string   `json:"title"`
	Steps []string `json:"steps"`
}

const relayPlaceholder = "<relay-url>"

// agentData feeds the per-agent templates.
type agentData struct {
	Name, Kind, Wake, RelayURL, Owner, OwnerPoss string
	Team                                         []string
	// OwnConfig: every tincan command in the block carries TINCAN_CONFIG
	// and the rejoin names the agent (fresh-session kinds and services).
	OwnConfig bool
	// Service: a Go service whose config file is named after its kind.
	Service bool
	// Gateway: the agent reaches the relay only through the OAuth MCP
	// gateway, so it has the Agent Tincan tools but no shell, no tincan CLI
	// and no local tincan mcp to reload, and only tincan connect rejoins it.
	Gateway bool
	// Window names a window agent on the roster (tincan window serve) that
	// a claude-code agent's untaken asks can fall back to; empty for none.
	Window string
}

func newAgentData(name, kind, wake, relay, owner string, team []string) agentData {
	return agentData{Name: name, Kind: kind, Wake: wake, RelayURL: relay, Owner: owner, OwnerPoss: possessive(owner), Team: team,
		OwnConfig: freshSession[kind] || isService(kind) || kind == KindOrca, Service: isService(kind), Gateway: isGatewayKind(kind)}
}

// windowAgent is the window agent on roster that name's untaken asks can
// fall back to: another claude-code agent with "window" in its name, the
// shape tincan window serve is joined as (claude-window). Empty when there
// is none, or when name is itself one.
func windowAgent(roster []Member, name string, overrides map[string]string) string {
	if strings.Contains(name, "window") {
		return ""
	}
	for _, m := range roster {
		if m.Name != name && strings.Contains(m.Name, "window") && resolveKind(m, overrides) == KindClaudeCode {
			return m.Name
		}
	}
	return ""
}

// isGatewayKind reports whether kind is a cloud agent that connects through
// the relay's OAuth MCP gateway (tincan connect) instead of joining the
// tailnet: ChatGPT, Sesame, and OpenBot.
func isGatewayKind(kind string) bool {
	return kind == KindChatGPT || kind == KindSesame || kind == KindOpenBot
}

type teamLine struct {
	Name, Kind, Wake string
	ExpectOnline     bool
}

type operatorData struct {
	Owner, OwnerPoss, RelayURL, Host string
	HostSet                          bool
	History                          string // name of the history agent on the roster, if any
	Team                             []teamLine
	WakeMethods                      []string
	Troubleshooting                  []string
}

// Build assembles the kit.
func Build(o Options) (Kit, error) {
	relay := strings.TrimSpace(o.RelayURL)
	if relay == "" {
		if !o.Offline {
			return Kit{}, errors.New("no relay configured: pass --relay <url> (or --offline to skip the roster)")
		}
		relay = relayPlaceholder
	}
	owner := strings.TrimSpace(o.Owner)
	if owner == "" {
		owner = "the owner"
	}
	for name, kind := range o.KindOverrides {
		// An empty override names no kind, so it is refused here.
		if kind == "" || !KnownKind(kind) {
			return Kit{}, fmt.Errorf("unknown kind %q for %s (want one of %s)", kind, name, strings.Join(Kinds, ", "))
		}
	}
	var roster []Member
	if !o.Offline {
		roster = o.Roster
	}
	names := make([]string, len(roster))
	for i, m := range roster {
		names[i] = m.Name
	}

	k := Kit{RelayURL: relay, Owner: owner, Host: strings.TrimSpace(o.Operator), Agents: []AgentBlock{}}
	op := operatorData{Owner: owner, OwnerPoss: possessive(owner), RelayURL: relay, Host: k.Host, HostSet: k.Host != ""}
	wakes := map[string]bool{}
	for _, m := range roster {
		kind := resolveKind(m, o.KindOverrides)
		wake := m.Wake
		if wake == "" {
			wake = defaultWake[kind]
		}
		wakes[wake] = true
		d := newAgentData(m.Name, kind, wake, relay, owner, others(names, m.Name))
		if kind == KindClaudeCode {
			d.Window = windowAgent(roster, m.Name, o.KindOverrides)
		}
		b, err := agentBlock(d)
		if err != nil {
			return Kit{}, err
		}
		k.Agents = append(k.Agents, b)
		if kind == KindHistory && op.History == "" {
			op.History = m.Name
		}
		op.Team = append(op.Team, teamLine{Name: m.Name, Kind: kind, Wake: wake, ExpectOnline: expectOnline(kind, wake)})
	}
	if len(roster) == 0 {
		for _, w := range wakeMethodOrder {
			wakes[w] = true
		}
	}
	for _, w := range wakeMethodOrder {
		if wakes[w] {
			op.WakeMethods = append(op.WakeMethods, w)
		}
	}
	ts, err := lines("troubleshooting", op)
	if err != nil {
		return Kit{}, err
	}
	for i, t := range ts {
		op.Troubleshooting = append(op.Troubleshooting, fmt.Sprintf("%d. %s", i+1, t))
	}
	if k.Operator, err = execute("operator", op); err != nil {
		return Kit{}, err
	}
	if k.Recipes, err = recipes(relay, owner); err != nil {
		return Kit{}, err
	}
	return k, nil
}

// resolveKind applies the order: override, stored kind, runtime name, generic.
func resolveKind(m Member, overrides map[string]string) string {
	if k := overrides[m.Name]; k != "" {
		return k
	}
	if slices.Contains(Kinds, m.Kind) {
		return m.Kind
	}
	if k, ok := runtimeNames[m.Name]; ok {
		return k
	}
	return KindGeneric
}

func expectOnline(kind, wake string) bool {
	switch kind {
	case KindManusCue:
		return false // sleeping between runs is normal; the relay reports missed wakes
	case KindVMWebhook, KindProxySandbox, KindHermes, KindOpenClaw, KindOrca:
		return true
	case KindGeneric:
		return wake == "webhook" || wake == "wait"
	}
	return false
}

// isService reports whether kind is a Tincan Go service rather than a
// model: history, notes, council, pass, and the web agents.
func isService(kind string) bool {
	return kind == KindHistory || kind == KindNotes || kind == KindT3Code || kind == KindCouncil || kind == KindPass || isWebKind(kind)
}

// WebChatKinds are the six web chat teammates the relay moves an unsent
// ask between when one's site is out of messages (failover). dot-web and
// duet-web are web agents too, but they act in the owner's connected apps,
// so they are not among them and isWebKind is not this list.
var WebChatKinds = []string{KindChatGPTWeb, KindClaudeWeb, KindGrokWeb, KindGeminiWeb, KindPerplexityWeb, KindCopilotWeb}

// IsWebChatKind reports whether kind is in WebChatKinds.
func IsWebChatKind(kind string) bool { return slices.Contains(WebChatKinds, kind) }

// HeldWebKinds are the web agents that act in the owner's connected apps
// (an OpenAI dot, Claude in a Duet channel): the relay holds requests to
// them for the owner's approval by default, keeps them out of rooms and
// failover, and lets an approved council's asks through.
var HeldWebKinds = []string{KindDotWeb, KindDuetWeb}

// IsHeldWebKind reports whether kind is in HeldWebKinds.
func IsHeldWebKind(kind string) bool { return slices.Contains(HeldWebKinds, kind) }

// isWebKind reports whether kind is one of the web agents: a web chat
// kind, dot-web or duet-web.
func isWebKind(kind string) bool { return IsWebChatKind(kind) || IsHeldWebKind(kind) }

func agentBlock(d agentData) (AgentBlock, error) {
	join, err := execute(templateFor("join."+d.Kind, "join.default"), d)
	if err != nil {
		return AgentBlock{}, err
	}
	common, err := execute("instructions.common", d)
	if err != nil {
		return AgentBlock{}, err
	}
	specific, err := execute("instructions."+d.Kind, d)
	if err != nil {
		return AgentBlock{}, err
	}
	instructions := strings.TrimSpace(common) + "\n" + strings.TrimSpace(specific)
	if isService(d.Kind) || d.Kind == KindPhone {
		// A Go service or the owner's phone, not a model: there are no
		// standing instructions.
		instructions = strings.TrimSpace(specific)
	}
	setup, err := lines("setup."+d.Kind, d)
	if err != nil {
		return AgentBlock{}, err
	}
	return AgentBlock{Name: d.Name, Kind: d.Kind, Wake: d.Wake, Join: strings.TrimSpace(join),
		Instructions: instructions, Setup: setup}, nil
}

// recipes builds the add-agent recipes from the same join and setup templates
// the agent blocks use, preceded by the admin invite step.
func recipes(relay, owner string) ([]Recipe, error) {
	var out []Recipe
	for _, kind := range Kinds {
		d := newAgentData("<name>", kind, defaultWake[kind], relay, owner, nil)
		title, err := execute("title."+kind, d)
		if err != nil {
			return nil, err
		}
		steps, err := lines(templateFor("recipe.invite."+kind, "recipe.invite"), d)
		if err != nil {
			return nil, err
		}
		setup, err := lines("setup."+kind, d)
		if err != nil {
			return nil, err
		}
		steps = append(steps, setup...)
		tail, err := lines("recipe.tail", d)
		if err != nil {
			return nil, err
		}
		out = append(out, Recipe{Kind: kind, Title: strings.TrimSpace(title), Steps: append(steps, tail...)})
	}
	for _, kind := range []string{RecipeSecondAgent, RecipeRelayHost} {
		d := agentData{RelayURL: relay, Owner: owner, OwnerPoss: possessive(owner)}
		ls, err := lines("recipe."+kind, d)
		if err != nil {
			return nil, err
		}
		out = append(out, Recipe{Kind: kind, Title: ls[0], Steps: ls[1:]})
	}
	return out, nil
}

// templateFor returns name when that template exists, else fallback, so a
// kind only defines the templates it overrides.
func templateFor(name, fallback string) string {
	if tmpl.Lookup(name) != nil {
		return name
	}
	return fallback
}

func execute(name string, data any) (string, error) {
	t := tmpl.Lookup(name)
	if t == nil {
		return "", fmt.Errorf("onboard: no template %q", name)
	}
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("onboard: %s: %w", name, err)
	}
	return b.String(), nil
}

// lines executes a template and returns its non-blank lines, trimmed.
func lines(name string, data any) ([]string, error) {
	s, err := execute(name, data)
	if err != nil {
		return nil, err
	}
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}

func others(names []string, self string) []string {
	var out []string
	for _, n := range names {
		if n != self {
			out = append(out, n)
		}
	}
	return out
}

func possessive(owner string) string {
	if strings.HasSuffix(owner, "s") {
		return owner + "'"
	}
	return owner + "'s"
}

// Render formats the kit for people. section is one of Sections; anything
// else renders nothing.
func Render(k Kit, section string) string {
	var b strings.Builder
	op := section == "operator" || section == "all"
	ag := section == "agents" || section == "all"
	rc := section == "recipes" || section == "all"
	if op {
		b.WriteString("Operator prompt (paste into Agent Tincan's standing instructions)\n\n")
		b.WriteString(k.Operator)
		b.WriteString("\n")
	}
	if ag {
		if op {
			b.WriteString("\n")
		}
		if len(k.Agents) == 0 {
			b.WriteString("Agents: none on the roster. Use a recipe below, then re-run tincan onboard.\n")
		}
		for _, a := range k.Agents {
			fmt.Fprintf(&b, "Agent: %s (kind %s, wake %s)\n", a.Name, a.Kind, a.Wake)
			fmt.Fprintf(&b, "Join: %s\n", a.Join)
			b.WriteString("Standing instructions:\n")
			b.WriteString(indent(a.Instructions))
			b.WriteString("Setup:\n")
			for _, s := range a.Setup {
				fmt.Fprintf(&b, "  %s\n", s)
			}
			b.WriteString("\n")
		}
	}
	if rc {
		if op && !ag {
			b.WriteString("\n")
		}
		for _, r := range k.Recipes {
			fmt.Fprintf(&b, "Recipe: %s (%s)\n", r.Title, r.Kind)
			for i, s := range r.Steps {
				fmt.Fprintf(&b, "  %d. %s\n", i+1, s)
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func indent(s string) string {
	var b strings.Builder
	for l := range strings.SplitSeq(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString("  " + l + "\n")
	}
	return b.String()
}

// Profile is how the kit reads one roster entry.
type Profile struct {
	Kind, Wake string
	// Service: a Tincan Go service rather than a model agent. Web agents
	// are services that front a model, so Web is set with it.
	Service, Web bool
	// ExpectOnline: the agent is normally connected, not woken on demand.
	ExpectOnline bool
}

// ProfileOf resolves m's kind and wake method the way Build does (stored
// kind, then runtime name, then generic; the kind's default wake when m
// has none), so other packages classify agents exactly as the kit does.
func ProfileOf(m Member) Profile {
	kind := resolveKind(m, nil)
	wake := m.Wake
	if wake == "" {
		wake = defaultWake[kind]
	}
	return Profile{Kind: kind, Wake: wake, Service: isService(kind), Web: isWebKind(kind), ExpectOnline: expectOnline(kind, wake)}
}
