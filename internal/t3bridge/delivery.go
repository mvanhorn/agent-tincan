package t3bridge

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

// Late-reply delivery retry policy. A transient t3_thread_send failure is
// retried with exponential backoff (deliveryBackoffBase doubling up to
// deliveryBackoffMax); a permanent one stops the route after one log line.
const (
	deliveryBackoffBase = 5 * time.Second
	deliveryBackoffMax  = 10 * time.Minute
	// deliveryLogEvery bounds how often a still-failing route logs again.
	deliveryLogEvery = 10 * time.Minute
)

// deliveryErrClass says what to do after a failed late-reply delivery.
type deliveryErrClass int

const (
	deliveryTransient  deliveryErrClass = iota // retry with backoff
	deliveryPermanent                          // stop, fall back to the asker's inbox
	deliveryThreadGone                         // thread deleted: ack and drop
)

// permanentT3FailureCodes are OrchestratorMcpFailure codes that no retry can
// fix: the same call with the same token fails the same way until someone
// re-authorizes or acts in T3 Code directly.
var permanentT3FailureCodes = map[string]bool{
	"runtime_mode_escalation_denied": true,
	"permission_denied":              true,
	"forbidden":                      true,
	"access_denied":                  true,
	"invalid_argument":               true,
	"invalid_params":                 true,
	"invalid_input":                  true,
	"validation_failed":              true,
}

var t3FailureCodeRE = regexp.MustCompile(`"code"\s*:\s*"([A-Za-z0-9_.-]+)"`)

// t3FailureCode extracts the OrchestratorMcpFailure code from a T3 tool error,
// or "" when the error carries none.
func t3FailureCode(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if !strings.Contains(msg, "OrchestratorMcpFailure") {
		return ""
	}
	m := t3FailureCodeRE.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	return strings.ToLower(m[1])
}

// classifyDeliveryError sorts a t3_thread_send error into retry, give-up, or
// thread-gone. Anything not known to be permanent is treated as transient.
func classifyDeliveryError(err error) deliveryErrClass {
	if err == nil {
		return deliveryTransient
	}
	if code := t3FailureCode(err); code != "" {
		if permanentT3FailureCodes[code] {
			return deliveryPermanent
		}
		if code == "thread_not_found" {
			return deliveryThreadGone
		}
		return deliveryTransient
	}
	if isThreadGoneError(err) {
		return deliveryThreadGone
	}
	return deliveryTransient
}

// deliveryRetry tracks per-reply backoff for transient delivery failures. It
// is in memory only: a bridge restart retries once immediately, then backs off
// again.
type deliveryRetry struct {
	mu    sync.Mutex
	state map[string]*deliveryRetryState
}

type deliveryRetryState struct {
	failures     int
	next         time.Time
	lastLog      time.Time
	forwardedGen int64 // reply generation whose fallback notify was sent
}

func newDeliveryRetry() *deliveryRetry {
	return &deliveryRetry{state: map[string]*deliveryRetryState{}}
}

// ready reports whether key may be attempted at now.
func (d *deliveryRetry) ready(key string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.state[key]
	return !ok || !now.Before(st.next)
}

// failure records a transient failure for key and returns the failure count,
// the delay before the next attempt, and whether this failure should be logged
// (the first one, then at most once per deliveryLogEvery).
func (d *deliveryRetry) failure(key string, now time.Time) (int, time.Duration, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.state[key]
	if !ok {
		st = &deliveryRetryState{}
		d.state[key] = st
	}
	st.failures++
	delay := deliveryBackoffDelay(st.failures)
	st.next = now.Add(delay)
	logIt := st.lastLog.IsZero() || now.Sub(st.lastLog) >= deliveryLogEvery
	if logIt {
		st.lastLog = now
	}
	return st.failures, delay, logIt
}

// markForwarded records that the fallback notify for reply generation gen of
// key went out, so a retry after a failed route save does not send it again.
func (d *deliveryRetry) markForwarded(key string, gen int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.state[key]
	if !ok {
		st = &deliveryRetryState{}
		d.state[key] = st
	}
	st.forwardedGen = max(st.forwardedGen, gen)
}

// wasForwarded reports whether reply generation gen of key (or a later one)
// was forwarded since key's last clear. A newer generation is not covered.
func (d *deliveryRetry) wasForwarded(key string, gen int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.state[key]
	return ok && st.forwardedGen >= gen
}

// clear forgets key after a success or a give-up.
func (d *deliveryRetry) clear(key string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.state, key)
}

// deliveryBackoffDelay is base * 2^(failures-1), capped at deliveryBackoffMax.
func deliveryBackoffDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	delay := deliveryBackoffBase
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= deliveryBackoffMax {
			return deliveryBackoffMax
		}
	}
	return delay
}

// permanentDeliveryHint explains a permanent failure code in one clause.
func permanentDeliveryHint(code string) string {
	if code == "runtime_mode_escalation_denied" {
		return "the bridge token's runtime-mode ceiling is below the thread's mode; run `tincan t3 auth --full-access` and choose Full access on T3 Code's approval page (check with `tincan t3 doctor`)"
	}
	return "T3 Code refused the call and a retry will not change that"
}

// forwardUndeliverableReply sends a late reply that T3 Code refused to take
// into its thread to the asking teammate's Tincan inbox as a notify, so the
// asker still sees it on check_inbox. Replies to the notify are auto-acked.
func (b *Bridge) forwardUndeliverableReply(ctx context.Context, to string, res client.Result, rt OutboundRoute, code string) error {
	body := fmt.Sprintf("T3 Code refused to deliver this reply into T3 thread %s (%s), so the T3 bridge forwarded it here instead.\n\n%s",
		rt.ThreadID, code, formatLateReplyWithRoute(res, rt))
	sent, err := b.cfg.Relay.Send(ctx, to, body, envelope.KindNotify, "", false)
	if err != nil {
		return err
	}
	_ = b.cfg.Routes.RecordNotice(sent.ID, to)
	return nil
}

// RuntimeModeBelow reports whether a token clamped to ceiling cannot act on a
// thread running in mode. It is false when either mode is unknown.
func RuntimeModeBelow(ceiling, mode string) bool {
	c, m := RuntimeModeRank(ceiling), RuntimeModeRank(mode)
	return c >= 0 && m >= 0 && c < m
}

type relayBaseProvider interface {
	Base() string
}

func normalizeRelayURL(u string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(u)), "/")
}

// externalMatchesBridgeRelay reports whether ext (and rt.FromConfig) points at
// the same relay as the bridge itself. When a standalone teammate belongs to a
// different relay, forwarding through b.cfg.Relay would target the wrong relay.
func (b *Bridge) externalMatchesBridgeRelay(ext ExternalReplyClient, fromConfig string) bool {
	bp, ok := b.cfg.Relay.(relayBaseProvider)
	if !ok {
		return true
	}
	bridgeBase := normalizeRelayURL(bp.Base())
	if bridgeBase == "" {
		return true
	}
	if ep, ok := ext.(relayBaseProvider); ok {
		extBase := normalizeRelayURL(ep.Base())
		if extBase != "" {
			if extBase == bridgeBase {
				return true
			}
			if fromConfig != "" {
				if cfg, err := client.LoadConfigFrom(fromConfig); err == nil {
					for _, u := range cfg.RelayURLs {
						if normalizeRelayURL(u) == bridgeBase {
							return true
						}
					}
				}
			}
			return false
		}
	}
	if fromConfig != "" {
		if cfg, err := client.LoadConfigFrom(fromConfig); err == nil && strings.TrimSpace(cfg.Relay) != "" {
			if normalizeRelayURL(cfg.Relay) == bridgeBase {
				return true
			}
			for _, u := range cfg.RelayURLs {
				if normalizeRelayURL(u) == bridgeBase {
					return true
				}
			}
			return false
		}
	}
	return true
}

// giveUpExternalReply handles a reply T3 Code permanently refused for an
// external route. Reading it with Get already marked it seen in the asker's
// inbox, so it is forwarded there as a notify when the asker shares the
// bridge's relay. Each step is persisted before the next, so a failed save is
// retried without sending the notify again (a crash between the send and the
// final save can repeat it once).
func (b *Bridge) giveUpExternalReply(ctx context.Context, ext ExternalReplyClient, res client.Result, rt OutboundRoute, code string, cause error) {
	id := rt.RequestID
	retry := func(what string, err error) {
		n, delay, logIt := b.delivery.failure(id, b.cfg.Now())
		if logIt {
			b.cfg.Logger.Printf("t3 bridge: %s for undeliverable reply %s failed (attempt %d, next retry in %s): %v", what, id, n, delay, err)
		}
	}
	to := rt.FromAgent
	if to == "" {
		if err := b.cfg.Routes.MarkUndeliverable(id, code, false); err != nil {
			retry("save route", err)
			return
		}
		b.delivery.clear(id)
		b.cfg.Logger.Printf("t3 bridge: giving up on external late reply %s to thread %s (%s: %s); no asking agent recorded, read it with `tincan get %s`: %v",
			id, rt.ThreadID, code, permanentDeliveryHint(code), id, cause)
		return
	}
	if !b.externalMatchesBridgeRelay(ext, rt.FromConfig) {
		if err := b.cfg.Routes.MarkUndeliverable(id, code, false); err != nil {
			retry("save route", err)
			return
		}
		b.delivery.clear(id)
		b.cfg.Logger.Printf("t3 bridge: giving up on external late reply %s to thread %s (%s: %s); %s uses a different relay than the bridge, so not forwarding across relays; read it with `TINCAN_CONFIG=%s tincan get %s`: %v",
			id, rt.ThreadID, code, permanentDeliveryHint(code), to, rt.FromConfig, id, nonNilErr(cause))
		return
	}
	if !rt.Undeliverable {
		if err := b.cfg.Routes.MarkUndeliverable(id, code, true); err != nil {
			retry("save route", err)
			return
		}
	}
	gen := res.Reply.Generation
	if gen <= 0 {
		gen = 1
	}
	if !b.delivery.wasForwarded(id, gen) {
		if err := b.forwardUndeliverableReply(ctx, to, res, rt, code); err != nil {
			retry("forward to "+to, err)
			return
		}
		b.delivery.markForwarded(id, gen)
		b.cfg.Logger.Printf("t3 bridge: giving up on external late reply %s to thread %s (%s: %s); forwarded it to %s's Tincan inbox: %v",
			id, rt.ThreadID, code, permanentDeliveryHint(code), to, nonNilErr(cause))
	}
	if err := b.cfg.Routes.ClearForwardPending(id); err != nil {
		retry("save route", err)
		return
	}
	b.delivery.clear(id)
	_ = ext.AckReplies(ctx, nil, envelope.ReplyAck{ID: id, Generation: res.Reply.Generation})
}

func nonNilErr(err error) any {
	if err == nil {
		return "refused earlier"
	}
	return err
}
