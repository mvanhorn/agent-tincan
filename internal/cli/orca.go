package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
)

var orcaID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const orcaSessionPrefix = "orca_session_id:"

type orcaChat struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Home   bool   `json:"home"`
	HomeOf string `json:"homeOf,omitempty"`
	Closed bool   `json:"closed"`
	Self   bool   `json:"self,omitempty"`
}

func (c orcaChat) ownerHome() bool { return c.Home && (c.HomeOf == "" || c.HomeOf == "owner") }

type orcaCLI struct {
	binary string
	bot    string
}

func (o orcaCLI) call(ctx context.Context, result any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	args = append(args, "--environment", "local", "--json")
	out, err := exec.CommandContext(ctx, o.binary, args...).Output()
	// Do not relay the CLI's raw errors or output: they can contain chat or host details.
	var response struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(out, &response) != nil || !response.OK || json.Unmarshal(response.Result, result) != nil {
		return fmt.Errorf("no usable receipt from Orca %s %s", args[0], args[1])
	}
	return err
}

func (o orcaCLI) chats(ctx context.Context) ([]orcaChat, error) {
	var result struct {
		Chats []orcaChat `json:"chats"`
	}
	err := o.call(ctx, &result, "bot", "chats", "--bot", o.bot, "--all")
	return result.Chats, err
}

func (o orcaCLI) caller(ctx context.Context) (string, error) {
	chats, err := o.chats(ctx)
	if err != nil {
		return "", err
	}
	var id string
	for _, c := range chats {
		if !c.Self {
			continue
		}
		if id != "" || c.Closed || !orcaID.MatchString(c.ID) {
			return "", errors.New("could not identify a unique open calling chat in Orca")
		}
		id = c.ID
	}
	if id == "" {
		return "", errors.New("could not identify the calling chat in Orca; use the normal Tincan ask and retrieve its reply by ID")
	}
	return id, nil
}

func (o orcaCLI) send(ctx context.Context, chat, notice string) (string, error) {
	var result struct {
		Status  string `json:"status"`
		Receipt struct {
			Session string `json:"orcaSessionId"`
			ID      string `json:"requestId"`
		} `json:"receipt"`
	}
	if err := o.call(ctx, &result, "agent", "send", orcaSessionPrefix+chat, notice); err != nil {
		return "", err
	}
	if result.Status != "accepted" || result.Receipt.Session != chat || !orcaID.MatchString(result.Receipt.ID) {
		return "", errors.New("no admission confirmation from Orca for the requested chat")
	}
	return result.Receipt.ID, nil
}

// Orca's replay flag can only replay an existing receipt. Reserve the attempt
// before calling it, so a lost result or a second bridge cannot start a second
// turn. The request or reply remains on the relay if admission is unconfirmed.
type orcaState string

func (s orcaState) path(key string) string {
	return filepath.Join(string(s), fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

func (s orcaState) reserve(key string) (bool, error) {
	f, err := os.OpenFile(s.path(key), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

func (s orcaState) record(key, value string) error {
	f, err := os.CreateTemp(string(s), "record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(value)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path(key))
}

func (s orcaState) read(key string) (string, error) {
	b, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(b), err
}

func orcaTarget(chats []orcaChat, links []string, project string) (string, bool) {
	var target string
	id, explicit := strings.CutPrefix(project, "orca.")
	if explicit && (!orcaID.MatchString(id) || !slices.Contains(links, id)) {
		return "", false
	}
	for _, chat := range chats {
		if chat.Closed || !orcaID.MatchString(chat.ID) {
			continue
		}
		if (explicit && chat.ID == id) || (!explicit && chat.ownerHome()) {
			if target != "" {
				return "", false
			}
			target = chat.ID
		}
	}
	return target, target != ""
}

type orcaBridge struct {
	bot   string
	relay *client.Relay
	host  orcaCLI
	state orcaState
	links []string
	log   func(string, ...any)
}

func (b orcaBridge) wake(ctx context.Context, key, route, chat, message string) error {
	fresh, err := b.state.reserve(key)
	if err != nil || !fresh {
		return err
	}
	if route != "" {
		if err := b.state.record("target:"+route, chat); err != nil {
			return err
		}
	}
	receipt, err := b.host.send(ctx, chat, message)
	if err != nil {
		return err
	}
	if err := b.state.record(key, receipt); err != nil {
		return err
	}
	b.log("Orca accepted the notice; check turn settlement with tincan orca doctor --receipt %s\n", receipt)
	return nil
}

func (b orcaBridge) incoming(ctx context.Context, chats []orcaChat, id string, revision int64) error {
	if !orcaRequestID(id) {
		return nil
	}
	req, err := b.relay.RequestRouting(ctx, id)
	if err != nil {
		return err
	}
	if req.Status != envelope.StatusQueued {
		return nil
	}
	if req.Kind == envelope.KindPing {
		ping := envelope.Request{ID: id, Kind: req.Kind}
		_, retry, err := client.AnswerPings(ctx, b.relay, client.Inbox{Requests: []envelope.Request{ping}}, "Orca bridge")
		client.RetryPongs(ctx, retry)
		return err
	}
	target, ok := orcaTarget(chats, b.links, req.Project)
	explicit := strings.HasPrefix(req.Project, "orca.")
	if !ok || (explicit && req.Guest) {
		return nil
	}
	claimHint := fmt.Sprintf("Run tincan orca claim %s --bot %s with your bot's Tincan config. Follow the instructions in the claim output. Do not drain the inbox.", id, b.bot)
	route := orcaAskKey(id, req.Round)
	key := route
	if revision != 0 {
		key += ":" + strconv.FormatInt(revision, 10)
	}
	return b.wake(ctx, key, route, target, "Agent Tincan request. "+claimHint)
}

func orcaAskKey(id string, round int) string {
	return fmt.Sprintf("ask:%s:%d", id, round)
}

func (b orcaBridge) lateReply(ctx context.Context, chats []orcaChat, res client.Result) error {
	id := res.Request.ID
	if res.Reply == nil || !orcaRequestID(id) {
		return nil
	}
	route, err := b.state.read("origin:" + id)
	if err != nil || route == "" {
		return err
	}
	origin, gen, _ := strings.Cut(route, ":")
	inlineGen, err := strconv.ParseInt(gen, 10, 64)
	if err != nil {
		return err
	}
	if !orcaID.MatchString(origin) || res.Reply.Generation <= inlineGen {
		return nil
	}
	for _, c := range chats {
		if c.ID == origin && !c.Closed {
			return b.wake(ctx, fmt.Sprintf("reply:%s:%d", id, res.Reply.Generation), "", origin,
				fmt.Sprintf("Agent Tincan has a delayed reply to request %s. Call get_reply for that ID to continue your work.", id))
		}
	}
	return nil
}

// Our wake text contains only a fixed instruction and relay-generated IDs.
var orcaRelayID = regexp.MustCompile(`^[a-f0-9]{20}$`)

func orcaRequestID(id string) bool { return orcaRelayID.MatchString(id) }

// WhoAmI authenticates a profile, but the roster owns wake and fallback data.
func orcaRelayProfile(ctx context.Context, r *client.Relay, name string) (client.AgentInfo, error) {
	me, err := r.WhoAmI(ctx)
	if err != nil {
		return client.AgentInfo{}, err
	}
	if name == "" || me.Name != name {
		return client.AgentInfo{}, errors.New("use the Orca bot's own joined Tincan config")
	}
	roster, err := r.Agents(ctx)
	if err != nil {
		return client.AgentInfo{}, err
	}
	for _, a := range roster {
		if a.Name == name {
			return a, nil
		}
	}
	return client.AgentInfo{}, errors.New("the bot's Tincan identity is missing from the roster")
}

func (b orcaBridge) tick(ctx context.Context) error {
	waiting, err := b.relay.PeekPage(ctx, 0, 0)
	if err != nil {
		return err
	}
	if len(waiting.Pending)+len(waiting.HiddenIDs)+len(waiting.Replies) == 0 {
		return nil
	}
	chats, err := b.host.chats(ctx)
	if err != nil {
		return err
	}
	var first error
	pendingOffset, replyOffset := 0, 0
	for {
		for _, p := range waiting.Pending {
			revision := int64(0)
			if waiting.Paged {
				revision = p.Rev
			}
			if err := b.incoming(ctx, chats, p.ID, revision); first == nil {
				first = err
			}
		}
		for _, id := range waiting.HiddenIDs {
			if err := b.incoming(ctx, chats, id, 0); first == nil {
				first = err
			}
		}
		for _, res := range waiting.Replies {
			if err := b.lateReply(ctx, chats, res); first == nil {
				first = err
			}
		}
		if !waiting.Paged || (!waiting.PendingMore && waiting.RepliesRemaining == 0) {
			return first
		}
		pendingOffset += len(waiting.Pending)
		replyOffset += len(waiting.Replies)
		waiting, err = b.relay.PeekPage(ctx, pendingOffset, replyOffset)
		if err != nil {
			return errors.Join(first, err)
		}
	}
}

func orcaCmd() *cobra.Command {
	var bot, bin string
	var links []string
	var titles bool
	var receipt, request string
	var wait time.Duration
	var project, parent string
	var asJSON bool
	cmd := &cobra.Command{Use: "orca", Short: "Connect an Orca bot to exact Tincan request and reply wakes", Args: cobra.NoArgs}
	cmd.PersistentFlags().StringVar(&bot, "bot", "", "stable bot ID from orca bot list --json")
	cmd.PersistentFlags().StringVar(&bin, "orca-bin", "", "path to the Orca CLI on the bot host")
	cmd.PersistentPreRunE = func(_ *cobra.Command, _ []string) error {
		if !orcaID.MatchString(bot) {
			return errors.New("--bot must be the stable Orca bot ID from orca bot list --json")
		}
		if bin == "" {
			bin = os.Getenv("ORCA_CLI_COMMAND")
		}
		if bin == "" {
			bin = "orca-ide"
		}
		return nil
	}
	host := func() orcaCLI { return orcaCLI{bin, bot} }
	state := func() (orcaState, error) {
		path := client.ConfigPath() + ".orca-" + bot
		return orcaState(path), os.MkdirAll(path, 0700)
	}
	serve := &cobra.Command{Use: "serve", Short: "Route queued requests and delayed replies on the Orca host", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, cfg, err := connect()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			me, err := orcaRelayProfile(ctx, r, cfg.Agent)
			if err != nil {
				return err
			}
			if me.Wake != "wait" || me.Fallback != "" {
				return errors.New("use the bot's joined config and set its relay wake to wait with no agent fallback before running the bridge")
			}
			r.SetSession("") // inspect replies addressed to any session; never consume them
			h := host()
			if _, err := h.chats(ctx); err != nil {
				return err
			}
			for _, id := range links {
				if !orcaID.MatchString(id) {
					return errors.New("--link must be a chat ID from orca bot chats --json")
				}
			}
			s, err := state()
			if err != nil {
				return err
			}
			b := orcaBridge{bot: bot, relay: r, host: h, state: s, links: links, log: cmd.PrintErrf}
			ticker := time.NewTicker(3 * time.Second)
			defer ticker.Stop()
			for {
				if err := b.tick(ctx); err != nil && ctx.Err() == nil {
					cmd.PrintErrf("Orca bridge: %v\n", err)
				}
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
				}
			}
		}}
	serve.Flags().StringArrayVar(&links, "link", nil, "allow exact asks to this chat ID (repeatable)")
	chats := &cobra.Command{Use: "chats", Short: "Inspect the Home Chat and opt-in links", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows, err := host().chats(cmd.Context())
			if err != nil {
				return err
			}
			for _, c := range rows {
				if !orcaID.MatchString(c.ID) || (!c.ownerHome() && !slices.Contains(links, c.ID)) {
					continue
				}
				availability := "listed as open"
				if c.Closed {
					availability = "unavailable"
				}
				label := "Home Chat"
				if slices.Contains(links, c.ID) {
					label = "orca." + c.ID
				}
				cmd.Printf("%s: %s", label, availability)
				if titles {
					cmd.Printf(" %q", c.Title)
				}
				cmd.Println()
			}
			return nil
		}}
	chats.Flags().StringArrayVar(&links, "link", nil, "chat IDs configured on serve (repeatable)")
	chats.Flags().BoolVar(&titles, "titles", false, "print chat titles locally")
	ask := &cobra.Command{Use: "ask <teammate> <message>", Short: "Ask from the Orca chat identified by the host", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := envelope.ValidProject(project); err != nil {
				return err
			}
			ctx := cmd.Context()
			origin, err := host().caller(ctx)
			if err != nil {
				return err
			}
			r, cfg, err := connect()
			if err != nil {
				return err
			}
			me, err := orcaRelayProfile(ctx, r, cfg.Agent)
			if err != nil {
				return err
			}
			if me.Wake != "wait" {
				return errors.New("use the bot bridge's joined config with relay wake set to wait")
			}
			s, err := state()
			if err != nil {
				return err
			}
			r.SetSession("orca." + origin)
			res, err := r.Ask(client.WithProject(ctx, project), args[0], args[1], parent, 0, false)
			if err != nil {
				return err
			}
			inlineGen := int64(-1)
			if hold := client.ClampWait(wait); hold > 0 && (res.Target == nil || res.Target.SignedOutSite == "") {
				if result, waitErr := r.Get(ctx, res.Request.ID, hold); waitErr == nil {
					result.Target = res.Target
					res = result
				}
			}
			if res.Reply != nil {
				inlineGen = res.Reply.Generation
			}
			if err := s.record("origin:"+res.Request.ID, fmt.Sprintf("%s:%d", origin, inlineGen)); err != nil {
				return fmt.Errorf("ask %s sent, but its late-reply route could not be saved: %w", res.Request.ID, err)
			}
			if asJSON {
				return printResultJSON(cmd.OutOrStdout(), res)
			}
			cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatAskResult(res)))
			return nil
		}}
	ask.Flags().DurationVar(&wait, "wait", client.MaxInlineWait, "wait for an inline reply (max 20s)")
	ask.Flags().StringVar(&project, "project", "", "project label or linked orca.<chat-id> address")
	ask.Flags().StringVar(&parent, "parent", "", "request this ask continues")
	ask.Flags().BoolVar(&asJSON, "json", false, "print the result as JSON")
	claim := &cobra.Command{Use: "claim <id>", Short: "Claim a routed request for the verified Orca chat", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			o := host()
			id, err := o.caller(ctx)
			if err != nil {
				return err
			}
			r, _, err := connect()
			if err != nil {
				return err
			}
			reqRoute, err := r.RequestRouting(ctx, args[0])
			if err != nil {
				return err
			}
			s, err := state()
			if err != nil {
				return err
			}
			target, err := s.read("target:" + orcaAskKey(args[0], reqRoute.Round))
			if err != nil {
				return err
			}
			if target != id {
				return errors.New("this request is not addressed to this Orca chat")
			}
			r.SetSession("orca." + id)
			r.SetProject(reqRoute.Project)
			req, err := r.Claim(ctx, args[0])
			if err != nil {
				return err
			}
			cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatClaimedRequest(req)))
			return nil
		}}
	doctor := &cobra.Command{Use: "doctor", Short: "Check Orca chat discovery, turn receipt and Tincan settlement separately", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			r, cfg, err := connect()
			if err != nil {
				return err
			}
			me, err := orcaRelayProfile(ctx, r, cfg.Agent)
			if err != nil {
				return err
			}
			cmd.Printf("Tincan identity: %s, wake: %s\n", me.Name, me.Wake)
			if request != "" {
				res, err := r.Get(ctx, request, 0)
				if err != nil {
					return err
				}
				cmd.Printf("Tincan request: %s (reading an outbound result marks it seen)\n", res.Status)
			}
			o := host()
			rows, err := o.chats(ctx)
			if err != nil {
				return err
			}
			_, home := orcaTarget(rows, nil, "")
			cmd.Printf("Orca chat discovery: available; present owner Home Chat: %t\n", home)
			if receipt != "" {
				var turn struct {
					Status  string `json:"status"`
					Stage   string `json:"stage"`
					Outcome string `json:"outcome"`
				}
				err := o.call(ctx, &turn, "agent", "wait", receipt, "--timeout", "1")
				if turn.Status != "" {
					cmd.Printf("Orca turn: %s (stage: %s, outcome: %s)\n", turn.Status, turn.Stage, turn.Outcome)
				}
				return err
			}
			return nil
		}}
	doctor.Flags().StringVar(&receipt, "receipt", "", "Orca receipt ID to check for a turn outcome")
	doctor.Flags().StringVar(&request, "request", "", "Tincan request ID to check (marks an outbound reply seen)")
	cmd.AddCommand(serve, chats, ask, claim, doctor)
	return cmd
}
