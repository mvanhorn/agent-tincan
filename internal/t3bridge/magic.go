package t3bridge

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

const (
	defaultAuthCheckInterval = 15 * time.Minute
	expiryAlertLeadTime      = 5 * 24 * time.Hour
	refreshLeadTime          = 24 * time.Hour
)

// ExternalReplyClient is the minimal subset of *client.Relay needed to poll
// specific outbound request IDs sent by standalone teammates (such as
// claude-code or codex) running inside T3 Code threads without ever calling
// Poll on their inbox.
type ExternalReplyClient interface {
	Get(ctx context.Context, id string, wait time.Duration) (client.Result, error)
	AckReplies(ctx context.Context, ids []string, acks ...envelope.ReplyAck) error
}

// pickModelSelectionWithEffort resolves a ModelSelection from live T3
// orchestrator_capabilities, supporting exact providerInstanceId matches,
// driver matches, friendly model aliases (opus, sonnet, haiku, codex, astra,
// neon, gemini, flash, deepseek), substring matches, and provider-specific
// effort option mapping (effort, reasoningEffort, thought_level, variant).
func pickModelSelectionWithEffort(caps CapabilitiesResult, wantProv, wantModel, wantEffort string) *ModelSelection {
	wantProv = strings.TrimSpace(wantProv)
	wantModel = strings.TrimSpace(wantModel)
	wantEffort = strings.ToLower(strings.TrimSpace(wantEffort))

	// When a user passes a provider/driver alias as the model (e.g. `switch thr to codex`
	// or `model: gemini`), treat it as a provider/driver selector if no exact model matches.
	var matchedProv *CapabilityProvider
	var matchedModel *CapabilityModel

	if wantProv != "" {
		matchedProv = findEnabledProvider(caps.Providers, wantProv)
		if matchedProv != nil {
			if wantModel != "" {
				matchedModel = matchModelInProvider(*matchedProv, wantModel)
			} else if len(matchedProv.Models) > 0 {
				m := matchedProv.Models[0]
				matchedModel = &m
			}
			if matchedModel != nil {
				return buildModelSelection(*matchedProv, *matchedModel, wantEffort)
			}
			if wantModel != "" {
				return &ModelSelection{
					Provider:   matchedProv.DriverKind,
					InstanceID: matchedProv.ProviderInstanceID,
					Model:      wantModel,
				}
			}
			return nil
		}
		if wantModel != "" {
			return &ModelSelection{Provider: wantProv, Model: wantModel}
		}
		return nil
	}

	if wantModel != "" {
		// 1. Exact model ID match across enabled providers.
		for i := range caps.Providers {
			p := &caps.Providers[i]
			if !p.CanRunChildTask {
				continue
			}
			for j := range p.Models {
				if strings.EqualFold(p.Models[j].ID, wantModel) {
					return buildModelSelection(*p, p.Models[j], wantEffort)
				}
			}
		}
		// 2. Exact providerInstanceId or driver alias (e.g. `model: codex`, `model: gemini`, `model: antigravity`, `model: claude-gmail`).
		if p := findEnabledProviderByAlias(caps.Providers, wantModel); p != nil && len(p.Models) > 0 {
			return buildModelSelection(*p, p.Models[0], wantEffort)
		}
		// 3. Friendly model alias or substring match across preferred provider order.
		for _, p := range orderedEnabledProviders(caps.Providers) {
			if m := matchModelInProvider(p, wantModel); m != nil {
				return buildModelSelection(p, *m, wantEffort)
			}
		}
		return &ModelSelection{Model: wantModel}
	}

	// Auto-select default enabled provider and its first model.
	for _, p := range orderedEnabledProviders(caps.Providers) {
		if len(p.Models) > 0 {
			return buildModelSelection(p, p.Models[0], wantEffort)
		}
	}
	return nil
}

func findEnabledProvider(providers []CapabilityProvider, query string) *CapabilityProvider {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	// Pass 1: exact providerInstanceId match (e.g. "claude-gmail" vs "claudeAgent").
	for i := range providers {
		if providers[i].CanRunChildTask && strings.ToLower(providers[i].ProviderInstanceID) == q {
			return &providers[i]
		}
	}
	// Pass 2: driverKind match (or friendly driver alias).
	drvQuery := normalizeDriverAlias(q)
	for i := range providers {
		if providers[i].CanRunChildTask && strings.ToLower(providers[i].DriverKind) == drvQuery {
			return &providers[i]
		}
	}
	return nil
}

func findEnabledProviderByAlias(providers []CapabilityProvider, query string) *CapabilityProvider {
	q := strings.ToLower(strings.TrimSpace(query))
	switch q {
	case "claude", "claudeagent", "codex", "gemini", "antigravity", "opencode":
		return findEnabledProvider(providers, q)
	default:
		// Also match exact providerInstanceId (such as "claude-gmail").
		for i := range providers {
			if providers[i].CanRunChildTask && strings.ToLower(providers[i].ProviderInstanceID) == q {
				return &providers[i]
			}
		}
		return nil
	}
}

func normalizeDriverAlias(q string) string {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case "claude", "claude-code", "claudeagent":
		return "claudeagent"
	case "gemini", "agy", "antigravity":
		return "antigravity"
	case "openai", "codex":
		return "codex"
	default:
		return strings.ToLower(strings.TrimSpace(q))
	}
}

func orderedEnabledProviders(providers []CapabilityProvider) []CapabilityProvider {
	preferred := []string{"claudeAgent", "codex", "antigravity", "opencode"}
	var out []CapabilityProvider
	seen := map[int]bool{}
	for _, drv := range preferred {
		for i, p := range providers {
			if p.CanRunChildTask && p.DriverKind == drv && !seen[i] {
				out = append(out, p)
				seen[i] = true
			}
		}
	}
	for i, p := range providers {
		if p.CanRunChildTask && !seen[i] {
			out = append(out, p)
			seen[i] = true
		}
	}
	return out
}

func matchModelInProvider(p CapabilityProvider, query string) *CapabilityModel {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return nil
	}
	// 1. Exact ID or label.
	for i := range p.Models {
		if strings.ToLower(p.Models[i].ID) == q || strings.ToLower(p.Models[i].Label) == q {
			m := p.Models[i]
			return &m
		}
	}
	// 2. Friendly short aliases.
	aliasNeedle := q
	switch q {
	case "opus":
		aliasNeedle = "claude-opus"
	case "sonnet":
		aliasNeedle = "claude-sonnet"
	case "haiku":
		aliasNeedle = "claude-haiku"
	case "mythos":
		aliasNeedle = "claude-mythos"
	case "fable":
		aliasNeedle = "claude-fable"
	case "neon":
		aliasNeedle = "gemini-4-neon"
	case "flash":
		aliasNeedle = "flash"
	case "astra":
		aliasNeedle = "astra"
	case "sol":
		aliasNeedle = "sol"
	case "deepseek":
		aliasNeedle = "deepseek"
	}
	for i := range p.Models {
		idLow := strings.ToLower(p.Models[i].ID)
		lblLow := strings.ToLower(p.Models[i].Label)
		if strings.Contains(idLow, aliasNeedle) || strings.Contains(lblLow, aliasNeedle) {
			m := p.Models[i]
			return &m
		}
	}
	return nil
}

func buildModelSelection(p CapabilityProvider, m CapabilityModel, wantEffort string) *ModelSelection {
	sel := &ModelSelection{
		Provider:   p.DriverKind,
		InstanceID: p.ProviderInstanceID,
		Model:      m.ID,
	}
	if wantEffort != "" {
		if key, val, ok := matchEffortOption(m.Options, wantEffort); ok {
			sel.Options = map[string]any{key: val}
		}
	}
	return sel
}

func matchEffortOption(opts []CapabilityOption, want string) (key string, val any, ok bool) {
	effortKeys := []string{"effort", "reasoningEffort", "thought_level", "variant"}
	candidates := effortFallbackCandidates(want)
	for _, opt := range opts {
		isEffort := false
		for _, ek := range effortKeys {
			if strings.EqualFold(opt.ID, ek) {
				isEffort = true
				break
			}
		}
		if !isEffort {
			continue
		}
		for _, cand := range candidates {
			for _, v := range opt.Values {
				if s, ok := v.(string); ok && strings.EqualFold(s, cand) {
					return opt.ID, s, true
				}
			}
		}
		// If T3 did not enumerate values, pass the normalized string through.
		if len(opt.Values) == 0 {
			return opt.ID, want, true
		}
	}
	return "", nil, false
}

func effortFallbackCandidates(want string) []string {
	w := strings.ToLower(strings.TrimSpace(want))
	switch w {
	case "max":
		return []string{"max", "xhigh", "extra_high", "very_high", "high"}
	case "xhigh":
		return []string{"xhigh", "max", "high"}
	case "med":
		return []string{"med", "medium"}
	case "minimal", "min":
		return []string{w, "low"}
	default:
		return []string{w}
	}
}

// ResolveModelSelection resolves a ModelSelection using live T3 capabilities.
// Exported so CLI commands (such as `tincan t3 switch`) reuse the exact same
// alias and effort logic as the bridge.
func ResolveModelSelection(caps CapabilitiesResult, provider, model, effort string) *ModelSelection {
	return pickModelSelectionWithEffort(caps, provider, model, effort)
}

// ResolveThreadModelSelection resolves a ModelSelection for an existing T3
// thread. When only effort is requested (provider and model are both empty), it
// reads the thread's current configuration via t3_thread_configure so changing
// effort preserves the thread's existing provider and model.
func ResolveThreadModelSelection(ctx context.Context, cli *MCPClient, threadID, provider, model, effort string) (*ModelSelection, error) {
	wantProv := strings.TrimSpace(provider)
	wantModel := strings.TrimSpace(model)
	wantEffort := strings.TrimSpace(effort)

	caps, err := cli.Capabilities(ctx)
	if err != nil {
		return nil, fmt.Errorf("read T3 capabilities: %w", err)
	}

	if wantProv == "" && wantModel == "" {
		if wantEffort == "" {
			return nil, fmt.Errorf("specify provider, model, or effort")
		}
		cur, err := cli.ConfigureThread(ctx, threadID, nil)
		if err != nil {
			return nil, fmt.Errorf("read current configuration of T3 thread %s: %w", threadID, err)
		}
		if cur.ModelSelection != nil {
			wantProv = cur.ModelSelection.InstanceID
			if wantProv == "" {
				wantProv = cur.ModelSelection.Provider
			}
			wantModel = cur.ModelSelection.Model
		}
		if wantProv == "" {
			wantProv = cur.InstanceID
			if wantProv == "" {
				wantProv = cur.Provider
			}
		}
		if wantModel == "" {
			wantModel = cur.Model
		}
		if wantModel == "" {
			return nil, fmt.Errorf("T3 thread %s did not report its current model; pass provider/model explicitly with effort", threadID)
		}
	}

	sel := pickModelSelectionWithEffort(caps, wantProv, wantModel, wantEffort)
	if sel == nil || sel.Model == "" {
		return nil, fmt.Errorf("could not resolve model %q (provider %q)", wantModel, wantProv)
	}
	return sel, nil
}

func (b *Bridge) handleThreadsDirective(ctx context.Context, req envelope.Request, dir Directive) {
	in := ListThreadsInput{AllProjects: true, Limit: 15}
	var projectTokens []string
	for tok := range strings.FieldsSeq(dir.Query) {
		switch strings.ToLower(tok) {
		case "all":
		case "running", "active":
			in.Statuses = []string{"running", "starting", "preparing", "queued", "waiting"}
		case "unsettled", "open":
			f := false
			in.Settled = &f
		case "settled", "done":
			tr := true
			in.Settled = &tr
		default:
			projectTokens = append(projectTokens, tok)
		}
	}
	wantProject := strings.TrimSpace(strings.Join(projectTokens, " "))
	if wantProject == "" {
		wantProject = strings.TrimSpace(dir.Project)
	}
	if wantProject != "" {
		projects, err := b.cfg.T3.ListProjects(ctx)
		if err != nil {
			_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to list T3 projects for filter %q: %v", wantProject, err), envelope.StatusFailed)
			return
		}
		matched, ok := matchProjectRecord(projects, wantProject)
		if !ok {
			_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("No T3 project matched %q.", wantProject), envelope.StatusAnswered)
			return
		}
		in.ProjectID = matched.ID
		in.AllProjects = false
	}
	threads, err := b.cfg.T3.ListThreads(ctx, in)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to list T3 threads: %v", err), envelope.StatusFailed)
		return
	}
	if len(threads) == 0 {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, "No matching T3 Code threads found.", envelope.StatusAnswered)
		return
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, formatThreadList("T3 Code threads", threads), envelope.StatusAnswered)
}

func (b *Bridge) handleSearchDirective(ctx context.Context, req envelope.Request, dir Directive) {
	projectID := ""
	if dir.Project != "" {
		if projects, err := b.cfg.T3.ListProjects(ctx); err == nil {
			if matched, ok := matchProjectRecord(projects, dir.Project); ok {
				projectID = matched.ID
			}
		}
	}
	threads, err := b.cfg.T3.SearchThreads(ctx, dir.Query, projectID, 10)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to search T3 threads: %v", err), envelope.StatusFailed)
		return
	}
	if len(threads) == 0 {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("No T3 Code threads matched %q.", dir.Query), envelope.StatusAnswered)
		return
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, formatThreadList(fmt.Sprintf("T3 Code threads matching %q", dir.Query), threads), envelope.StatusAnswered)
}

func (b *Bridge) handleProjectsDirective(ctx context.Context, req envelope.Request) {
	projects, err := b.cfg.T3.ListProjects(ctx)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to list T3 projects: %v", err), envelope.StatusFailed)
		return
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "T3 Code projects (%d):", len(projects))
	for _, p := range projects {
		fmt.Fprintf(&sb, "\n- %s", p.Title)
		if p.WorkspaceRoot != "" {
			fmt.Fprintf(&sb, " (%s)", filepath.Base(p.WorkspaceRoot))
		}
		if p.DefaultModelSelection != nil && p.DefaultModelSelection.Model != "" {
			fmt.Fprintf(&sb, " [default: %s]", p.DefaultModelSelection.Model)
		}
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, sb.String(), envelope.StatusAnswered)
}

func (b *Bridge) handleModelsDirective(ctx context.Context, req envelope.Request) {
	caps, err := b.cfg.T3.Capabilities(ctx)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to read T3 capabilities: %v", err), envelope.StatusFailed)
		return
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, FormatCapabilitiesSummary(caps), envelope.StatusAnswered)
}

// FormatCapabilitiesSummary formats enabled T3 providers, models, and mode ceiling.
func FormatCapabilitiesSummary(caps CapabilitiesResult) string {
	var sb strings.Builder
	mode := caps.RuntimeMode
	if mode == "" {
		mode = "unknown"
	}
	fmt.Fprintf(&sb, "T3 Code capabilities (mode ceiling: %s):", mode)
	for _, p := range caps.Providers {
		if !p.CanRunChildTask || len(p.Models) == 0 {
			continue
		}
		var names []string
		for _, m := range p.Models {
			names = append(names, m.ID)
		}
		fmt.Fprintf(&sb, "\n- %s (%s): %s", p.ProviderInstanceID, p.DriverKind, strings.Join(names, ", "))
	}
	sb.WriteString("\nAliases: opus, sonnet, haiku, codex, astra, neon/gemini, flash")
	return sb.String()
}

func (b *Bridge) handleSwitchDirective(ctx context.Context, req envelope.Request, dir Directive) {
	sel, err := ResolveThreadModelSelection(ctx, b.cfg.T3, dir.ThreadID, dir.Provider, dir.Model, dir.Effort)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to resolve switch for T3 thread %s: %v", dir.ThreadID, err), envelope.StatusFailed)
		return
	}
	res, err := b.cfg.T3.ConfigureThread(ctx, dir.ThreadID, sel)
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to switch T3 thread %s to %s: %v", dir.ThreadID, sel.Model, err), envelope.StatusFailed)
		return
	}
	model := sel.Model
	if res.Model != "" {
		model = res.Model
	}
	inst := sel.InstanceID
	if res.InstanceID != "" {
		inst = res.InstanceID
	}
	body := fmt.Sprintf("Switched T3 thread %s to %s", dir.ThreadID, model)
	if inst != "" {
		body += fmt.Sprintf(" (%s)", inst)
	}
	if len(sel.Options) > 0 {
		body += fmt.Sprintf(" with options %v", sel.Options)
	}
	body += "."
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, body, envelope.StatusAnswered)
}

func (b *Bridge) handleStopDirective(ctx context.Context, req envelope.Request, dir Directive) {
	if err := b.cfg.T3.InterruptThread(ctx, dir.ThreadID, dir.Message); err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to stop T3 thread %s: %v", dir.ThreadID, err), envelope.StatusFailed)
		return
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Stopped active turn on T3 thread %s.", dir.ThreadID), envelope.StatusAnswered)
}

func (b *Bridge) handleForkDirective(ctx context.Context, req envelope.Request, dir Directive) {
	forked, err := b.cfg.T3.ForkThread(ctx, dir.ThreadID, "")
	if err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to fork T3 thread %s: %v", dir.ThreadID, err), envelope.StatusFailed)
		return
	}
	newTID := forked.ResolvedThreadID()
	newLink := forked.ResolvedLink()
	if newTID == "" {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, "T3 Code forked the thread but returned no threadId.", envelope.StatusFailed)
		return
	}
	switchedInfo := ""
	if dir.Provider != "" || dir.Model != "" || dir.Effort != "" {
		sel, err := ResolveThreadModelSelection(ctx, b.cfg.T3, newTID, dir.Provider, dir.Model, dir.Effort)
		if err != nil {
			_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Forked T3 thread %s -> %s, but failed to resolve requested model/effort: %v (prompt not sent).", dir.ThreadID, threadDisplay(newTID, newLink), err), envelope.StatusFailed)
			return
		}
		if _, cfgErr := b.cfg.T3.ConfigureThread(ctx, newTID, sel); cfgErr != nil {
			_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Forked T3 thread %s -> %s, but failed to switch it to %s: %v (prompt not sent).", dir.ThreadID, threadDisplay(newTID, newLink), sel.Model, cfgErr), envelope.StatusFailed)
			return
		}
		switchedInfo = fmt.Sprintf(" on %s (%s)", sel.Model, sel.InstanceID)
	}
	if strings.TrimSpace(dir.Message) == "" {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Forked T3 thread %s -> %s%s.", dir.ThreadID, threadDisplay(newTID, newLink), switchedInfo), envelope.StatusAnswered)
		return
	}
	// Send the follow-up prompt into the new forked thread and await its settle.
	sendDir := Directive{
		Kind:     DirectiveSend,
		SendMode: "auto",
		ThreadID: newTID,
		Message:  dir.Message,
	}
	b.handleSendDirective(ctx, req, sendDir)
}

func (b *Bridge) handleOrganizeDirective(ctx context.Context, req envelope.Request, dir Directive) {
	snoozedUntil := ""
	if dir.OrganizeAction == "snooze" {
		dur := dir.SnoozeDuration
		if dur <= 0 {
			dur = time.Hour
		}
		snoozedUntil = b.cfg.Now().UTC().Add(dur).Format(time.RFC3339)
	}
	if err := b.cfg.T3.OrganizeThread(ctx, dir.ThreadID, dir.OrganizeAction, snoozedUntil); err != nil {
		_, _ = b.cfg.Relay.Reply(ctx, req.ID, fmt.Sprintf("Failed to %s T3 thread %s: %v", dir.OrganizeAction, dir.ThreadID, err), envelope.StatusFailed)
		return
	}
	msg := fmt.Sprintf("Applied %s to T3 thread %s.", dir.OrganizeAction, dir.ThreadID)
	if snoozedUntil != "" {
		msg = fmt.Sprintf("Snoozed T3 thread %s until %s.", dir.ThreadID, snoozedUntil)
	}
	_, _ = b.cfg.Relay.Reply(ctx, req.ID, msg, envelope.StatusAnswered)
}

func formatThreadList(header string, threads []ThreadListItem) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%d):", header, len(threads))
	for _, t := range threads {
		id := t.ResolvedID()
		disp := threadDisplay(id, t.Link)
		title := strings.TrimSpace(t.Title)
		if title == "" {
			title = "(untitled)"
		}
		meta := t.Status
		if t.Model != "" {
			if meta != "" {
				meta += ", " + t.Model
			} else {
				meta = t.Model
			}
		}
		if t.Branch != "" {
			meta += ", " + t.Branch
		}
		if meta != "" {
			fmt.Fprintf(&sb, "\n- %s [%s] %s", title, meta, disp)
		} else {
			fmt.Fprintf(&sb, "\n- %s %s", title, disp)
		}
	}
	return sb.String()
}

// pollExternalRouteReplies delivers late replies for outbound asks sent from
// T3 threads running under standalone teammate configs (such as claude-code or
// codex). It only calls Get(reqID, 0) on specific recorded request IDs and
// never calls Poll on those teammates' inboxes.
func (b *Bridge) pollExternalRouteReplies(ctx context.Context) {
	pending, err := b.cfg.Routes.PendingExternalRoutes(b.cfg.OwnAgent)
	if err != nil || len(pending) == 0 {
		return
	}
	now := b.cfg.Now()
	for _, rt := range pending {
		if ctx.Err() != nil {
			return
		}
		if !b.delivery.ready(rt.RequestID, now) {
			continue
		}
		ext, err := b.externalRelayFor(rt.FromConfig)
		if err != nil {
			continue
		}
		res, err := ext.Get(ctx, rt.RequestID, 0)
		if err != nil || res.Reply == nil {
			continue
		}
		// Re-read route under lock so an ask answered inline right after Get
		// is never echoed twice into the T3 thread.
		latest, ok, err := b.cfg.Routes.Lookup(rt.RequestID)
		if err != nil || !ok || latest.InlineDone {
			continue
		}
		if b.cfg.LateReplyGrace > 0 && !res.Reply.CreatedAt.IsZero() && now.Sub(res.Reply.CreatedAt) < b.cfg.LateReplyGrace {
			continue
		}
		gen := res.Reply.Generation
		if gen <= 0 {
			gen = 1
		}
		if latest.DeliveredGen >= gen {
			_ = ext.AckReplies(ctx, nil, envelope.ReplyAck{ID: rt.RequestID, Generation: res.Reply.Generation})
			if isTerminalExternalStatus(res.Status) {
				_ = b.cfg.Routes.MarkInlineDone(rt.RequestID)
			}
			continue
		}

		if latest.Undeliverable {
			// A permanent refusal whose forward or save has not finished yet.
			b.giveUpExternalReply(ctx, ext, res, latest, nonEmpty(latest.UndeliverableReason, "permanent"), nil)
			continue
		}

		msg := formatLateReplyWithRoute(res, latest)
		clientReqID := fmt.Sprintf("tincan-reply-%s-g%d", rt.RequestID, gen)
		if err := b.cfg.T3.SendThreadMessage(ctx, latest.ThreadID, msg, clientReqID); err != nil {
			switch classifyDeliveryError(err) {
			case deliveryThreadGone:
				b.delivery.clear(rt.RequestID)
				b.cfg.Logger.Printf("t3 bridge: originating thread %s gone for external reply %s; acking", latest.ThreadID, rt.RequestID)
				_ = b.cfg.Routes.MarkInlineDone(rt.RequestID)
				_ = ext.AckReplies(ctx, nil, envelope.ReplyAck{ID: rt.RequestID, Generation: res.Reply.Generation})
			case deliveryPermanent:
				b.giveUpExternalReply(ctx, ext, res, latest, nonEmpty(t3FailureCode(err), "permanent"), err)
			default:
				n, delay, logIt := b.delivery.failure(rt.RequestID, b.cfg.Now())
				if logIt {
					b.cfg.Logger.Printf("t3 bridge: deliver external late reply %s to thread %s failed (attempt %d, next retry in %s): %v", rt.RequestID, latest.ThreadID, n, delay, err)
				}
			}
			continue
		}
		b.delivery.clear(rt.RequestID)
		_ = b.cfg.Routes.MarkDelivered(rt.RequestID, gen)
		if isTerminalExternalStatus(res.Status) {
			_ = b.cfg.Routes.MarkInlineDone(rt.RequestID)
		}
		_ = ext.AckReplies(ctx, nil, envelope.ReplyAck{ID: rt.RequestID, Generation: res.Reply.Generation})
	}
}

func isTerminalExternalStatus(st envelope.Status) bool {
	return st.Terminal() || st == envelope.StatusCancelled || st == envelope.StatusExpired
}

func (b *Bridge) externalRelayFor(cfgPath string) (ExternalReplyClient, error) {
	cleaned := cleanAbs(cfgPath)
	if cleaned == "" {
		return nil, fmt.Errorf("empty external config path")
	}
	// Confine external config loading to the routes directory (e.g. ~/.config/tincan)
	// and any explicitly allowed local config directories (such as macOS
	// ~/Library/Application Support/tincan).
	allowedDirs := make([]string, 0, 1+len(b.cfg.AllowedExternalConfigDirs))
	if rd := cleanAbs(filepath.Dir(b.cfg.Routes.Path())); rd != "" {
		allowedDirs = append(allowedDirs, rd)
	}
	for _, d := range b.cfg.AllowedExternalConfigDirs {
		if cd := cleanAbs(d); cd != "" {
			allowedDirs = append(allowedDirs, cd)
		}
	}
	if !pathInAllowedDirs(cleaned, allowedDirs) {
		return nil, fmt.Errorf("external config %s is outside allowed config directories", cleaned)
	}

	b.extMu.Lock()
	defer b.extMu.Unlock()
	if r, ok := b.extRelays[cleaned]; ok {
		return r, nil
	}
	if b.cfg.ExternalRelayFactory != nil {
		r, err := b.cfg.ExternalRelayFactory(cleaned)
		if err != nil {
			return nil, err
		}
		b.extRelays[cleaned] = r
		return r, nil
	}
	cfg, err := client.LoadConfigFrom(cleaned)
	if err != nil {
		return nil, err
	}
	r, err := client.NewRelayFor(cfg)
	if err != nil {
		return nil, err
	}
	b.extRelays[cleaned] = r
	return r, nil
}

func pathInAllowedDirs(filePath string, allowedDirs []string) bool {
	if fi, err := os.Lstat(filePath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(filePath)
		if err != nil {
			return false
		}
		filePath = target
	}
	fileDir := cleanAbs(filepath.Dir(filePath))
	resolvedDir := ""
	if rd, err := filepath.EvalSymlinks(filepath.Dir(filePath)); err == nil {
		resolvedDir = cleanAbs(rd)
	}
	for _, dir := range allowedDirs {
		if dir == "" {
			continue
		}
		if resolvedDir != "" {
			if ad, err := filepath.EvalSymlinks(dir); err == nil {
				if resolvedDir == cleanAbs(ad) {
					return true
				}
				continue
			}
		}
		if fileDir == dir {
			return true
		}
	}
	return false
}

// reloadAuthFromDisk checks whether t3-auth.json changed on disk (for example
// after the owner runs `tincan t3 auth --full-access`) and hot-swaps the live
// bearer token on MCPClient without restarting the bridge.
func (b *Bridge) reloadAuthFromDisk(ctx context.Context) {
	if b.cfg.AuthPath == "" {
		return
	}
	fi, err := os.Stat(b.cfg.AuthPath)
	if err != nil {
		return
	}
	b.authMaintMu.Lock()
	unchanged := b.authFileInfo != nil &&
		os.SameFile(b.authFileInfo, fi) &&
		fi.ModTime().Equal(b.authFileInfo.ModTime()) &&
		fi.Size() == b.authFileInfo.Size()
	b.authMaintMu.Unlock()
	if unchanged {
		return
	}

	auth, err := LoadAuth(b.cfg.AuthPath)
	if err != nil {
		b.cfg.Logger.Printf("t3 bridge: ignore unreadable updated auth file %s: %v", b.cfg.AuthPath, err)
		b.authMaintMu.Lock()
		b.authFileInfo = fi
		b.authMaintMu.Unlock()
		return
	}
	if auth.Origin != "" && !strings.EqualFold(auth.Origin, b.cfg.T3.Origin()) {
		b.cfg.Logger.Printf("t3 bridge: auth file %s changed origin from %s to %s; restart tincan t3 serve to switch T3 servers", b.cfg.AuthPath, b.cfg.T3.Origin(), auth.Origin)
		b.authMaintMu.Lock()
		b.authFileInfo = fi
		b.authMaintMu.Unlock()
		return
	}
	tok := strings.TrimSpace(auth.Token)
	if tok == "" {
		return
	}
	hash := sha256.Sum256([]byte(tok))
	b.authMaintMu.Lock()
	sameToken := b.hasActiveToken && b.activeTokenHash == hash
	b.authFileInfo = fi
	if sameToken {
		b.authMaintMu.Unlock()
		return
	}
	b.activeTokenHash = hash
	b.hasActiveToken = true
	b.authMaintMu.Unlock()

	b.cfg.T3.SetToken(tok)
	ceiling := auth.RuntimeModeCeiling
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if caps, capErr := b.cfg.T3.Capabilities(cctx); capErr == nil && caps.RuntimeMode != "" {
		ceiling = caps.RuntimeMode
	}
	cancel()
	if ceiling != "" {
		b.cfg.Logger.Printf("t3 bridge: reloaded T3 credentials from %s (mode ceiling: %s)", b.cfg.AuthPath, ceiling)
	} else {
		b.cfg.Logger.Printf("t3 bridge: reloaded T3 credentials from %s", b.cfg.AuthPath)
	}
}

// checkAuthMaintenance handles automatic OAuth refresh_token rotation (when
// supported by the T3 server) and sends at most one daily Agent Tincan alert
// when the saved T3 token is within 5 days of expiry.
func (b *Bridge) checkAuthMaintenance(ctx context.Context) {
	if b.cfg.AuthPath == "" {
		return
	}
	now := b.cfg.Now()
	b.authMaintMu.Lock()
	if !b.lastAuthCheck.IsZero() && now.Sub(b.lastAuthCheck) < defaultAuthCheckInterval {
		b.authMaintMu.Unlock()
		return
	}
	b.lastAuthCheck = now
	b.authMaintMu.Unlock()

	auth, err := LoadAuth(b.cfg.AuthPath)
	if err != nil || auth.ExpiresAt.IsZero() {
		return
	}
	rem := auth.ExpiresAt.Sub(now)
	if auth.RefreshToken != "" && rem <= refreshLeadTime {
		next, rErr := RefreshOAuthToken(ctx, auth, nil)
		if rErr == nil {
			if sErr := SaveAuth(b.cfg.AuthPath, next); sErr == nil {
				b.cfg.T3.SetToken(next.Token)
				tok := strings.TrimSpace(next.Token)
				hash := sha256.Sum256([]byte(tok))
				fi, _ := os.Stat(b.cfg.AuthPath)
				b.authMaintMu.Lock()
				b.activeTokenHash = hash
				b.hasActiveToken = tok != ""
				if fi != nil {
					b.authFileInfo = fi
				}
				b.authMaintMu.Unlock()
				b.cfg.Logger.Printf("t3 bridge: rotated T3 OAuth token via refresh_token (new expiry %s)", next.ExpiresAt.Format(time.RFC3339))
				return
			}
		} else {
			b.cfg.Logger.Printf("t3 bridge: OAuth refresh_token attempt failed: %v", rErr)
		}
	}

	if b.cfg.NotifyExpiryAgent == "" || rem > expiryAlertLeadTime {
		return
	}
	today := now.UTC().Format("2006-01-02")
	snap, err := b.cfg.State.Snapshot()
	if err == nil && snap.LastExpiryAlertDate == today {
		return
	}
	var body string
	if rem <= 0 {
		body = fmt.Sprintf("T3 Code token in %s expired at %s. Renew it with: tincan t3 auth", b.cfg.AuthPath, auth.ExpiresAt.Format(time.RFC3339))
	} else {
		body = fmt.Sprintf("T3 Code token in %s expires in %s (%s). Renew it anytime with: tincan t3 auth", b.cfg.AuthPath, rem.Round(time.Hour), auth.ExpiresAt.Format(time.RFC3339))
	}
	sent, err := b.cfg.Relay.Send(ctx, b.cfg.NotifyExpiryAgent, body, envelope.KindAsk, "", false)
	if err != nil {
		b.cfg.Logger.Printf("t3 bridge: failed to send token expiry alert to %s: %v", b.cfg.NotifyExpiryAgent, err)
		return
	}
	_ = b.cfg.Routes.RecordNotice(sent.ID, b.cfg.NotifyExpiryAgent)
	_ = b.cfg.State.Update(func(d *StateData) error {
		d.LastExpiryAlertDate = today
		return nil
	})
}

func formatLateReplyWithRoute(res client.Result, rt OutboundRoute) string {
	from := res.Reply.From
	if from == "" {
		from = res.Request.To
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Agent Tincan reply from %s (request %s, status %s):", from, res.Request.ID, res.Reply.Status)
	if snippet := strings.TrimSpace(rt.PromptSnippet); snippet != "" {
		fmt.Fprintf(&sb, "\nRe: %q", snippet)
	}
	sb.WriteString("\n\n")
	sb.WriteString(truncateText(strings.TrimSpace(res.Reply.Body), maxReplyBodyChars))
	return sb.String()
}

func isRuntimeModeCeilingError(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "runtimemode") || strings.Contains(low, "runtime mode") || strings.Contains(low, "runtime_mode") || strings.Contains(low, "ceiling") || strings.Contains(low, "broader")
}

// NormalizeRuntimeMode maps canonical T3 runtime modes and friendly aliases
// (yolo, full, normal, supervised, edits) to their canonical T3 value.
// Empty input returns ("", true) so callers can apply their own default.
func NormalizeRuntimeMode(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", true
	case "full-access", "full", "normal", "yolo":
		return "full-access", true
	case "auto":
		return "auto", true
	case "auto-accept-edits", "accept-edits", "edits":
		return "auto-accept-edits", true
	case "approval-required", "supervised", "approve":
		return "approval-required", true
	case "inherit":
		return "inherit", true
	default:
		return "", false
	}
}

// RuntimeModeRank orders concrete T3 runtime modes from most supervised (0) to
// full-access (3). Unknown values and "inherit" return -1.
func RuntimeModeRank(mode string) int {
	norm, ok := NormalizeRuntimeMode(mode)
	if !ok {
		return -1
	}
	switch norm {
	case "approval-required":
		return 0
	case "auto-accept-edits":
		return 1
	case "auto":
		return 2
	case "full-access":
		return 3
	default:
		return -1
	}
}

// RuntimeModeMeets reports whether a token ceiling is at least as broad as the
// required runtime mode. Empty or "inherit" required modes are always satisfied;
// unknown or missing ceilings fail closed when a concrete mode is required.
func RuntimeModeMeets(ceiling, required string) bool {
	reqNorm, ok := NormalizeRuntimeMode(required)
	if !ok {
		return false
	}
	if reqNorm == "" || reqNorm == "inherit" {
		return true
	}
	cRank, rRank := RuntimeModeRank(ceiling), RuntimeModeRank(reqNorm)
	return cRank >= 0 && rRank >= 0 && cRank >= rRank
}
