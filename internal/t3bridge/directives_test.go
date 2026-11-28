package t3bridge

import (
	"testing"
	"time"
)

func TestExtractThreadID(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"28b76160-99e7-4dc4-a9f4-eb2be912a869", "28b76160-99e7-4dc4-a9f4-eb2be912a869"},
		{"https://app.t3.codes/threads/bf651c52-ff81-4c0b-baaf-939189abb9b8/28b76160-99e7-4dc4-a9f4-eb2be912a869", "28b76160-99e7-4dc4-a9f4-eb2be912a869"},
		{"https://app.t3.codes/threads/66559402-8ca1-472c-acea-53b579bc41fb/mcp%3Alaunch%3A896728777dfd5a71a8933f193edc42", "mcp:launch:896728777dfd5a71a8933f193edc42"},
		{"[My Thread](t3-thread://v2/env-1/thr-99)", "thr-99"},
		{"<https://app.t3.codes/threads/env-1/thr-2>.", "thr-2"},
		{"", ""},
		{"https://app.t3.codes/threads/", ""},
		{"bad/path", ""},
	}
	for _, tc := range cases {
		if got := ExtractThreadID(tc.in); got != tc.want {
			t.Errorf("ExtractThreadID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseDirective(t *testing.T) {
	d := ParseDirective("watch https://app.t3.codes/threads/env-1/thr-1 ping me when done", "")
	if d.Kind != DirectiveWatch || d.ThreadID != "thr-1" || d.Note != "ping me when done" || !d.TargetsExistingThread() {
		t.Fatalf("unexpected watch directive: %+v", d)
	}

	d = ParseDirective("unwatch thr-1", "")
	if d.Kind != DirectiveUnwatch || d.ThreadID != "thr-1" || !d.TargetsExistingThread() {
		t.Fatalf("unexpected unwatch directive: %+v", d)
	}

	d = ParseDirective("status [Fix Bug](t3-thread://v2/env-1/thr-7)", "")
	if d.Kind != DirectiveStatus || d.ThreadID != "thr-7" {
		t.Fatalf("unexpected status directive: %+v", d)
	}

	d = ParseDirective("thread: thr-4\nplease run the tests", "")
	if d.Kind != DirectiveSend || d.ThreadID != "thr-4" || d.Message != "please run the tests" {
		t.Fatalf("unexpected thread: directive: %+v", d)
	}

	d = ParseDirective("send https://app.t3.codes/threads/env-1/thr-4: good job", "")
	if d.Kind != DirectiveSend || d.ThreadID != "thr-4" || d.Message != "good job" {
		t.Fatalf("unexpected send directive: %+v", d)
	}

	d = ParseDirective("project: agent-tincan\nsummarize the last 3 commits", "")
	if d.Kind != DirectiveLaunch || d.Project != "agent-tincan" || d.Message != "summarize the last 3 commits" || d.TargetsExistingThread() {
		t.Fatalf("unexpected project directive: %+v", d)
	}

	d = ParseDirective("just fix the build", "my-repo")
	if d.Kind != DirectiveLaunch || d.Project != "my-repo" || d.Message != "just fix the build" {
		t.Fatalf("unexpected default launch directive: %+v", d)
	}
}

func TestParseStackedHeadersAndMagicDirectives(t *testing.T) {
	d := ParseDirective("project: agent-tincan\nworktree: feat/magic from origin/main\nprovider: codex\nmodel: astra\neffort: high\nmode: plan\n\nAudit the bridge", "")
	if d.Kind != DirectiveLaunch || d.Project != "agent-tincan" || d.Worktree != "feat/magic from origin/main" || d.Provider != "codex" || d.Model != "astra" || d.Effort != "high" || d.Mode != "plan" || d.Message != "Audit the bridge" || d.TargetsExistingThread() {
		t.Fatalf("stacked headers mismatch: %+v", d)
	}

	d = ParseDirective("threads agent-tincan running", "")
	if d.Kind != DirectiveThreads || d.Query != "agent-tincan running" || !d.TargetsExistingThread() {
		t.Fatalf("threads mismatch: %+v", d)
	}

	d = ParseDirective("find oauth ceiling", "")
	if d.Kind != DirectiveSearch || d.Query != "oauth ceiling" || !d.TargetsExistingThread() {
		t.Fatalf("find mismatch: %+v", d)
	}

	d = ParseDirective("projects", "")
	if d.Kind != DirectiveProjects || !d.TargetsExistingThread() {
		t.Fatalf("projects mismatch: %+v", d)
	}

	d = ParseDirective("models", "")
	if d.Kind != DirectiveModels || !d.TargetsExistingThread() {
		t.Fatalf("models mismatch: %+v", d)
	}

	d = ParseDirective("switch https://app.t3.codes/threads/e/thr-5 to gemini effort high", "")
	if d.Kind != DirectiveSwitch || d.ThreadID != "thr-5" || d.Model != "gemini" || d.Effort != "high" || !d.TargetsExistingThread() {
		t.Fatalf("switch mismatch: %+v", d)
	}

	d = ParseDirective("steer thr-5: skip linting", "")
	if d.Kind != DirectiveSteer || d.ThreadID != "thr-5" || d.SendMode != "steer" || d.Message != "skip linting" || !d.TargetsExistingThread() {
		t.Fatalf("steer mismatch: %+v", d)
	}

	d = ParseDirective("queue thr-5: then push", "")
	if d.Kind != DirectiveQueue || d.ThreadID != "thr-5" || d.SendMode != "queue" || d.Message != "then push" || !d.TargetsExistingThread() {
		t.Fatalf("queue mismatch: %+v", d)
	}

	d = ParseDirective("stop thr-5", "")
	if d.Kind != DirectiveStop || d.ThreadID != "thr-5" || !d.TargetsExistingThread() {
		t.Fatalf("stop mismatch: %+v", d)
	}

	d = ParseDirective("fork thr-5 to codex effort max: review this diff", "")
	if d.Kind != DirectiveFork || d.ThreadID != "thr-5" || d.Model != "codex" || d.Effort != "max" || d.Message != "review this diff" || !d.TargetsExistingThread() {
		t.Fatalf("fork mismatch: %+v", d)
	}

	d = ParseDirective("settle thr-5", "")
	if d.Kind != DirectiveOrganize || d.ThreadID != "thr-5" || d.OrganizeAction != "settle" || !d.TargetsExistingThread() {
		t.Fatalf("settle mismatch: %+v", d)
	}

	d = ParseDirective("snooze thr-5 2h", "")
	if d.Kind != DirectiveOrganize || d.ThreadID != "thr-5" || d.OrganizeAction != "snooze" || d.SnoozeDuration != 2*time.Hour || !d.TargetsExistingThread() {
		t.Fatalf("snooze mismatch: %+v", d)
	}
}
