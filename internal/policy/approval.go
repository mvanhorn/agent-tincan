package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

// DefaultHoldTTL is how long a held request waits for approval when
// approval.json sets no hold_ttl, or there is no file.
const DefaultHoldTTL = 2 * time.Hour

const defaultHoldTTL = DefaultHoldTTL

// ApprovalRuleKind classifies one target's gate rule in approval.json.
type ApprovalRuleKind string

const (
	ApprovalRuleAll    ApprovalRuleKind = "all"    // {"from": "*"}
	ApprovalRuleFrom   ApprovalRuleKind = "from"   // {"from": [...]}
	ApprovalRuleUnless ApprovalRuleKind = "unless" // {"unless": [...]}
)

// ApprovalRuleSpec is the validated form of one target's gate rule.
type ApprovalRuleSpec struct {
	Kind  ApprovalRuleKind `json:"kind"`
	Names []string         `json:"names,omitempty"`
}

// Equal reports whether r and other express the exact same rule.
func (r ApprovalRuleSpec) Equal(other ApprovalRuleSpec) bool {
	return r.Kind == other.Kind && slices.Equal(r.Names, other.Names)
}

// Describe renders the rule in plain words.
func (r ApprovalRuleSpec) Describe() string {
	switch r.Kind {
	case ApprovalRuleAll:
		return `hold all asks (from: "*")`
	case ApprovalRuleFrom:
		if len(r.Names) == 0 {
			return "hold no asks (from: [])"
		}
		return "hold asks involving " + strings.Join(r.Names, ", ") + " (sender, chain, contributors, or sender's open asks)"
	case ApprovalRuleUnless:
		if len(r.Names) == 0 {
			return "hold all asks (unless: [])"
		}
		return "hold all asks unless every involved agent is in [" + strings.Join(r.Names, ", ") + "]"
	default:
		return "unknown rule"
	}
}

// ApprovalSpec is a read-only validated snapshot of an approval.json file.
type ApprovalSpec struct {
	Path        string                      `json:"path,omitempty"`
	Missing     bool                        `json:"missing,omitempty"`
	Gate        map[string]ApprovalRuleSpec `json:"gate"`
	Notify      string                      `json:"notify,omitempty"`
	HoldTTL     time.Duration               `json:"hold_ttl"`
	HoldTTLText string                      `json:"hold_ttl_text,omitempty"`
	Mode        os.FileMode                 `json:"-"`
	ModeWarning string                      `json:"mode_warning,omitempty"`
}

type approvalRule struct {
	From   json.RawMessage `json:"from,omitempty"`
	Unless []string        `json:"unless,omitempty"`
}

type approvalConfig struct {
	Gate    map[string]approvalRule `json:"gate"`
	Notify  string                  `json:"notify,omitempty"`
	HoldTTL string                  `json:"hold_ttl,omitempty"`
}

// Approval reloads the owner's policy and retains its last valid target set.
type Approval struct {
	mu      sync.Mutex
	path    string
	good    *approvalConfig
	info    os.FileInfo
	ttl     time.Duration
	missing bool
}

// LoadApproval validates the initial policy. A missing file disables the gate.
func LoadApproval(path string) (*Approval, error) {
	a := &Approval{path: path}
	if _, err := a.reload(); err != nil {
		return nil, err
	}
	return a, nil
}

const maxApprovalBytes = 1 << 20

var approvalName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

func (a *Approval) reload() ([]byte, error) {
	raw, info, err := readApprovalFile(a.path, true)
	if errors.Is(err, os.ErrNotExist) {
		a.missing = true
		a.info = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c, ttl, err := parseApprovalBytes(raw)
	if err != nil {
		return nil, err
	}
	a.missing = false
	a.good = &c
	a.info = info
	a.ttl = ttl
	return raw, nil
}

// InspectApprovalFile reads and validates an approval.json candidate using the
// exact same parser and rules as the relay. Unlike LoadApproval, it accepts
// wider file permissions on a draft file and reports them in ModeWarning so
// operators can inspect changes before chmod 600.
func InspectApprovalFile(path string) (ApprovalSpec, error) {
	raw, info, err := readApprovalFile(path, false)
	if err != nil {
		return ApprovalSpec{Path: path, Missing: errors.Is(err, os.ErrNotExist), Gate: map[string]ApprovalRuleSpec{}, HoldTTL: defaultHoldTTL}, err
	}
	c, ttl, err := parseApprovalBytes(raw)
	if err != nil {
		return ApprovalSpec{Path: path, Gate: map[string]ApprovalRuleSpec{}, HoldTTL: defaultHoldTTL}, err
	}
	spec := ApprovalSpec{
		Path:        path,
		Gate:        make(map[string]ApprovalRuleSpec, len(c.Gate)),
		Notify:      c.Notify,
		HoldTTL:     ttl,
		HoldTTLText: c.HoldTTL,
		Mode:        info.Mode().Perm(),
	}
	if spec.Mode&0077 != 0 {
		spec.ModeWarning = fmt.Sprintf("%s has mode %04o; the relay requires mode 0600 (run chmod 600 %s)", path, spec.Mode, path)
	}
	for target, rule := range c.Gate {
		switch {
		case string(rule.From) == `"*"`:
			spec.Gate[target] = ApprovalRuleSpec{Kind: ApprovalRuleAll}
		case len(rule.From) > 0:
			var names []string
			_ = json.Unmarshal(rule.From, &names)
			spec.Gate[target] = ApprovalRuleSpec{Kind: ApprovalRuleFrom, Names: names}
		default:
			spec.Gate[target] = ApprovalRuleSpec{Kind: ApprovalRuleUnless, Names: slices.Clone(rule.Unless)}
		}
	}
	return spec, nil
}

func readApprovalFile(path string, strictMode bool) ([]byte, os.FileInfo, error) {
	entry, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read approval policy: %w", err)
	}
	if !entry.Mode().IsRegular() {
		return nil, nil, errors.New("approval.json must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read approval policy: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || (strictMode && info.Mode().Perm()&0077 != 0) {
		return nil, nil, errors.New("approval.json must be a regular file with mode 0600")
	}
	// Read the file on every check (it is capped at 1 MiB): an in-place edit
	// that keeps the size and modification time must still take effect.
	raw, err := io.ReadAll(io.LimitReader(f, maxApprovalBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(raw) > maxApprovalBytes {
		return nil, nil, errors.New("approval.json too large")
	}
	return raw, info, nil
}

func parseApprovalBytes(raw []byte) (approvalConfig, time.Duration, error) {
	if err := approvalJSON(json.NewDecoder(bytes.NewReader(raw))); err != nil {
		return approvalConfig{}, 0, errors.New("invalid approval.json: duplicate key, null, or malformed JSON")
	}
	var c approvalConfig
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return approvalConfig{}, 0, errors.New("invalid approval.json")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return approvalConfig{}, 0, errors.New("approval.json must contain one object")
	}
	// An omitted gate means no configured rules. Malformed or ambiguous rules
	// still fail closed because they may hide gates the owner intended to set.
	ttl := defaultHoldTTL
	if c.HoldTTL != "" {
		var err error
		ttl, err = time.ParseDuration(c.HoldTTL)
		if err != nil || ttl < time.Millisecond {
			return approvalConfig{}, 0, errors.New("hold_ttl must be a positive duration of at least 1ms")
		}
	}
	if c.Notify != "" && !approvalName.MatchString(c.Notify) {
		return approvalConfig{}, 0, errors.New("invalid approval notify agent")
	}
	for target, rule := range c.Gate {
		if !approvalName.MatchString(target) {
			return approvalConfig{}, 0, errors.New("invalid approval target")
		}
		if (len(rule.From) == 0) == (rule.Unless == nil) {
			return approvalConfig{}, 0, errors.New("approval rule requires exactly one of from or unless")
		}
		names := rule.Unless
		if len(rule.From) > 0 {
			var wildcard string
			if json.Unmarshal(rule.From, &wildcard) == nil && wildcard == "*" {
				rule.From = json.RawMessage(`"*"`)
				c.Gate[target] = rule
				continue
			}
			if err := json.Unmarshal(rule.From, &names); err != nil || names == nil {
				return approvalConfig{}, 0, errors.New("from must be '*' or an array of agent names")
			}
		}
		for _, name := range names {
			if !approvalName.MatchString(name) {
				return approvalConfig{}, 0, errors.New("invalid approval agent name")
			}
		}
	}
	return c, ttl, nil
}

// load reloads the policy and returns the copy to judge by with its hold
// TTL: the file's, or on reload failure the last good copy alongside the
// error. It returns no copy when there is no file, and when nothing valid
// was ever read. Nil-safe.
func (a *Approval) load() (*approvalConfig, time.Duration, error) {
	if a == nil {
		return nil, 0, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, err := a.reload()
	if a.good == nil || (err == nil && a.missing) {
		return nil, 0, err
	}
	return a.good, a.ttl, err
}

// Held evaluates the relay-recorded chain and sender, and with them the
// relay-recorded contributors: the agents whose text a task's ask carries,
// which a rule holds or passes exactly as if they were in the chain. A plain
// ask has none. On reload failure it
// holds all last-known gated targets; without a valid copy callers must reject.
// HoldTTL and ApprovalNotify are internal metadata, never accepted from clients.
func (a *Approval) Held(req *envelope.Request) (bool, error) {
	good, ttl, err := a.load()
	if good == nil {
		return false, err
	}
	rule, ok := good.Gate[req.To]
	if !ok {
		return false, nil
	}
	req.HoldTTL = ttl
	req.ApprovalNotify = good.Notify
	if err != nil {
		return true, err
	}
	if string(rule.From) == `"*"` {
		return true, nil
	}
	names := rule.Unless
	if len(rule.From) > 0 {
		_ = json.Unmarshal(rule.From, &names)
	}
	for _, name := range append(append(slices.Clone(req.Chain), req.From), req.Contributors...) {
		match := slices.Contains(names, name)
		if (rule.Unless != nil && !match) || (rule.Unless == nil && match) {
			return true, nil
		}
	}
	return false, nil
}

// Gated reports whether approval.json names target, whatever its rule, so
// some asks to it may be held. A broken file keeps the last good copy's
// targets, as Held does; with no good copy it fails closed and reports
// every target gated with the error. Nil-safe.
func (a *Approval) Gated(target string) (bool, error) {
	good, _, err := a.load()
	if good == nil {
		return err != nil, err
	}
	_, entry := good.Gate[target]
	return entry, nil
}

// holdDefaults reports whether the policy Held last read has an entry for
// target, and the hold TTL and notify target a default hold should use: the
// file's, or 2 hours and no notice when there is no file. Nil-safe.
func (a *Approval) holdDefaults(target string) (entry bool, ttl time.Duration, notify string) {
	if a != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
	}
	if a == nil || a.good == nil || a.missing {
		return false, defaultHoldTTL, ""
	}
	_, entry = a.good.Gate[target]
	return entry, a.ttl, a.good.Notify
}

// guestHold reloads the policy and gives the hold TTL and notify target for a
// guest's held ask, which is decided ahead of Held and so needs its own read.
// A bad file holds all the same, with the last good values or the defaults.
// Nil-safe.
func (a *Approval) guestHold(target string) (time.Duration, string) {
	_, _, _ = a.load()
	_, ttl, notify := a.holdDefaults(target)
	return ttl, notify
}

// Reject ambiguous JSON rather than letting a repeated field replace a rule.
func approvalJSON(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token == nil {
		return errors.New("null")
	}
	switch token {
	case json.Delim('{'):
		keys := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			name = strings.ToLower(name)
			if !ok || keys[name] {
				return errors.New("duplicate key")
			}
			keys[name] = true
			if err := approvalJSON(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	case json.Delim('['):
		for d.More() {
			if err := approvalJSON(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	return nil
}

// NotifyDestination reloads the operator destination. Invalid configuration
// never sends a notice using a stale destination.
func (a *Approval) NotifyDestination() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.reload(); err != nil || a.missing || a.good == nil {
		return ""
	}
	return a.good.Notify
}

// setNotifyDestination updates one field of a valid policy. Keep the raw
// values of the other fields so even an empty "unless" array survives.
func (a *Approval) setNotifyDestination(name string) error {
	if a == nil {
		return errors.New("approval policy updates are unavailable on this relay")
	}
	if name != "" && !approvalName.MatchString(name) {
		return errors.New("invalid approval notify agent")
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	raw, err := a.reload()
	if err != nil {
		return fmt.Errorf("cannot update approval.json: %w", err)
	}
	fields := map[string]json.RawMessage{}
	if raw == nil {
		fields["gate"] = json.RawMessage(`{}`)
	} else if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for key := range fields {
		if strings.EqualFold(key, "notify") {
			delete(fields, key)
		}
	}
	if name != "" {
		fields["notify"], err = json.Marshal(name)
		if err != nil {
			return err
		}
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		return err
	}
	if len(raw) > maxApprovalBytes {
		return errors.New("updated approval.json would be too large")
	}
	if err := writeApprovalAtomically(a.path, raw); err != nil {
		return fmt.Errorf("save approval.json: %w", err)
	}
	_, err = a.reload()
	return err
}

func writeApprovalAtomically(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".approval-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
