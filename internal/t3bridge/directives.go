package t3bridge

import (
	"net/url"
	"strings"
	"time"
)

// DirectiveKind classifies an inbound Agent Tincan request addressed to the t3 teammate.
type DirectiveKind string

const (
	DirectiveLaunch   DirectiveKind = "launch"
	DirectiveWatch    DirectiveKind = "watch"
	DirectiveUnwatch  DirectiveKind = "unwatch"
	DirectiveStatus   DirectiveKind = "status"
	DirectiveSend     DirectiveKind = "send"
	DirectiveSteer    DirectiveKind = "steer"
	DirectiveQueue    DirectiveKind = "queue"
	DirectiveStop     DirectiveKind = "stop"
	DirectiveSwitch   DirectiveKind = "switch"
	DirectiveFork     DirectiveKind = "fork"
	DirectiveOrganize DirectiveKind = "organize"
	DirectiveThreads  DirectiveKind = "threads"
	DirectiveSearch   DirectiveKind = "search"
	DirectiveProjects DirectiveKind = "projects"
	DirectiveModels   DirectiveKind = "models"
)

// Directive is the parsed deterministic action from an inbound request body.
type Directive struct {
	Kind           DirectiveKind
	ThreadID       string
	Project        string
	Worktree       string // "", "true" (auto branch), or explicit branch name
	Provider       string
	Model          string
	Effort         string
	Mode           string // "", "full-access", "auto", "auto-accept-edits", "plan", "approval-required"
	SendMode       string // "auto", "steer", "queue"
	OrganizeAction string // "pin", "unpin", "snooze", "unsnooze", "settle", "unsettle", "archive", "unarchive"
	SnoozeDuration time.Duration
	Query          string
	Message        string
	Note           string
}

// TargetsExistingThread reports whether the directive reads or mutates an
// existing T3 thread, project/thread list, or server capabilities (and must
// therefore be refused for guests).
func (d Directive) TargetsExistingThread() bool {
	return d.Kind != DirectiveLaunch
}

// ParseDirective inspects optional stacked header lines (project:, worktree:,
// provider:, model:, effort:, mode:) and the action line of body for
// deterministic T3 directives, falling back to launching a new thread.
func ParseDirective(body, reqProject string) Directive {
	trimmed := strings.TrimSpace(body)
	d := Directive{
		Kind:    DirectiveLaunch,
		Project: strings.TrimSpace(reqProject),
	}

	// Consume leading stacked key: value headers.
	rem := trimmed
	for rem != "" {
		line, rest, hasRest := strings.Cut(rem, "\n")
		lt := strings.TrimSpace(line)
		if lt == "" {
			if !hasRest {
				rem = ""
				break
			}
			rem = strings.TrimSpace(rest)
			continue
		}
		key, val, ok := parseHeaderLine(lt)
		if !ok {
			break
		}
		switch key {
		case "project":
			d.Project = val
		case "worktree":
			d.Worktree = normalizeWorktreeHeader(val)
		case "provider":
			d.Provider = val
		case "model":
			d.Model = val
		case "effort":
			d.Effort = strings.ToLower(val)
		case "mode":
			d.Mode = normalizeModeHeader(val)
		}
		if !hasRest {
			rem = ""
			break
		}
		rem = strings.TrimSpace(rest)
	}

	if rem == "" {
		d.Message = trimmed
		return d
	}

	first, rest, _ := strings.Cut(rem, "\n")
	firstTrim := strings.TrimSpace(first)
	lower := strings.ToLower(firstTrim)
	restTrim := strings.TrimSpace(rest)

	switch {
	case lower == "projects" && restTrim == "":
		d.Kind = DirectiveProjects
		return d
	case lower == "models" && restTrim == "":
		d.Kind = DirectiveModels
		return d
	case (lower == "threads" || strings.HasPrefix(lower, "threads ") || strings.HasPrefix(lower, "threads:")) && restTrim == "":
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("threads"):]), ":"))
		d.Kind = DirectiveThreads
		d.Query = arg
		return d
	case strings.HasPrefix(lower, "find ") || strings.HasPrefix(lower, "find:"):
		q := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("find"):]), ":"))
		if q != "" {
			d.Kind = DirectiveSearch
			d.Query = q
			return d
		}
	case strings.HasPrefix(lower, "search ") || strings.HasPrefix(lower, "search:"):
		q := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("search"):]), ":"))
		if q != "" {
			d.Kind = DirectiveSearch
			d.Query = q
			return d
		}
	case strings.HasPrefix(lower, "watch ") || strings.HasPrefix(lower, "watch:"):
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("watch"):]), ":"))
		tok, note := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" {
			d.Kind = DirectiveWatch
			d.ThreadID = tid
			d.Note = joinLines(note, restTrim)
			return d
		}
	case strings.HasPrefix(lower, "unwatch ") || strings.HasPrefix(lower, "unwatch:"):
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("unwatch"):]), ":"))
		tok, _ := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" {
			d.Kind = DirectiveUnwatch
			d.ThreadID = tid
			return d
		}
	case strings.HasPrefix(lower, "status ") || strings.HasPrefix(lower, "status:"):
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[len("status"):]), ":"))
		tok, _ := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" {
			d.Kind = DirectiveStatus
			d.ThreadID = tid
			return d
		}
	case strings.HasPrefix(lower, "stop ") || strings.HasPrefix(lower, "stop:") || strings.HasPrefix(lower, "interrupt ") || strings.HasPrefix(lower, "interrupt:"):
		verbLen := len("stop")
		if strings.HasPrefix(lower, "interrupt") {
			verbLen = len("interrupt")
		}
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstTrim[verbLen:]), ":"))
		tok, reason := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" {
			d.Kind = DirectiveStop
			d.ThreadID = tid
			d.Message = joinLines(reason, restTrim)
			return d
		}
	case strings.HasPrefix(lower, "switch "):
		arg := strings.TrimSpace(firstTrim[len("switch "):])
		tok, after := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" && after != "" {
			target := strings.TrimSpace(after)
			if strings.HasPrefix(strings.ToLower(target), "to ") {
				target = strings.TrimSpace(target[3:])
			}
			prov, model, effort := parseSwitchTarget(target)
			if prov != "" || model != "" || effort != "" {
				d.Kind = DirectiveSwitch
				d.ThreadID = tid
				if prov != "" {
					d.Provider = prov
				}
				if model != "" {
					d.Model = model
				}
				if effort != "" {
					d.Effort = effort
				}
				return d
			}
		}
	case strings.HasPrefix(lower, "fork "):
		arg := strings.TrimSpace(firstTrim[len("fork "):])
		if tid, modelSpec, inlinePrompt := parseForkLine(arg); tid != "" {
			d.Kind = DirectiveFork
			d.ThreadID = tid
			if modelSpec != "" {
				prov, model, effort := parseSwitchTarget(modelSpec)
				if prov != "" {
					d.Provider = prov
				}
				if model != "" {
					d.Model = model
				}
				if effort != "" {
					d.Effort = effort
				}
			}
			d.Message = joinLines(inlinePrompt, restTrim)
			return d
		}
	case strings.HasPrefix(lower, "thread:"):
		arg := strings.TrimSpace(firstTrim[len("thread:"):])
		tok, inlineMsg := splitFirstToken(arg)
		if tid := ExtractThreadID(tok); tid != "" {
			d.Kind = DirectiveSend
			d.SendMode = "auto"
			d.ThreadID = tid
			d.Message = joinLines(inlineMsg, restTrim)
			return d
		}
	case strings.HasPrefix(lower, "send ") || strings.HasPrefix(lower, "steer ") || strings.HasPrefix(lower, "queue "):
		verb, arg := splitFirstToken(firstTrim)
		vlow := strings.ToLower(verb)
		if tid, inlineMsg := splitTargetAndMessage(arg); tid != "" {
			switch vlow {
			case "steer":
				d.Kind = DirectiveSteer
				d.SendMode = "steer"
			case "queue":
				d.Kind = DirectiveQueue
				d.SendMode = "queue"
			default:
				d.Kind = DirectiveSend
				d.SendMode = "auto"
			}
			d.ThreadID = tid
			d.Message = joinLines(inlineMsg, restTrim)
			return d
		}
	default:
		if action, arg, ok := parseOrganizePrefix(firstTrim); ok {
			tok, extra := splitFirstToken(arg)
			if tid := ExtractThreadID(tok); tid != "" {
				d.Kind = DirectiveOrganize
				d.ThreadID = tid
				d.OrganizeAction = action
				if action == "snooze" {
					if dur, err := time.ParseDuration(strings.TrimSpace(extra)); err == nil && dur > 0 {
						d.SnoozeDuration = dur
					} else {
						d.SnoozeDuration = time.Hour
					}
				}
				return d
			}
		}
	}

	d.Kind = DirectiveLaunch
	d.Message = rem
	return d
}

func parseHeaderLine(line string) (key, val string, ok bool) {
	k, v, found := strings.Cut(line, ":")
	if !found {
		return "", "", false
	}
	k = strings.ToLower(strings.TrimSpace(k))
	v = strings.TrimSpace(v)
	if v == "" {
		return "", "", false
	}
	switch k {
	case "project", "worktree", "provider", "model", "effort", "mode":
		return k, v, true
	}
	return "", "", false
}

func normalizeWorktreeHeader(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "false", "no", "0", "off", "root", "none":
		return ""
	case "true", "yes", "1", "on", "auto":
		return "true"
	default:
		return strings.TrimSpace(v)
	}
}

func normalizeModeHeader(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "full", "full-access", "normal", "yolo":
		return "full-access"
	case "auto":
		return "auto"
	case "auto-accept-edits", "accept-edits", "edits":
		return "auto-accept-edits"
	case "plan":
		return "plan"
	case "supervised", "approval-required", "approve":
		return "approval-required"
	default:
		return ""
	}
}

func splitTargetAndMessage(arg string) (tid, msg string) {
	tok, inlineMsg := splitFirstToken(arg)
	if trimmed, ok := strings.CutSuffix(tok, ":"); ok {
		tok = trimmed
	} else if !strings.Contains(tok, "://") {
		if target, after, ok := strings.Cut(arg, ":"); ok {
			tok = strings.TrimSpace(target)
			inlineMsg = strings.TrimSpace(after)
		}
	}
	return ExtractThreadID(tok), inlineMsg
}

func parseSwitchTarget(raw string) (provider, model, effort string) {
	fields := strings.Fields(raw)
	var rest []string
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		lf := strings.ToLower(f)
		if val, ok := strings.CutPrefix(lf, "effort:"); ok && val != "" {
			effort = val
			continue
		}
		if lf == "effort" && i+1 < len(fields) {
			effort = strings.ToLower(fields[i+1])
			i++
			continue
		}
		if val, ok := strings.CutPrefix(lf, "provider:"); ok && val != "" {
			provider = f[len("provider:"):]
			continue
		}
		if lf == "provider" && i+1 < len(fields) {
			provider = fields[i+1]
			i++
			continue
		}
		if val, ok := strings.CutPrefix(lf, "model:"); ok && val != "" {
			model = f[len("model:"):]
			continue
		}
		if lf == "model" && i+1 < len(fields) {
			model = fields[i+1]
			i++
			continue
		}
		rest = append(rest, f)
	}
	joined := strings.TrimSpace(strings.Join(rest, " "))
	if joined != "" && model == "" {
		if p, m, ok := strings.Cut(joined, "/"); ok && p != "" && m != "" && !strings.EqualFold(p, "opencode") && !strings.EqualFold(p, "lunaroute") {
			if provider == "" {
				provider = p
			}
			model = m
		} else {
			model = joined
		}
	}
	return provider, model, effort
}

func parseForkLine(arg string) (tid, modelSpec, prompt string) {
	tok, after := splitFirstToken(arg)
	if trimmed, ok := strings.CutSuffix(tok, ":"); ok {
		return ExtractThreadID(trimmed), "", after
	}
	tid = ExtractThreadID(tok)
	if tid == "" {
		return "", "", ""
	}
	after = strings.TrimSpace(after)
	if after == "" {
		return tid, "", ""
	}
	// Support `fork <id> to|as <model>: <prompt>` or `fork <id>: <prompt>`.
	lowAfter := strings.ToLower(after)
	if strings.HasPrefix(lowAfter, "as ") || strings.HasPrefix(lowAfter, "to ") {
		specAndPrompt := strings.TrimSpace(after[3:])
		if spec, p, ok := strings.Cut(specAndPrompt, ":"); ok {
			return tid, strings.TrimSpace(spec), strings.TrimSpace(p)
		}
		return tid, specAndPrompt, ""
	}
	if p, ok := strings.CutPrefix(after, ":"); ok {
		return tid, "", strings.TrimSpace(p)
	}
	return tid, "", after
}

func parseOrganizePrefix(line string) (action, arg string, ok bool) {
	verb, rest := splitFirstToken(line)
	if rest == "" {
		return "", "", false
	}
	v := strings.TrimSuffix(strings.ToLower(verb), ":")
	switch v {
	case "pin", "unpin", "snooze", "unsnooze", "settle", "unsettle", "archive", "unarchive":
		return v, rest, true
	}
	return "", "", false
}

// ExtractThreadID pulls a T3 thread identifier from a raw ID, an app.t3.codes
// URL, a t3-thread:// link, or a markdown link wrapping either.
func ExtractThreadID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Unwrap markdown link: [title](url)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, ")") {
		if idx := strings.LastIndex(s, "]("); idx >= 0 {
			s = s[idx+2 : len(s)-1]
		}
	}
	s = strings.Trim(s, "<>\"'.,;")
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return ""
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" && scheme != "t3-thread" {
			return ""
		}
		rawPath := u.EscapedPath()
		segs := strings.Split(strings.Trim(rawPath, "/"), "/")
		if len(segs) == 0 {
			return ""
		}
		last := segs[len(segs)-1]
		if last == "" || last == "threads" {
			return ""
		}
		decoded, err := url.PathUnescape(last)
		if err != nil {
			return ""
		}
		return sanitizeThreadID(decoded)
	}
	return sanitizeThreadID(s)
}

func sanitizeThreadID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || len(id) > 256 {
		return ""
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return ""
		}
	}
	return id
}

func splitFirstToken(s string) (first, rest string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	// Handle markdown links whose title contains spaces: [title text](url) rest
	if strings.HasPrefix(s, "[") {
		if idx := strings.Index(s, "]("); idx >= 0 {
			if end := strings.Index(s[idx+2:], ")"); end >= 0 {
				cut := idx + 2 + end + 1
				return strings.TrimSpace(s[:cut]), strings.TrimSpace(s[cut:])
			}
		}
	}
	for i, r := range s {
		if r == ' ' || r == '\t' {
			return s[:i], strings.TrimSpace(s[i+1:])
		}
	}
	return s, ""
}

func joinLines(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + "\n" + b
	}
}
