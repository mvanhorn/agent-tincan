package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/policy"
	"github.com/mvanhorn/agent-tincan/internal/relay"
)

func approvalGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "approval",
		Short: "Inspect and validate approval.json policy files (read-only)",
	}
	cmd.AddCommand(approvalCheckCmd())
	return cmd
}

func approvalCheckCmd() *cobra.Command {
	var currentPath, relayURL, socket string
	var offline, asJSON bool
	cmd := &cobra.Command{
		Use:   "check <file>",
		Short: "Validate an approval.json candidate and preview what would change (read-only)",
		Long: `Validate a candidate approval.json using the same parser and rules as the
relay, compare it against the current policy, and show what would change for
each target without modifying any file or relay state.

Checks:
- JSON syntax, duplicate keys, nulls, unknown fields, hold_ttl, agent names,
  and file permissions (the relay requires mode 0600).
- Effective hold rule before and after, in plain words.
- Unknown or misspelled agent names in targets, from, unless, and notify
  (when a relay roster is available).
- Targets that lose or regain room eligibility and task-host eligibility
  (checked separately using the relay's own rules; any gate entry in
  approval.json blocks both, even {"from": []}).
- council, dot-web, duet-web, and pass targets whose default kind hold is
  overridden, turned off, or restored.
- Changes to hold_ttl and notify.

Works offline against <file> alone (and optional --current <file>), or online
against a relay (--relay, --socket, local admin socket, or saved config) to
check agent names, kinds, task hosts, and room memberships. When checking
against a remote --relay without --current, the local relay state dir is not
read; pass --current <file> to diff against the remote relay's policy.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			candidatePath := client.ExpandHome(args[0])
			candidate, err := policy.InspectApprovalFile(candidatePath)
			if err != nil {
				return fmt.Errorf("candidate %s: %w", candidatePath, err)
			}

			localSock := ""
			if !offline && socket == "" && relayURL == "" {
				localSock = localAdminSocket()
			}
			// Auto-load a local approval.json only when we are checking locally:
			// explicit --current, explicit --socket, --offline, or running on the
			// relay host (localAdminSocket present and no remote --relay).
			// Never silently diff a remote --relay check against an unrelated
			// local state directory.
			var current policy.ApprovalSpec
			var currentErr error
			resolvedCurrent := ""
			currentKnown := false
			switch {
			case cmd.Flags().Changed("current"):
				resolvedCurrent = client.ExpandHome(currentPath)
				current, currentErr = policy.InspectApprovalFile(resolvedCurrent)
				if currentErr != nil {
					return fmt.Errorf("current %s: %w", resolvedCurrent, currentErr)
				}
				currentKnown = true
			case socket != "":
				resolvedCurrent = filepath.Join(filepath.Dir(client.ExpandHome(socket)), "approval.json")
				current, currentErr = loadAutoCurrentApproval(resolvedCurrent)
				if current.Missing && currentErr == nil {
					resolvedCurrent = ""
				}
				currentKnown = true
			case offline || (relayURL == "" && localSock != ""):
				resolvedCurrent = filepath.Join(defaultStateDir(), "approval.json")
				current, currentErr = loadAutoCurrentApproval(resolvedCurrent)
				if current.Missing && currentErr == nil {
					resolvedCurrent = ""
				}
				currentKnown = true
			default:
				current = policy.ApprovalSpec{
					Missing: true,
					Gate:    map[string]policy.ApprovalRuleSpec{},
					HoldTTL: policy.DefaultHoldTTL,
				}
				currentKnown = false
			}

			var roster []client.AgentInfo
			var rooms []envelope.Room
			rosterChecked, roomsChecked := false, false
			if !offline {
				r, explicit, err := approvalCheckRelay(socket, relayURL)
				if err != nil {
					if explicit {
						return err
					}
				} else if r != nil {
					ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
					defer cancel()
					ro, rerr := r.Roster(ctx)
					if rerr != nil {
						if explicit {
							return rerr
						}
					} else {
						roster = ro.Agents
						rosterChecked = true
						if rms, rmErr := client.Rooms(ctx, r, true); rmErr == nil {
							rooms = rms
							roomsChecked = true
						}
					}
				}
			}

			rep := buildApprovalCheckReport(candidate, current, resolvedCurrent, currentKnown, currentErr, roster, rosterChecked, rooms, roomsChecked)
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), rep)
			}
			printApprovalCheck(cmd.OutOrStdout(), rep)
			return nil
		},
	}
	cmd.Flags().StringVar(&currentPath, "current", "", "current approval.json to compare against (default: local relay state dir's approval.json when checking locally)")
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL for live roster and room checks")
	cmd.Flags().StringVar(&socket, "socket", "", "relay admin socket (when running on the relay host)")
	cmd.Flags().BoolVar(&offline, "offline", false, "skip contacting a relay (validate file and compare locally only)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the check report as JSON")
	return cmd
}

func loadAutoCurrentApproval(path string) (policy.ApprovalSpec, error) {
	spec, err := policy.InspectApprovalFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return policy.ApprovalSpec{
			Path:    path,
			Missing: true,
			Gate:    map[string]policy.ApprovalRuleSpec{},
			HoldTTL: policy.DefaultHoldTTL,
		}, nil
	}
	return spec, err
}

// approvalCheckRelay connects to the relay for read-only roster and room
// lookups. explicit is true when the user passed --socket or --relay.
func approvalCheckRelay(socket, relayURL string) (*client.Relay, bool, error) {
	if socket != "" || relayURL != "" {
		r, err := adminRelay(socket, relayURL)
		return r, true, err
	}
	if localAdminSocket() != "" {
		r, err := adminRelay("", "")
		return r, false, err
	}
	cfg, err := client.LoadConfig()
	if err != nil || cfg.Relay == "" {
		return nil, false, nil
	}
	r, err := client.NewRelayFor(cfg)
	return r, false, err
}

type approvalFieldChange struct {
	Before  string `json:"before,omitempty"`
	After   string `json:"after"`
	Changed bool   `json:"changed"`
}

type approvalTargetDiff struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind,omitempty"`
	OnRoster    *bool    `json:"on_roster,omitempty"`
	BeforeGated bool     `json:"before_gated"`
	AfterGated  bool     `json:"after_gated"`
	BeforeRule  string   `json:"before_rule,omitempty"`
	AfterRule   string   `json:"after_rule"`
	Changed     bool     `json:"changed"`
	Effects     []string `json:"effects,omitempty"`
}

type approvalCheckReport struct {
	Valid         bool                 `json:"valid"`
	CandidatePath string               `json:"candidate_path"`
	CurrentPath   string               `json:"current_path,omitempty"`
	CurrentKnown  bool                 `json:"current_known"`
	RosterChecked bool                 `json:"roster_checked"`
	RoomsChecked  bool                 `json:"rooms_checked"`
	HoldTTL       approvalFieldChange  `json:"hold_ttl"`
	Notify        approvalFieldChange  `json:"notify"`
	Warnings      []string             `json:"warnings,omitempty"`
	Targets       []approvalTargetDiff `json:"targets"`
}

func buildApprovalCheckReport(
	candidate, current policy.ApprovalSpec,
	currentPath string,
	currentKnown bool,
	currentErr error,
	roster []client.AgentInfo,
	rosterChecked bool,
	rooms []envelope.Room,
	roomsChecked bool,
) approvalCheckReport {
	rep := approvalCheckReport{
		Valid:         true,
		CandidatePath: candidate.Path,
		CurrentPath:   currentPath,
		CurrentKnown:  currentKnown,
		RosterChecked: rosterChecked,
		RoomsChecked:  roomsChecked,
		HoldTTL: approvalFieldChange{
			After: candidate.HoldTTL.String(),
		},
		Notify: approvalFieldChange{
			After: candidate.Notify,
		},
		Targets: []approvalTargetDiff{},
	}

	if candidate.ModeWarning != "" {
		rep.Warnings = append(rep.Warnings, candidate.ModeWarning)
	}
	if currentKnown && currentErr != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("current approval policy at %s is invalid (%v); while invalid, the relay holds every target in its last good copy until fixed", currentPath, currentErr))
		current = policy.ApprovalSpec{Missing: true, Gate: map[string]policy.ApprovalRuleSpec{}, HoldTTL: policy.DefaultHoldTTL}
	}
	if currentKnown {
		rep.HoldTTL.Before = current.HoldTTL.String()
		rep.HoldTTL.Changed = current.HoldTTL != candidate.HoldTTL
		rep.Notify.Before = current.Notify
		rep.Notify.Changed = current.Notify != candidate.Notify
	}

	rosterByName := make(map[string]client.AgentInfo, len(roster))
	for _, a := range roster {
		rosterByName[a.Name] = a
	}
	roomsByAgent := map[string][]string{}
	for _, rm := range rooms {
		for _, member := range rm.Members {
			roomsByAgent[member] = append(roomsByAgent[member], rm.Name)
		}
	}
	for member := range roomsByAgent {
		slices.Sort(roomsByAgent[member])
	}

	if rosterChecked && candidate.Notify != "" {
		if _, ok := rosterByName[candidate.Notify]; !ok {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("notify agent %q is not on the current roster", candidate.Notify))
		}
	}

	// Collect all targets named in either before (when known) or after.
	targetSet := map[string]bool{}
	if currentKnown {
		for t := range current.Gate {
			targetSet[t] = true
		}
	}
	for t := range candidate.Gate {
		targetSet[t] = true
	}
	targets := make([]string, 0, len(targetSet))
	for t := range targetSet {
		targets = append(targets, t)
	}
	slices.Sort(targets)

	for _, target := range targets {
		beforeRule, beforeGated := current.Gate[target]
		if !currentKnown {
			beforeRule, beforeGated = policy.ApprovalRuleSpec{}, false
		}
		afterRule, afterGated := candidate.Gate[target]
		agent, inRoster := rosterByName[target]
		kind := agent.Kind
		isGuest := !agent.GuestUntil.IsZero()

		diff := approvalTargetDiff{
			Name:        target,
			Kind:        kind,
			BeforeGated: beforeGated,
			AfterGated:  afterGated,
			AfterRule:   effectiveHoldRule(afterRule, afterGated, kind),
		}
		if currentKnown {
			diff.BeforeRule = effectiveHoldRule(beforeRule, beforeGated, kind)
			diff.Changed = beforeGated != afterGated || (beforeGated && !beforeRule.Equal(afterRule))
		}
		if rosterChecked {
			ok := inRoster
			diff.OnRoster = &ok
		}

		// Unknown / misspelled names in candidate rules.
		if rosterChecked && afterGated {
			if !inRoster {
				rep.Warnings = append(rep.Warnings, fmt.Sprintf("target %q is not on the current roster (gates nothing)", target))
			}
			for _, name := range afterRule.Names {
				if _, ok := rosterByName[name]; ok {
					continue
				}
				switch afterRule.Kind {
				case policy.ApprovalRuleFrom:
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("target %q: %q in from list is not on the current roster (never matches, so asks from it will not be held)", target, name))
				case policy.ApprovalRuleUnless:
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("target %q: %q in unless list is not on the current roster (not exempted, so asks involving the intended agent will be held)", target, name))
				}
			}
		}

		// Separate room eligibility and task-host eligibility using the relay's
		// own kind refusal rules (for example, phone and web chat agents can
		// join rooms but cannot host tasks).
		roomRefusal := ""
		taskHostRefusal := ""
		kindKnown := rosterChecked && inRoster
		if kindKnown {
			roomRefusal = relay.RoomKindRefusal(kind, isGuest)
			taskHostRefusal = relay.TaskHostKindRefusal(kind, isGuest)
		}

		switch {
		case !currentKnown && afterGated:
			diff.Effects = append(diff.Effects, describeGateAddedEligibility(kindKnown, roomRefusal, taskHostRefusal, false))
			if rosterChecked && agent.TaskHost {
				msg := fmt.Sprintf("%s is currently a named task host and will be suspended", target)
				diff.Effects = append(diff.Effects, msg)
				rep.Warnings = append(rep.Warnings, msg)
			}
			if roomsChecked && len(roomsByAgent[target]) > 0 {
				msg := fmt.Sprintf("%s is currently in room(s) %s and will be blocked from reading or posting", target, strings.Join(roomsByAgent[target], ", "))
				diff.Effects = append(diff.Effects, msg)
				rep.Warnings = append(rep.Warnings, msg)
			}
		case currentKnown && !beforeGated && afterGated:
			diff.Effects = append(diff.Effects, describeGateAddedEligibility(kindKnown, roomRefusal, taskHostRefusal, true))
			if rosterChecked && agent.TaskHost {
				msg := fmt.Sprintf("%s is currently a named task host and will be suspended", target)
				diff.Effects = append(diff.Effects, msg)
				rep.Warnings = append(rep.Warnings, msg)
			}
			if roomsChecked && len(roomsByAgent[target]) > 0 {
				msg := fmt.Sprintf("%s is currently in room(s) %s and will be blocked from reading or posting", target, strings.Join(roomsByAgent[target], ", "))
				diff.Effects = append(diff.Effects, msg)
				rep.Warnings = append(rep.Warnings, msg)
			}
		case currentKnown && beforeGated && !afterGated:
			diff.Effects = append(diff.Effects, describeGateRemovedEligibility(kindKnown, roomRefusal, taskHostRefusal))
		case currentKnown && beforeGated && afterGated && afterRule.Kind == policy.ApprovalRuleFrom && len(afterRule.Names) == 0:
			diff.Effects = append(diff.Effects, `still blocked from rooms and task hosting ({"from": []} is still a gate entry)`)
		}

		// Default kind hold overrides / restores.
		switch {
		case policy.HoldByDefault(kind):
			if (!currentKnown || !beforeGated) && afterGated {
				if afterRule.Kind == policy.ApprovalRuleFrom && len(afterRule.Names) == 0 {
					diff.Effects = append(diff.Effects, fmt.Sprintf("turns OFF default kind hold for %s (asks will no longer be held by default)", kind))
				} else {
					diff.Effects = append(diff.Effects, fmt.Sprintf("replaces default kind hold for %s with explicit gate rule", kind))
				}
			} else if currentKnown && beforeGated && !afterGated {
				diff.Effects = append(diff.Effects, fmt.Sprintf("restores default kind hold for %s (all asks will be held by default)", kind))
			}
		case !rosterChecked && policy.HoldByDefault(target):
			if (!currentKnown || !beforeGated) && afterGated {
				if afterRule.Kind == policy.ApprovalRuleFrom && len(afterRule.Names) == 0 {
					diff.Effects = append(diff.Effects, fmt.Sprintf("if %s has kind %s: turns OFF its default kind hold", target, target))
				} else {
					diff.Effects = append(diff.Effects, fmt.Sprintf("if %s has kind %s: replaces its default kind hold with this explicit rule", target, target))
				}
			} else if currentKnown && beforeGated && !afterGated {
				diff.Effects = append(diff.Effects, fmt.Sprintf("if %s has kind %s: restores its default kind hold", target, target))
			}
		}

		rep.Targets = append(rep.Targets, diff)
	}

	return rep
}

func describeGateAddedEligibility(kindKnown bool, roomRefusal, taskHostRefusal string, isDiff bool) string {
	verb := "loses"
	if !isDiff {
		verb = "blocks"
	}
	if !kindKnown {
		return fmt.Sprintf(`%s room and task-host eligibility (any gate entry blocks rooms and task hosting, even {"from": []})`, verb)
	}
	switch {
	case roomRefusal == "" && taskHostRefusal == "":
		return fmt.Sprintf(`%s room eligibility and task-host eligibility (any gate entry blocks both, even {"from": []})`, verb)
	case roomRefusal == "" && taskHostRefusal != "":
		return fmt.Sprintf(`%s room eligibility (any gate entry blocks rooms, even {"from": []}); already ineligible for task hosting (%s)`, verb, taskHostRefusal)
	case roomRefusal != "" && taskHostRefusal == "":
		return fmt.Sprintf(`%s task-host eligibility (any gate entry blocks task hosting, even {"from": []}); already ineligible for rooms (%s)`, verb, roomRefusal)
	default:
		return fmt.Sprintf(`adds approval.json gate (already ineligible for rooms: %s; already ineligible for task hosting: %s)`, roomRefusal, taskHostRefusal)
	}
}

func describeGateRemovedEligibility(kindKnown bool, roomRefusal, taskHostRefusal string) string {
	if !kindKnown {
		return "regains approval.json eligibility for rooms and task hosting (subject to agent kind)"
	}
	switch {
	case roomRefusal == "" && taskHostRefusal == "":
		return "regains room eligibility and task-host eligibility"
	case roomRefusal == "" && taskHostRefusal != "":
		return fmt.Sprintf("regains room eligibility (still ineligible for task hosting: %s)", taskHostRefusal)
	case roomRefusal != "" && taskHostRefusal == "":
		return fmt.Sprintf("regains task-host eligibility (still ineligible for rooms: %s)", roomRefusal)
	default:
		return fmt.Sprintf("removes approval.json gate restriction (still ineligible for rooms: %s; still ineligible for task hosting: %s)", roomRefusal, taskHostRefusal)
	}
}

func effectiveHoldRule(rule policy.ApprovalRuleSpec, gated bool, kind string) string {
	if gated {
		return rule.Describe()
	}
	if policy.HoldByDefault(kind) {
		return fmt.Sprintf("hold all asks by default (kind %s)", kind)
	}
	return "no hold rule (delivers immediately)"
}

func printApprovalCheck(w io.Writer, rep approvalCheckReport) {
	fmt.Fprintf(w, "Candidate: %s (valid)\n", rep.CandidatePath)
	switch {
	case !rep.CurrentKnown:
		fmt.Fprintln(w, "Current:   (not provided; pass --current <file> to diff against the remote relay's approval.json)")
	case rep.CurrentPath != "":
		fmt.Fprintf(w, "Current:   %s\n", rep.CurrentPath)
	default:
		fmt.Fprintln(w, "Current:   (none)")
	}
	if !rep.RosterChecked {
		fmt.Fprintln(w, "Mode:      offline (no relay contacted; roster, kind, room, and task-host checks skipped)")
	}

	fmt.Fprintln(w)
	if !rep.CurrentKnown {
		fmt.Fprintf(w, "hold_ttl: %s\n", rep.HoldTTL.After)
	} else if rep.HoldTTL.Changed {
		fmt.Fprintf(w, "hold_ttl: %s -> %s\n", rep.HoldTTL.Before, rep.HoldTTL.After)
	} else {
		fmt.Fprintf(w, "hold_ttl: %s (unchanged)\n", rep.HoldTTL.After)
	}
	fmtNotify := func(s string) string {
		if s == "" {
			return "(none)"
		}
		return s
	}
	if !rep.CurrentKnown {
		fmt.Fprintf(w, "notify:   %s\n", fmtNotify(rep.Notify.After))
	} else if rep.Notify.Changed {
		fmt.Fprintf(w, "notify:   %s -> %s\n", fmtNotify(rep.Notify.Before), fmtNotify(rep.Notify.After))
	} else {
		fmt.Fprintf(w, "notify:   %s (unchanged)\n", fmtNotify(rep.Notify.After))
	}

	if len(rep.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings:")
		for _, warn := range rep.Warnings {
			fmt.Fprintf(w, "  - %s\n", warn)
		}
	}

	if len(rep.Targets) == 0 {
		fmt.Fprintln(w, "\nTargets: (none)")
	} else {
		fmt.Fprintln(w, "\nTargets:")
		for _, t := range rep.Targets {
			header := t.Name
			if t.Kind != "" {
				header += " (" + t.Kind + ")"
			} else if t.OnRoster != nil && !*t.OnRoster {
				header += " (not on roster)"
			}
			fmt.Fprintf(w, "  %s:\n", header)
			switch {
			case !rep.CurrentKnown:
				fmt.Fprintf(w, "    rule:   %s\n", t.AfterRule)
			case t.Changed:
				fmt.Fprintf(w, "    before: %s\n", t.BeforeRule)
				fmt.Fprintf(w, "    after:  %s\n", t.AfterRule)
			default:
				fmt.Fprintf(w, "    rule:   %s (unchanged)\n", t.AfterRule)
			}
			for _, eff := range t.Effects {
				fmt.Fprintf(w, "    effect: %s\n", eff)
			}
		}
	}

	fmt.Fprintln(w, "\nNote: approval rules match sender, chain, contributors (task authors/commenters and names on open asks with the sender), and clarification answers.")
}
