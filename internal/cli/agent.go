package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/history"
	"github.com/mvanhorn/agent-tincan/internal/onboard"
	"github.com/mvanhorn/agent-tincan/internal/relay"
	"github.com/mvanhorn/agent-tincan/internal/t3bridge"
	"github.com/mvanhorn/agent-tincan/internal/wake"
)

func connect() (*client.Relay, client.Config, error) {
	cfg, err := client.LoadConfig()
	if err != nil {
		return nil, cfg, err
	}
	if err := boundTo(bound, cfg); err != nil {
		return nil, cfg, err
	}
	if cfg.Relay == "" {
		return nil, cfg, errors.New("no relay configured: run `tincan join <code> --relay http://tincan-relay` or set TINCAN_RELAY")
	}
	r, err := client.NewRelayFor(cfg)
	if err == nil {
		r.SetSession(os.Getenv("TINCAN_SESSION"))
	}
	if err == nil && client.NeedsRelayInfo(cfg) {
		// Learn the relay key and addresses (and refresh them daily), so
		// this agent can find the relay again if its address changes.
		left, end := WithTimeLeft(context.Background())
		ctx, cancel := context.WithTimeout(left, 5*time.Second)
		client.LearnRelayKey(ctx, r)
		cancel()
		end()
	}
	return r, cfg, err
}

// BoundEnv is set by the Blood client on the helpers it starts and the
// commands it hands over: the agent and the relay addresses they work with,
// separated by spaces. Go reads the config again, which may have been given to
// another agent or relay since, and must not send their messages there.
const BoundEnv = "TINCAN_BOUND"

// TimeLeftEnv is set by the Blood client on a command with a time limit that it
// hands over: how many milliseconds of it are left.
const TimeLeftEnv = "TINCAN_TIME_LEFT_MS"

// EventsAfterEnv is set by the Blood client on a helper that takes over from
// one whose MCP events are lost: the number its own start after.
const EventsAfterEnv = "TINCAN_EVENTS_AFTER"

var (
	bound, timeLeft = takeEnv(BoundEnv), takeEnv(TimeLeftEnv)
	eventsAfter     = max(0, whole(takeEnv(EventsAfterEnv)))
	started         = time.Now()
)

func whole(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// takeEnv reads a variable that speaks of this command only, not of ones it
// starts.
func takeEnv(name string) string {
	v := os.Getenv(name)
	os.Unsetenv(name)
	return v
}

// WithTimeLeft is ctx, ending when the time a command was handed over with is up.
func WithTimeLeft(ctx context.Context) (context.Context, context.CancelFunc) {
	if ms, err := strconv.Atoi(timeLeft); err == nil && ms > 0 {
		return context.WithDeadline(ctx, started.Add(time.Duration(ms)*time.Millisecond))
	}
	return context.WithCancel(ctx)
}

func boundTo(bound string, cfg client.Config) error {
	if bound == "" {
		return nil
	}
	agent, relays, _ := strings.Cut(bound, " ")
	if cfg.Agent != agent || !slices.ContainsFunc(strings.Fields(relays), func(r string) bool { return strings.TrimRight(r, "/") == strings.TrimRight(cfg.Relay, "/") }) {
		return errors.New("nothing was sent: the config was given to another agent or relay meanwhile")
	}
	return nil
}

// learnRelayInfo asks the relay for its key and addresses and saves them to
// the config cfg was just written to, so the agent can find the relay again
// if its address changes. join and rejoin call it right away rather than
// leaving it to the next command, which a service agent (history serve, web
// serve) never runs. Quiet on failure: the next connect tries again.
func learnRelayInfo(ctx context.Context, cfg client.Config) {
	r, err := client.NewRelayFor(cfg)
	if err != nil {
		return
	}
	learnRelayKeyWithin(ctx, r)
}

// learnRelayKeyWithin is client.LearnRelayKey with the same 5-second bound
// connect uses, so a relay that accepts the connection but never answers
// cannot hold up join, rejoin or a service's startup.
func learnRelayKeyWithin(ctx context.Context, r *client.Relay) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client.LearnRelayKey(ctx, r)
}

// proxyCredsFlag turns on taking proxy credentials from the environment
// (client.Config.ProxyCredentialsFromEnv), for join and rejoin.
const (
	proxyCredsFlag  = "proxy-credentials-from-env"
	proxyCredsUsage = "save --proxy without its password; each command takes the current one from HTTPS_PROXY, HTTP_PROXY or ALL_PROXY on the same host (for sandboxes that mint a new proxy password per shell)"
)

// savedProxyConfig is cfg as join and rejoin save it: with credentials from
// the environment on, the proxy is saved without its password, which would
// soon expire.
func savedProxyConfig(cfg client.Config) client.Config {
	if cfg.ProxyCredentialsFromEnv {
		cfg.Proxy = client.WithoutProxyPassword(cfg.Proxy)
	}
	return cfg
}

// applyProxyCredsFlag applies --proxy-credentials-from-env to cfg. Turning it
// on without a proxy from --proxy or TINCAN_PROXY also drops the password
// saved in the config: that is the migration a 407 asks for, and the saved
// password is the one that expired, so DialProxy must borrow the current
// one from the environment instead.
func applyProxyCredsFlag(cmd *cobra.Command, cfg *client.Config, on bool) {
	if !cmd.Flags().Changed(proxyCredsFlag) {
		return
	}
	cfg.ProxyCredentialsFromEnv = on
	if on && !cmd.Flags().Changed("proxy") && os.Getenv("TINCAN_PROXY") == "" {
		cfg.Proxy = client.WithoutProxyPassword(cfg.Proxy)
	}
}

// printProxyCredsNote says, after join or rejoin, that the proxy password
// was left out of the config and where commands find it instead.
func printProxyCredsNote(cmd *cobra.Command, cfg client.Config) {
	if !cfg.ProxyCredentialsFromEnv || cfg.Proxy == "" {
		return
	}
	host := cfg.Proxy
	if u, err := url.Parse(cfg.Proxy); err == nil {
		host = u.Hostname()
	}
	cmd.Printf("Proxy password not saved: each command takes it from HTTPS_PROXY, HTTP_PROXY or ALL_PROXY when that proxy's host is %s.\n", host)
}

// setRelay points cfg at url. The relay key and addresses belong to the old
// relay, so a different url drops them: if learnRelayInfo then fails, the
// config must not pair the new address with the old relay's key.
func setRelay(cfg *client.Config, url string) {
	if strings.TrimRight(url, "/") != strings.TrimRight(cfg.Relay, "/") {
		cfg.RelayKey, cfg.RelayURLs, cfg.RelayInfoAt = "", nil, time.Time{}
	}
	cfg.Relay = url
}

func agentCmds() []*cobra.Command {
	return []*cobra.Command{heldCmd(), approvalCmd("approve"), approvalCmd("deny"), joinCmd(), joinRequestsCmd(), joinDecisionCmd(true), joinDecisionCmd(false), inviteCmd(), kindCmd(), goodAtCmd(), removeCmd(), agentsCmd(), askCmd(), getCmd(), inboxCmd(), progressCmd(), replyCmd(), answerCmd(), cancelCmd(), waitCmd(), watchCmd(), schedulesCmd(), unscheduleCmd()}
}

func joinCmd() *cobra.Command {
	var relayURL, proxy string
	var replace, credsFromEnv bool
	var request []string
	cmd := &cobra.Command{
		Use:   "join <code> | join --request <name>[:kind][,...] --relay <url>",
		Short: "Join this machine to the mesh with an invite code, or ask the owner to let it join",
		Long: `Join this machine to the mesh with an invite code from an admin:

  tincan join <code> --relay http://tincan-relay

Or, with no invite, ask the owner to let this machine join under new names:

  tincan join --request codex --relay http://tincan-relay
  tincan join --request codex,helper:hermes --relay http://tincan-relay

Each entry is a name, or name:kind; a bare name that is a known kind (codex,
claude-code, hermes, ...) gets that kind. The command prints a matching code
and waits. The owner sees the request with the same code on the phone page,
or with tincan join-requests on the relay host, and approves it there; this
machine then collects its agents and saves their configs. One name is saved
to the usual config (TINCAN_CONFIG when set); several are saved to
<name>.json each in the same folder, and the command prints the
TINCAN_CONFIG= line for each. Stopped while waiting, the same command picks
the request up again. A request expires 10 minutes after filing. A machine
that reaches the relay through a proxy joins with an invite instead.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("request") {
				if len(args) > 0 {
					return errors.New("tincan join --request takes no invite code")
				}
				return nil
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("request") {
				if replace {
					return errors.New("--replace does not apply to --request: a join request never repoints a config that names another agent (give a second agent its own TINCAN_CONFIG instead)")
				}
				return runJoinRequest(cmd, relayURL, request, proxy)
			}
			cfg, _ := client.LoadConfig()
			if relayURL != "" {
				setRelay(&cfg, relayURL)
			}
			if cmd.Flags().Changed("proxy") {
				cfg.Proxy = proxy
			}
			applyProxyCredsFlag(cmd, &cfg, credsFromEnv)
			if cfg.Relay == "" {
				return errors.New("--relay is required the first time (for example http://tincan-relay)")
			}
			r, err := client.NewRelay(cfg.Relay, cfg.DialProxy())
			if err != nil {
				return err
			}
			name, err := r.Join(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			// The invite code does not say which agent it joins, so the check
			// comes after the relay answers. Refusing before saving keeps the
			// agent already using this config from acting as the new one.
			if cfg.Agent != "" && cfg.Agent != name && !replace {
				return fmt.Errorf("%s already belongs to agent %q, so joining as %q here would make %q act as %q. "+
					"For a second agent on this machine, set TINCAN_CONFIG to a new file and save it there without a new invite: "+
					"TINCAN_CONFIG=<new file> tincan rejoin --relay %s --name %s. "+
					"To repoint this config to %q instead, run tincan join again with --replace",
					client.ConfigPath(), cfg.Agent, name, cfg.Agent, name, cfg.Relay, name, name)
			}
			cfg.Agent = name
			if err := client.SaveConfig(savedProxyConfig(cfg)); err != nil {
				return err
			}
			learnRelayInfo(cmd.Context(), cfg)
			cmd.Printf("Joined as %q. Config saved to %s\n", name, client.ConfigPath())
			printProxyCredsNote(cmd, cfg)
			return nil
		},
	}
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL, e.g. http://tincan-relay")
	cmd.Flags().StringVar(&proxy, "proxy", "", "proxy for relay traffic (for sandboxes whose default proxy cannot reach the tailnet)")
	cmd.Flags().BoolVar(&credsFromEnv, proxyCredsFlag, false, proxyCredsUsage)
	cmd.Flags().BoolVar(&replace, "replace", false, "repoint a config that already names a different agent (use TINCAN_CONFIG=<new file> for a second agent instead)")
	cmd.Flags().StringSliceVar(&request, "request", nil, "with no invite: ask the owner to let this machine join as these agents, each name or name:kind (comma-separated)")
	return cmd
}

func inviteCmd() *cobra.Command {
	var relayURL, socket, kind, guestFor string
	var guest, noHold bool
	var guestAsk []string
	cmd := &cobra.Command{
		Use:   "invite <name>",
		Short: "Create a one-time code that joins a machine as <name> (admin devices only)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !guest && (len(guestAsk) > 0 || guestFor != "" || noHold) {
				return errors.New("--ask, --for and --no-hold need --guest")
			}
			var in client.GuestInvite
			if guest {
				var err error
				if in, err = guestInvite(kind, guestAsk, guestFor, noHold); err != nil {
					return err
				}
			}
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			if guest {
				inv, err := r.InviteGuest(cmd.Context(), args[0], in)
				if err != nil {
					return err
				}
				printGuestInvite(cmd, args[0], inv, guestRelayURL(cmd.Context(), r, relayURL, socket))
				return nil
			}
			code, err := r.InviteKind(cmd.Context(), args[0], kind)
			if err != nil {
				return olderRelayKind(err, args[0], kind, true)
			}
			valid := "valid 10 minutes"
			if kind != "" {
				valid = "kind " + kind + ", " + valid
			}
			relay := inviteRelayURL(relayURL, socket)
			if relayURL == "" {
				// Over an admin socket (explicit or this machine's own), ask
				// the relay where agents reach it.
				var urls struct {
					RelayURLs []string `json:"relay_urls"`
				}
				if r.Raw(cmd.Context(), "GET", "/v1/admin/urls", nil, &urls) == nil && len(urls.RelayURLs) > 0 && (socket != "" || strings.HasPrefix(r.Base(), "http://tincan-admin")) {
					relay = urls.RelayURLs[0]
				}
			}
			cmd.Printf("Invite code for %q (%s): %s\nOn that machine run:\n  tincan join %s --relay %s\n"+
				"(for a second agent on a machine that already runs one, prefix with TINCAN_CONFIG=<new file>)\n\n"+
				"Or paste this into the agent:\n\n  Join my Agent Tincan team as %s. Your invite code is %s (valid 10 minutes).\n"+
				"  The relay is %s. Follow https://agenttincan.com/agents.txt, part B.\n",
				args[0], valid, code, code, relay, args[0], code, relay)
			return nil
		},
	}
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL (default: saved config)")
	cmd.Flags().StringVar(&socket, "socket", "", "relay admin socket (when running on the relay host)")
	cmd.Flags().StringVar(&kind, "kind", "", "the agent's runtime (hermes, codex, ...), recorded on join so tincan onboard tailors its block")
	cmd.Flags().BoolVar(&guest, "guest", false, "invite someone outside the team, who may only ask the teammates in --ask, until --for runs out")
	cmd.Flags().StringSliceVar(&guestAsk, "ask", nil, "with --guest: the teammates the guest may ask")
	cmd.Flags().StringVar(&guestFor, "for", "", "with --guest: how long the guest lasts, such as 12h or 7d (30 days at most)")
	cmd.Flags().BoolVar(&noHold, "no-hold", false, "with --guest: do not hold this guest's asks for your approval (approval.json still applies)")
	return cmd
}

// guestInvite reads invite's guest flags.
func guestInvite(kind string, ask []string, term string, noHold bool) (client.GuestInvite, error) {
	switch {
	case kind != "":
		return client.GuestInvite{}, errors.New("a guest takes no --kind")
	case len(ask) == 0:
		return client.GuestInvite{}, errors.New("--guest needs --ask, the teammates the guest may ask")
	case term == "":
		return client.GuestInvite{}, errors.New("--guest needs --for, how long the guest lasts, such as 12h or 7d")
	}
	d, err := guestTerm(term)
	if err != nil {
		return client.GuestInvite{}, err
	}
	return client.GuestInvite{Ask: ask, ForSeconds: int64(d / time.Second), NoHold: noHold}, nil
}

// guestTerm reads a Go duration, or a whole number of days such as 7d.
func guestTerm(term string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(term, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(term)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("--for %q: use a time such as 12h or 7d", term)
	}
	return d, nil
}

// guestRelayURL is the address a guest joins by. A guest is on another
// tailnet, where a short machine name means nothing, so the relay's own full
// address wins over the one the owner reaches it by.
func guestRelayURL(ctx context.Context, r *client.Relay, relayURL, socket string) string {
	var urls struct {
		RelayURLs []string `json:"relay_urls"`
	}
	if r.Raw(ctx, "GET", "/v1/admin/urls", nil, &urls) == nil && len(urls.RelayURLs) > 0 {
		return urls.RelayURLs[0]
	}
	return inviteRelayURL(relayURL, socket)
}

// printGuestInvite gives the owner the code and what has to happen on the
// tailnet for it to work.
func printGuestInvite(cmd *cobra.Command, name string, inv client.GuestInvited, relay string) {
	cmd.Printf("Guest invite code for %q (valid 10 minutes): %s\n", name, inv.Code)
	cmd.Printf("Lasts until %s, and may ask: %s.\n\n", inv.GuestUntil.Local().Format(time.RFC1123), strings.Join(inv.GuestAsks, ", "))
	cmd.Printf("1. Share the relay machine with the guest's Tailscale account, from the machine's Share option in the Tailscale admin console.\n" +
		"   Share in this direction only: a guest's machine shared into your tailnet is quarantined and cannot reach the relay.\n")
	cmd.Printf("2. Once they accept the share, have them run:\n  tincan join %s --relay %s\n\n", inv.Code, relay)
	cmd.Printf("Its asks wait for you in tincan held, unless this guest has --no-hold.\n")
	if !inv.HoldAlerts {
		cmd.Printf("Warning: nothing will tell you when a guest's ask is held. Run tincan relay notify <agent>, subscribe a phone to push, or check tincan held yourself.\n")
	}
}

// olderRelayKind turns a relay's "unknown kind" rejection of a kind this
// client knows into an upgrade hint. The relay checks kinds against its own
// list, so a relay older than this client refuses kinds added since, while
// onboarding (which runs here) already knows them. invite says whether the
// rejected call was an invite; otherwise it was tincan kind on an existing
// agent, which needs no new invite.
func olderRelayKind(err error, name, kind string, invite bool) error {
	apiErr, ok := errors.AsType[*client.APIError](err)
	if !ok || apiErr.Code != http.StatusBadRequest || !strings.Contains(apiErr.Message, "unknown kind") ||
		kind == "" || !onboard.KnownKind(kind) {
		return err
	}
	if invite {
		return fmt.Errorf("%w. The relay is older than this tincan and does not know kind %s yet: upgrade the relay to this release and restart it, "+
			"or leave %s without a kind (tincan invite %s with no --kind) and tailor its block with tincan onboard --kind %s=%s", err, kind, name, name, name, kind)
	}
	return fmt.Errorf("%w. The relay is older than this tincan and does not know kind %s yet, so %s keeps its current kind: upgrade the relay to this release and restart it, "+
		"or pass tincan onboard --kind %s=%s every time you generate its block (that override is not saved on the relay)", err, kind, name, name, kind)
}

// olderRelayGoodAt turns an older relay's plain "404 page not found" for
// the good-at route into an upgrade hint. The route's own 404, for an agent
// the relay does not know, comes as a JSON error and passes through.
func olderRelayGoodAt(err error) error {
	apiErr, ok := errors.AsType[*client.APIError](err)
	if !ok || apiErr.Code != http.StatusNotFound || !strings.Contains(apiErr.Message, "page not found") {
		return err
	}
	return fmt.Errorf("%w. The relay is older than this tincan and cannot store good-at lines yet: upgrade the relay to this release and restart it", err)
}

// inviteRelayURL is the relay URL to print in an invite's join line: the
// --relay flag, else the saved config (or TINCAN_RELAY) when the invite
// went through it, else a placeholder. An invite over the admin socket
// never falls back to the saved relay, which may name a different relay
// than the one the socket serves.
func inviteRelayURL(flag, socket string) string {
	if flag != "" {
		return flag
	}
	if socket != "" {
		return "<relay URL>"
	}
	if cfg, _ := client.LoadConfig(); cfg.Relay != "" {
		return cfg.Relay
	}
	return "<relay URL>"
}

func removeCmd() *cobra.Command {
	var relayURL, socket string
	cmd := &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove an agent from the mesh immediately (admin devices only)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			if err := r.Remove(cmd.Context(), args[0]); err != nil {
				return err
			}
			cmd.Printf("Removed %q.\n", args[0])
			return nil
		},
	}
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL (default: saved config)")
	cmd.Flags().StringVar(&socket, "socket", "", "relay admin socket (when running on the relay host)")
	return cmd
}

// printHeld writes the held-work line to stderr when the relay's last
// response said this agent holds claimed asks it has not replied to.
func printHeld(cmd *cobra.Command, r *client.Relay) {
	held, _ := r.Held()
	if n := client.FormatHeld(held, time.Now()); n != "" {
		fmt.Fprint(cmd.ErrOrStderr(), n)
	}
}

func relayFor(override string) (*client.Relay, client.Config, error) {
	if override == "" {
		return connect()
	}
	cfg, _ := client.LoadConfig()
	cfg.Relay = override
	if err := boundTo(bound, cfg); err != nil {
		return nil, cfg, err
	}
	r, err := client.NewRelayFor(cfg)
	return r, cfg, err
}

func agentsCmd() *cobra.Command {
	var relayURL, socket string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "List agents in the mesh, whether they are online, how they wake, when each last called the relay, and which tincan build each runs",
		Long: `List agents in the mesh, whether they are online, how they wake, when each
last called the relay, and which tincan build each last called with. The
first line, "# relay version X", names the relay's own build, so an agent
that has not run tincan upgrade stands out. It starts with "# " so scripts
can skip it; every other line is one agent.

Works from any joined agent (saved config). An admin device that never joined
passes --relay <url> (or sets TINCAN_RELAY). The relay host needs no flags:
its local admin socket is used, like the other admin commands (--socket
names one elsewhere).

--json prints the relay's roster document instead. An admin device also
gets each agent's Tailscale node there (node_id, node_name, node_user);
agents and virtual agents (ChatGPT, Sesame) never carry them.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if socket == "" && relayURL == "" && localAdminSocket() == "" {
				if cfg, _ := client.LoadConfig(); cfg.Relay == "" {
					return errors.New("no relay configured: on an admin device pass --relay <url> (or set TINCAN_RELAY), on the relay host pass --socket <state-dir>/admin.sock, or run `tincan join <code> --relay <url>` on an agent")
				}
			}
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			ro, err := r.Roster(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd, ro)
			}
			cmd.Print(formatRoster(ro, time.Now()))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the roster as JSON (with node fields on an admin device)")
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL (default: saved config or TINCAN_RELAY)")
	cmd.Flags().StringVar(&socket, "socket", "", "relay admin socket (when running on the relay host)")
	return cmd
}

// formatRoster is formatAgents with a first line naming the relay's own
// build, when the relay reports one. The line starts with "# " so a script
// reading one agent per line can skip it.
func formatRoster(ro client.Roster, now time.Time) string {
	out := formatAgents(ro.Agents, now)
	if ro.RelayVersion != "" {
		out = "# relay version " + ro.RelayVersion + "\n" + out
	}
	return out
}

func formatAgents(agents []client.AgentInfo, now time.Time) string {
	var b strings.Builder
	for _, a := range agents {
		fmt.Fprintf(&b, "%-14s %-8s", a.Name, a.State())
		if status := a.StatusField(now); status != "" {
			fmt.Fprintf(&b, " %s", status)
		}
		fmt.Fprintf(&b, " wake=%s %s", a.WakeLabel(), a.LastSeen(now))
		if overdue := a.OverdueNote(now); overdue != "" {
			fmt.Fprintf(&b, " %s", overdue)
		}
		if a.Kind != "" {
			fmt.Fprintf(&b, " kind=%s", a.Kind)
		}
		if a.Version != "" {
			fmt.Fprintf(&b, " version=%s", a.Version)
		}
		if backlog := a.Backlog(now); backlog != "" {
			fmt.Fprintf(&b, " %s", backlog)
		}
		if signedOut := a.SignedOutField(now); signedOut != "" {
			fmt.Fprintf(&b, " %s", signedOut)
		}
		if unanswered := a.UnansweredField(now); unanswered != "" {
			fmt.Fprintf(&b, " %s", unanswered)
		}
		if record := a.StatsField(); record != "" {
			fmt.Fprintf(&b, " %s", record)
		}
		if workingOn := a.WorkingOnField(); workingOn != "" {
			fmt.Fprintf(&b, " %s", workingOn)
		}
		if fallback := a.FallbackField(); fallback != "" {
			fmt.Fprintf(&b, " %s", fallback)
		}
		if host := a.TaskHostField(); host != "" {
			fmt.Fprintf(&b, " %s", host)
		}
		if goodAt := a.GoodAtField(); goodAt != "" {
			fmt.Fprintf(&b, " %s", goodAt)
		}
		if self := a.SelfField(); self != "" {
			fmt.Fprintf(&b, " %s", self)
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return "No agents have joined yet.\n"
	}
	return b.String()
}

func askCmd() *cobra.Command {
	var wait time.Duration
	var parent, project, at, every, thenTo, source, about string
	var notify, asJSON, urgent, quiet bool
	var attach []string
	cmd := &cobra.Command{
		Use:   "ask <agent[,agent...]> <message...>",
		Short: "Ask another agent to do something and wait briefly for the reply",
		Long: `Ask another agent to do something and wait briefly for the reply.

With --at, --every or both the relay sends the ask later or on a repeat
instead, as a new request with every send check applied at that time.
"tincan schedules" lists yours and "tincan unschedule" stops one.`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := envelope.ValidProject(project); err != nil {
				return err
			}
			if !envelope.ValidSource(source) || source != "" && notify {
				return errors.New("--source takes a short lowercase label on an ask, such as mail or meeting")
			}
			if source != "" && (cmd.Flags().Changed("at") || cmd.Flags().Changed("every")) {
				return errors.New("use tasks add --source for scheduled work from outside the team")
			}
			if err := checkThenArgs(thenTo, args, notify, attach); err != nil {
				return err
			}
			r, cfg, err := connect()
			if err != nil {
				return err
			}
			t3ThreadID := strings.TrimSpace(os.Getenv("T3CODE_THREAD_ID"))
			var t3Routes *t3bridge.RouteStore
			t3FromCfg := cleanAbsPath(client.ConfigPath())
			if t3ThreadID != "" {
				if routesPath, ok := t3BridgeRoutesPath(client.ConfigPath(), cfg); ok {
					t3Routes = t3bridge.NewRouteStore(routesPath)
				}
			}
			defer printHeld(cmd, r)
			ctx := client.WithAskSource(client.WithProject(cmd.Context(), project), source)
			ctx = client.WithAskAbout(client.WithQuietAsk(ctx, quiet), about)
			body := strings.Join(args[1:], " ")
			if thenTo != "" {
				// The message and the follow-on are one argument each.
				body = args[1]
			}
			targets, err := client.NormalizeTargets(strings.Split(args[0], ","), "")
			if err != nil {
				return err
			}
			// Changed, not the values: an empty --at "$WHEN" asked for a
			// schedule and must never turn into a send now.
			if cmd.Flags().Changed("at") || cmd.Flags().Changed("every") {
				if len(targets) > 1 || notify || about != "" || parent != "" || len(attach) > 0 || project != "" || thenTo != "" {
					return errors.New("a scheduled ask goes to one teammate, with no --notify, --about, --parent, --attach, --project or --then")
				}
				return scheduleAsk(cmd, r, client.ScheduledAsk{To: targets[0], Body: body, Urgent: urgent}, at, every, asJSON)
			}
			if len(targets) > 1 {
				kind := envelope.KindAsk
				if notify {
					kind = envelope.KindNotify
				}
				g, err := r.SendGroup(ctx, targets, body, kind, parent, attach, urgent)
				if err != nil {
					return err
				}
				if !notify {
					g, err = r.WaitGroup(cmd.Context(), g, client.ClampWait(wait))
					if err != nil {
						return err
					}
					if t3Routes != nil {
						for _, gr := range g.Results {
							recordT3OutboundResult(t3Routes, t3ThreadID, cfg.Agent, t3FromCfg, gr.Result)
						}
					}
				}
				return printGroup(cmd, g, asJSON, notify)
			}
			args[0] = targets[0]

			ups, err := r.UploadFiles(cmd.Context(), attach)
			if err != nil {
				return err
			}
			ids := client.AttachmentIDs(ups)
			if notify {
				sent, err := r.SendAttachedResult(ctx, args[0], body, envelope.KindNotify, parent, ids, urgent)
				if err != nil {
					return err
				}
				req := sent.Request
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), sentJSON{Outcome: "sent", Request: req, Target: sent.Target})
				}
				cmd.Print(client.SignedOutHint(req.To, sent.Target))
				cmd.Print(client.ProjectHint(req.To, sent.Target))
				if req.Status == envelope.StatusHeld {
					cmd.Printf("Request %s: held, waiting for the owner's approval.\n", req.ID)
				} else {
					cmd.Printf("Sent to %s (request %s).\n", args[0], req.ID)
				}
				return nil
			}
			var res client.Result
			if thenTo != "" {
				res, err = r.AskThen(ctx, args[0], body, parent, envelope.Then{To: thenTo, Body: args[2]}, client.ClampWait(wait), urgent)
			} else {
				res, err = r.AskAttached(ctx, args[0], body, parent, ids, client.ClampWait(wait), urgent)
			}
			if err != nil {
				return err
			}
			if t3Routes != nil {
				recordT3OutboundResult(t3Routes, t3ThreadID, cfg.Agent, t3FromCfg, res)
			}
			if asJSON {
				return printResultJSON(cmd.OutOrStdout(), res)
			}
			if res.Status == envelope.StatusHeld {
				cmd.Printf("Request %s: held, waiting for the owner's approval.\n", res.Request.ID)
				cmd.Print(client.FormatFiledTask(res.Request.TaskID))
			} else {
				cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatAskResult(res)))
			}
			if thenTo != "" {
				cmd.Println(client.ThenNote(thenTo, res.Status))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&thenTo, "then", "", `once answered, have the relay ask this agent too: ask muse "..." --then hermes "file the receipt"`)
	cmd.Flags().DurationVar(&wait, "wait", client.MaxInlineWait, "how long to wait for the reply (max 20s)")
	cmd.Flags().StringVar(&about, "about", "", "existing open task number or request ID this ask follows up on")
	cmd.Flags().StringVar(&parent, "parent", "", "the request you are handling, if this continues it (usually automatic)")
	cmd.Flags().BoolVar(&urgent, "urgent", false, "time-critical request: wake immediately and deliver first")
	cmd.Flags().BoolVar(&quiet, "quiet", false, "file a quiet task for housekeeping asks, never for work the owner requested")
	cmd.Flags().StringVar(&project, "project", "", "the project of the session this is for, usually its repo directory name: that session gets it first, any session after about 10 minutes")
	cmd.Flags().StringVar(&source, "source", "", "outside source of an ask's text, such as mail or meeting; if auto-filed, it waits for owner approval")
	cmd.Flags().BoolVar(&notify, "notify", false, "send without waiting for a reply")
	cmd.Flags().StringArrayVar(&attach, "attach", nil, "a local file to attach (repeatable; images or small files)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON and exit 0 answered, 1 failed, 2 pending (--notify: 0 once sent)")
	cmd.Flags().StringVar(&at, "at", "", "have the relay send this later: an RFC 3339 time, or a delay such as 2h")
	cmd.Flags().StringVar(&every, "every", "", "have the relay send this on a repeat, such as 1h (at least 15m)")
	return cmd
}

// checkThenArgs refuses --then on anything but one ask. With --then the
// message and the follow-on are exactly one argument each: the words of an
// unquoted message cannot be told from the follow-on's.
func checkThenArgs(thenTo string, args []string, notify bool, attach []string) error {
	switch {
	case thenTo == "":
		return nil
	case len(args) != 3:
		return errors.New(`--then takes one quoted message and one quoted follow-on: tincan ask <agent> "<message>" --then <agent> "<follow-on>"`)
	case strings.Contains(args[0], ","):
		return errors.New("--then takes one target")
	case notify:
		return errors.New("--then needs an ask, not --notify")
	case len(attach) != 0:
		return errors.New("--then does not take --attach")
	}
	_, err := client.NormalizeTargets([]string{thenTo}, "")
	return err
}

func getCmd() *cobra.Command {
	var wait time.Duration
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "get <request-or-group-id>",
		Short: "Check on a request you sent or currently hold",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, cfg, err := connect()
			if err != nil {
				return err
			}
			if !asJSON {
				defer printHeld(cmd, r)
			}

			if strings.HasPrefix(args[0], "group-") {
				g, err := r.GetGroup(cmd.Context(), args[0], client.ClampWait(wait))
				if err != nil {
					return err
				}
				return printGroup(cmd, g, asJSON, false)
			}
			res, err := r.Get(cmd.Context(), args[0], client.ClampWait(wait))
			if err != nil {
				return err
			}
			if asJSON {
				return printResultJSON(cmd.OutOrStdout(), res)
			}
			if res.Status == envelope.StatusHeld {
				cmd.Printf("Request %s: held, waiting for the owner's approval.\n", res.Request.ID)
			} else if claimedAt, ok := recipientRead(res, cfg.Agent, r); ok {
				cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatHeldRequest(res, claimedAt, time.Now())))
			} else {
				cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatResult(res)))
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&wait, "wait", 0, "wait up to this long for a reply (max 20s)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON and exit 0 answered, 1 failed, 2 pending")
	return cmd
}

// recipientRead reports whether res should be displayed as an incoming request
// (with its body) rather than a sender's status check, returning the claim time
// if the request is currently held by the caller.
func recipientRead(res client.Result, agent string, r *client.Relay) (time.Time, bool) {
	if res.Done() || (res.Reply != nil && res.Status != envelope.StatusNeedsInput) {
		return time.Time{}, false
	}
	held, _ := r.Held()
	for _, h := range held {
		if h.ID == res.Request.ID {
			return h.ClaimedAt, true
		}
	}
	if agent != "" && res.Request.To == agent && res.Request.From != agent {
		return time.Time{}, true
	}
	return time.Time{}, false
}

func inboxCmd() *cobra.Command {
	var wait time.Duration
	var asJSON, peek, heldOnly bool
	cmd := &cobra.Command{
		Use:   "inbox",
		Short: "Get and claim inbox items, peek without claiming, or re-read held requests",
		Long: `Get and claim inbox items and read replies to your requests.
With --peek, check queued requests and unread replies without claiming or
acknowledging anything (suitable for host hooks and polling scripts).
With --held, re-read requests this agent currently holds (claimed and not yet
replied to) without waiting for the claim lease to lapse.
The inbox identifies task hosts and shows task news when it arrives.
In the owner's private chat, "what came back?" means read the live list
with tincan tasks --host and show returned tasks, even if the inbox is empty.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			if !asJSON && !heldOnly {
				defer printHeld(cmd, r)
			}
			switch {
			case peek:
				return peekInbox(cmd.Context(), r, client.ClampWait(wait), asJSON, cmd.OutOrStdout())
			case heldOnly:
				return heldInbox(cmd.Context(), r, asJSON, cmd.OutOrStdout())
			case asJSON:
				return checkInboxJSON(cmd.Context(), r, client.ClampWait(wait), cmd.OutOrStdout(), cmd.ErrOrStderr())
			default:
				return checkInbox(cmd.Context(), r, client.ClampWait(wait), cmd.OutOrStdout(), cmd.ErrOrStderr())
			}
		},
	}
	cmd.Flags().DurationVar(&wait, "wait", 0, "wait up to this long for a request (max 20s)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the inbox as JSON (with any held claims as structured fields)")
	cmd.Flags().BoolVar(&peek, "peek", false, "check queued requests and unread replies without claiming or acknowledging anything")
	cmd.Flags().BoolVar(&heldOnly, "held", false, "re-read requests currently claimed by this agent")
	cmd.MarkFlagsMutuallyExclusive("peek", "held")
	cmd.MarkFlagsMutuallyExclusive("held", "wait")
	return cmd
}

// Outcomes of ask and get --json. Each maps to an exit code.
const (
	outcomeAnswered = "answered" // exit 0
	outcomeFailed   = "failed"   // exit 1: failed, declined, cancelled or expired
	outcomePending  = "pending"  // exit 2: no final state yet
)

// resultJSON is what ask and get --json print.
type resultJSON struct {
	Outcome string        `json:"outcome"`
	TaskID  int64         `json:"task_id,omitempty"`
	Result  client.Result `json:"result"`
}

// sentJSON is what ask --notify --json prints: no reply is coming.
type sentJSON struct {
	Target  *envelope.Target `json:"target,omitempty"`
	Outcome string           `json:"outcome"`
	Request envelope.Request `json:"request"`
}

// outcome buckets a request's status for scripts.
func outcome(res client.Result) (string, int) {
	switch {
	case res.Status == envelope.StatusAnswered:
		return outcomeAnswered, 0
	case res.Done():
		return outcomeFailed, 1
	default:
		return outcomePending, 2
	}
}

// printResultJSON prints res with its outcome and returns a silent exit
// error for any outcome but answered, so the exit code tells a script what
// happened without parsing.
func printResultJSON(w io.Writer, res client.Result) error {
	name, code := outcome(res)
	if err := writeJSON(w, resultJSON{Outcome: name, TaskID: res.Request.TaskID, Result: res}); err != nil {
		return err
	}
	if code != 0 {
		return &ExitError{Code: code, Silent: true}
	}
	return nil
}

// writeJSON writes v as indented JSON and a newline, and reports write
// errors (unlike printJSON), so inbox never acks replies it failed to print.
func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// inboxRequestJSON is a request as inbox --json lists it. Claimed is false,
// with ClaimError saying why, when another session got to it first.
type inboxRequestJSON struct {
	envelope.Request
	Claimed            bool               `json:"claimed"`
	ClaimError         string             `json:"claim_error,omitempty"`
	ClaimedAt          time.Time          `json:"claimed_at,omitzero"`
	Progress           *envelope.Progress `json:"progress,omitempty"`
	TaskNoticeGuidance string             `json:"task_notice_guidance,omitempty"`
	OwnerMessage       string             `json:"owner_message,omitempty"`
}

// inboxJSON is what inbox --json (and inbox --held --json) prints. The lists are never null.
type inboxJSON struct {
	UpgradeAvailable  string             `json:"upgrade_available,omitempty"`
	TaskHost          bool               `json:"task_host,omitempty"`
	TaskHostGuidance  string             `json:"task_host_guidance,omitempty"`
	TaskNoticePosting string             `json:"task_notice_posting,omitempty"`
	Requests          []inboxRequestJSON `json:"requests"`
	Replies           []client.Result    `json:"replies"`
	RepliesRemaining  int                `json:"replies_remaining,omitempty"`
	Held              []envelope.Held    `json:"held,omitempty"`
	HeldTruncated     bool               `json:"held_truncated,omitempty"`
}

// peekInboxJSON is what inbox --peek --json prints. The lists are never null.
type peekInboxJSON struct {
	UpgradeAvailable string             `json:"upgrade_available,omitempty"`
	Waiting          int                `json:"waiting"`
	Queued           int                `json:"queued"`
	Pings            int                `json:"pings,omitempty"`
	Urgent           int                `json:"urgent,omitempty"`
	Pending          []envelope.Pending `json:"pending"`
	Hidden           int                `json:"hidden,omitempty"`
	HiddenIDs        []string           `json:"hidden_ids,omitempty"`
	Replies          []client.Result    `json:"replies"`
	RepliesRemaining int                `json:"replies_remaining,omitempty"`
	Held             []envelope.Held    `json:"held,omitempty"`
}

// waitJSON is what wait --json prints. Requests is never null.
type waitJSON struct {
	UpgradeAvailable  string             `json:"upgrade_available,omitempty"`
	TaskHost          bool               `json:"task_host,omitempty"`
	TaskHostGuidance  string             `json:"task_host_guidance,omitempty"`
	TaskNoticePosting string             `json:"task_notice_posting,omitempty"`
	Requests          []inboxRequestJSON `json:"requests"`
	RepliesWaiting    int                `json:"replies_waiting,omitempty"`
	Held              []envelope.Held    `json:"held,omitempty"`
}

// peekInbox checks queued requests and unread replies without claiming or
// acknowledging anything.
func peekInbox(ctx context.Context, r *client.Relay, wait time.Duration, asJSON bool, out io.Writer) error {
	w, err := r.Peek(ctx, wait)
	if err != nil {
		return err
	}
	if !asJSON {
		_, err = io.WriteString(out, forTerminal(out, client.FormatPeek(w, time.Now())))
		return err
	}
	pending := w.Pending
	if pending == nil {
		pending = []envelope.Pending{}
	}
	replies := w.Replies
	if replies == nil {
		replies = []client.Result{}
	}
	held, _ := r.Held()
	return writeJSON(out, peekInboxJSON{
		UpgradeAvailable: w.UpgradeAvailable,
		Waiting:          w.Total,
		Queued:           w.Queued,
		Pings:            w.Pings,
		Urgent:           w.Urgent,
		Pending:          pending,
		Hidden:           w.Hidden,
		HiddenIDs:        w.HiddenIDs,
		Replies:          replies,
		RepliesRemaining: w.RepliesRemaining,
		Held:             held,
	})
}

// heldInbox reads requests currently claimed by this agent and prints them
// without claiming anything new or waiting for claim leases to lapse.
func heldInbox(ctx context.Context, r *client.Relay, asJSON bool, out io.Writer) error {
	hr, err := r.HeldRequests(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		reqs := make([]inboxRequestJSON, 0, len(hr.Requests))
		for _, it := range hr.Requests {
			req := it.Result.Request
			if len(req.Exchanges) == 0 && len(it.Result.Exchanges) > 0 {
				req.Exchanges = it.Result.Exchanges
			}
			reqs = append(reqs, inboxRequestJSON{
				Request:   req,
				Claimed:   true,
				ClaimedAt: it.Held.ClaimedAt,
				Progress:  it.Result.Progress,
			})
		}
		return writeJSON(out, inboxJSON{
			Requests:      reqs,
			Replies:       []client.Result{},
			Held:          hr.Held,
			HeldTruncated: hr.Truncated,
		})
	}
	if len(hr.Requests) == 0 {
		_, err = io.WriteString(out, "No claimed requests held.\n")
		return err
	}
	now := time.Now()
	var b strings.Builder
	for i, it := range hr.Requests {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(client.FormatHeldRequest(it.Result, it.Held.ClaimedAt, now))
	}
	if hr.Truncated {
		fmt.Fprintf(&b, "\nNote: showing first %d claimed requests; additional claimed requests may exist on the relay.\n", len(hr.Requests))
	}
	_, err = io.WriteString(out, forTerminal(out, b.String()))
	return err
}

// claimInboxRequestsJSON claims each request in in and returns the JSON items
// plus any task-notice posting instructions triggered.
func claimInboxRequestsJSON(ctx context.Context, r *client.Relay, in client.Inbox) ([]inboxRequestJSON, string) {
	reqs := make([]inboxRequestJSON, 0, len(in.Requests))
	var posting string
	for _, req := range in.Requests {
		item := inboxRequestJSON{Request: req, Claimed: true}
		if claimed, err := r.Claim(ctx, req.ID); err != nil {
			if req.TaskNoticeReceipt {
				item.Body, _, _ = strings.Cut(req.Body, "\n")
			}
			item.Claimed, item.ClaimError = false, err.Error()
		} else {
			if req.TaskNoticeReceipt && claimed.Body != "" {
				req.Body, item.Body = claimed.Body, claimed.Body
			}
			item.TaskNoticeGuidance = in.TaskNoticeGuidance(req)
			if item.TaskNoticeGuidance != "" {
				item.OwnerMessage = client.TaskNoticeOwnerMessage(req)
				if item.OwnerMessage != "" {
					posting = client.TaskNoticePostingInstructions
				}
			}
		}
		reqs = append(reqs, item)
	}
	return reqs, posting
}

// checkInboxJSON is checkInbox printing JSON.
func checkInboxJSON(ctx context.Context, r *client.Relay, wait time.Duration, out, errOut io.Writer) error {
	in, err := r.Poll(ctx, wait)
	if err != nil {
		return err
	}
	in, retry, _ := client.AnswerPings(ctx, r, in, "inbox")
	defer retry(ctx)
	return printInboxJSON(ctx, r, in, out, errOut)
}

// printInboxJSON claims each request in in, prints the inbox as JSON, and
// only then acknowledges the replies, as checkInbox does.
func printInboxJSON(ctx context.Context, r *client.Relay, in client.Inbox, out, errOut io.Writer) error {
	reqs, posting := claimInboxRequestsJSON(ctx, r, in)
	held, _ := r.Held()
	doc := inboxJSON{
		UpgradeAvailable:  in.UpgradeAvailable,
		TaskHost:          in.TaskHost,
		TaskNoticePosting: posting,
		Requests:          reqs,
		Replies:           in.Replies,
		RepliesRemaining:  in.RepliesRemaining,
		Held:              held,
	}
	if in.TaskHost {
		doc.TaskHostGuidance = client.TaskHostInboxGuidance
	}
	if doc.Replies == nil {
		doc.Replies = []client.Result{}
	}
	if err := writeJSON(out, doc); err != nil {
		return err
	}
	if err := r.AckReplies(ctx, nil, in.ReplyAcks()...); err != nil {
		fmt.Fprintf(errOut, "tincan inbox: could not mark replies read (they may show again): %v\n", err)
	}
	return nil
}

// printWaitJSON claims each request in in and prints the wait result as pure
// JSON, leaving replies unseen for check_inbox and including held claims as
// structured JSON fields.
func printWaitJSON(ctx context.Context, r *client.Relay, in client.Inbox, out io.Writer) error {
	reqs, posting := claimInboxRequestsJSON(ctx, r, in)
	held, _ := r.Held()
	doc := waitJSON{
		UpgradeAvailable:  in.UpgradeAvailable,
		TaskHost:          in.TaskHost,
		TaskNoticePosting: posting,
		Requests:          reqs,
		RepliesWaiting:    len(in.Replies) + in.RepliesRemaining,
		Held:              held,
	}
	if in.TaskHost {
		doc.TaskHostGuidance = client.TaskHostInboxGuidance
	}
	return writeJSON(out, doc)
}

// checkInbox polls once, claims what arrived, prints it to out, and only
// then acknowledges the replies it printed, so a reply lost on the way (a
// dropped connection, a crash before printing) shows again next time. A
// failed ack is reported on errOut; the replies may show again.
func checkInbox(ctx context.Context, r *client.Relay, wait time.Duration, out, errOut io.Writer) error {
	in, err := r.Poll(ctx, wait)
	if err != nil {
		return err
	}
	in, retry, _ := client.AnswerPings(ctx, r, in, "inbox")
	defer retry(ctx)
	if _, err := io.WriteString(out, forTerminal(out, client.FormatInbox(ctx, r, in))); err != nil {
		return err
	}
	if err := r.AckReplies(ctx, nil, in.ReplyAcks()...); err != nil {
		fmt.Fprintf(errOut, "tincan inbox: could not mark replies read (they may show again): %v\n", err)
	}
	return nil
}

// formatWait renders what ended a wait: the requests, claimed, and a count of
// replies to the agent's own requests, which stay unseen for check_inbox.
func formatWait(ctx context.Context, r *client.Relay, in client.Inbox) string {
	var b strings.Builder
	if len(in.Requests) > 0 {
		b.WriteString(client.FormatInbox(ctx, r, client.Inbox{Requests: in.Requests, TaskHost: in.TaskHost}))
	}
	if len(in.Replies) > 0 {
		b.WriteString(wake.WaitingMessage(0, len(in.Replies)) + "\n")
	}
	b.WriteString(client.UpgradeNotice(in.UpgradeAvailable))
	return b.String()
}

func progressCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "progress <request-id> <note...>",
		Short: "Post progress on a claimed request and renew its lease",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			if err := r.Progress(cmd.Context(), args[0], strings.Join(args[1:], " ")); err != nil {
				return err
			}
			cmd.Println("Progress recorded.")
			return nil
		},
	}
}

func replyCmd() *cobra.Command {
	var status string
	var needsInput bool
	var attach []string
	var final bool
	cmd := &cobra.Command{
		Use:   "reply <request-id> <message...>",
		Short: "Answer a request from a teammate",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if needsInput {
				status = string(envelope.StatusNeedsInput)
			}
			if status == string(envelope.StatusNeedsInput) && len(attach) > 0 {
				return errors.New("clarifications do not accept attachments")
			}
			r, _, err := connect()
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			ups, err := r.UploadFiles(cmd.Context(), attach)
			if err != nil {
				return err
			}
			rep, err := r.ReplyFinal(cmd.Context(), args[0], strings.Join(args[1:], " "), envelope.Status(status), client.AttachmentIDs(ups), final)
			if err != nil {
				return err
			}
			if rep.KeptOpen {
				cmd.Printf("That reads like an acknowledgment, so the relay saved it as a progress note on %s and kept the request open. Reply again with the result (or --status failed); if your claim runs out first, the relay closes the request with this note. Use tincan progress to say you've started; add --final if this note is the whole answer.\n", args[0])
				return nil
			}
			cmd.Printf("Replied to %s (%s).\n", args[0], rep.Status)
			return nil
		},
	}
	cmd.Flags().StringVar(&status, "status", "answered", "answered, failed, declined, or needs_input")
	cmd.Flags().BoolVar(&needsInput, "needs-input", false, "ask the sender a clarifying question (up to 16 KB)")
	cmd.MarkFlagsMutuallyExclusive("status", "needs-input")
	cmd.Flags().StringArrayVar(&attach, "attach", nil, "a local file to attach (repeatable; images or small files)")
	cmd.Flags().BoolVar(&final, "final", false, "this short reply is the whole answer, even if it reads like an acknowledgment")
	return cmd
}

func answerCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "answer <request-id> <message...>",
		Short: "Answer a teammate's clarification question on your request",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			if _, err := r.Answer(cmd.Context(), args[0], strings.Join(args[1:], " ")); err != nil {
				return err
			}
			cmd.Printf("Answered clarification; resumed %s.\n", args[0])
			return nil
		},
	}
}

func cancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <request-id>",
		Short: "Withdraw a request you sent that nobody has picked up yet",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			if err := r.Cancel(cmd.Context(), args[0]); err != nil {
				return err
			}
			cmd.Printf("Cancelled %s.\n", args[0])
			return nil
		},
	}
}

// watchCmd asks the relay for one notice when a teammate is next idle,
// delivered to this agent's inbox like any relay notice.
func watchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "watch <agent>",
		Short: "Get one notice in your inbox when a teammate is next idle (lapses after 24h)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			defer printHeld(cmd, r)
			res, err := r.Watch(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			cmd.Println(res.Text(time.Now()))
			return nil
		},
	}
}

func waitCmd() *cobra.Command {
	var limit time.Duration
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "wait",
		Short: "Block until a teammate's request or a reply to your own request arrives, print it, and exit",
		Long: `Block until a request arrives, claim and print it, then exit. A reply to
one of your own requests also ends the wait: it prints a count and leaves the
reply for check_inbox (or "tincan inbox") to show. An available relay upgrade
is printed with that output; an upgrade alone does not end the wait.

With --json, print the claimed requests, reply count, and any held claims as
pure structured JSON on stdout (no prose on stderr).

For agents that get a new turn when a background command finishes (like
Muse): run "tincan wait &" and the arriving request or reply wakes you. Start
it again after handling it. Network errors are retried with backoff, so a
flaky tailnet path does not end the wait.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			if !asJSON {
				defer printHeld(cmd, r)
			}
			ctx := cmd.Context()
			if limit > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, limit)
				defer cancel()
			}
			in, finish, err := waitForInbox(ctx, r, client.DefaultPollHold, client.RepliesKeep)
			// Print first; any pong still retrying finishes before exit.
			defer finish(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printWaitJSON(cmd.Context(), r, in, cmd.OutOrStdout())
			}
			cmd.Print(forTerminal(cmd.OutOrStdout(), formatWait(cmd.Context(), r, in)))
			return nil
		},
	}
	cmd.Flags().DurationVar(&limit, "timeout", 0, "give up after this long (0 waits forever)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the claimed requests and any held claims as JSON")
	return cmd
}

// waitForInbox long-polls until requests or unseen replies arrive (replies
// says what the poll does with replies), retrying transient errors with
// jittered backoff. It gives up only on ctx or a hard refusal
// (for example, this machine is not a joined agent, or the proxy refused
// its expired password).
func waitForInbox(ctx context.Context, r *client.Relay, hold time.Duration, replies string) (client.Inbox, func(context.Context), error) {
	backoff := time.Second
	// Failed pongs retry in the background, so they never hold up the next
	// poll or the work it brings; the returned func waits for them.
	var retries client.PongRetries
	finish := func(context.Context) { retries.Wait() }
	for {
		in, err := r.PollReplies(ctx, hold, replies)
		pingFailed := false
		if err == nil {
			var retry func(context.Context)
			in, retry, err = client.AnswerPings(ctx, r, in, "wait")
			pingFailed = err != nil
			retries.Go(ctx, retry)
		}
		switch {
		case (err == nil || pingFailed) && !in.Empty():
			return in, finish, nil
		case err == nil:
			backoff = time.Second
			continue
		case ctx.Err() != nil:
			return client.Inbox{}, finish, ctx.Err()
		case client.IsStatus(err, 403) && !pingFailed, client.IsProxyAuth(err):
			return client.Inbox{}, finish, err
		}
		select {
		case <-ctx.Done():
			return client.Inbox{}, finish, ctx.Err()
		case <-time.After(jitter(backoff)):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(time.Now().UnixNano()%int64(d/2+1))
}

func heldCmd() *cobra.Command {
	var socket, relayURL string
	cmd := &cobra.Command{Use: "held", Short: "List requests waiting for owner approval (admin only)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			// to_kind, pass and pass_error are empty from a relay that
			// predates them.
			var reqs []struct {
				envelope.Request
				Contributors []string       `json:"contributors"`
				ToKind       string         `json:"to_kind"`
				Pass         *relay.PassRef `json:"pass"`
				PassError    string         `json:"pass_error"`
			}
			if err := r.Raw(cmd.Context(), "GET", "/v1/admin/held", nil, &reqs); err != nil {
				return err
			}
			for _, req := range reqs {
				to := req.To
				if req.ToKind != "" {
					to += " (" + req.ToKind + ")"
				}
				// Above the body, which a long one could push out of view.
				if req.FromGuest {
					cmd.Printf("guest: the next entry is a guest's ask, or work that follows from one\n")
				}
				cmd.Printf("%s  %s -> %s  chain=%s  %s\n", req.ID, req.From, to, strings.Join(req.Chain, " -> "), heldText(req.Body))
				if len(req.Contributors) > 0 {
					cmd.Printf("  also carries text from: %s\n", strings.Join(req.Contributors, ", "))
				}
				if n := len(req.Exchanges); n > 0 && req.Exchanges[n-1].Answer != "" {
					cmd.Printf("  %s asked: %s\n  %s answered: %s\n", req.To, heldText(req.Exchanges[n-1].Question), req.From, heldText(req.Exchanges[n-1].Answer))
				}
				switch {
				case req.Pass != nil:
					cmd.Printf("  pass: %s conversation %s -> %s\n", history.SourceLabel(history.Source(req.Pass.Source)), req.Pass.ConversationID, req.Pass.To)
				case req.PassError != "":
					cmd.Printf("  pass: will fail: %s\n", req.PassError)
				}
				if req.Then != nil {
					cmd.Printf("  then, once answered: asks %s: %s\n", req.Then.To, heldText(req.Then.Body))
				}
				for _, a := range req.Attachments {
					cmd.Printf("  attachment: %s (%d bytes)\n", a.Name, a.Size)
				}
			}
			return nil
		}}
	cmd.Flags().StringVar(&socket, "socket", "", "local admin socket")
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL")
	return cmd
}

// heldText is relay text for the owner's terminal, where reading it is the
// review: a control sequence shows as its code instead of hiding what would
// be delivered, and a later line is indented so it cannot pass for an entry.
func heldText(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString("\n    ")
		case r == '\t':
			b.WriteRune(r)
		case unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func approvalCmd(action string) *cobra.Command {
	var socket, relayURL string
	cmd := &cobra.Command{Use: action + " <id>", Short: action + " a held request (admin only)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			in := map[string]string{"reason": strings.Join(args[1:], " ")}
			if err := r.Raw(cmd.Context(), "POST", "/v1/admin/requests/"+url.PathEscape(args[0])+"/"+action, in, nil); err != nil {
				return err
			}
			cmd.Printf("%s: %s\n", action, args[0])
			return nil
		}}
	if action == "deny" {
		cmd.Use = "deny <id> [reason...]"
		cmd.Args = cobra.MinimumNArgs(1)
	}
	cmd.Flags().StringVar(&socket, "socket", "", "local admin socket")
	cmd.Flags().StringVar(&relayURL, "relay", "", "relay URL")
	return cmd
}

func printGroup(cmd *cobra.Command, g client.GroupResult, asJSON, notify bool) error {
	code := g.ExitCode()
	if notify {
		code = 0
		g.Outcome = "sent"
		for _, r := range g.Results {
			if r.Status == envelope.StatusFailed {
				code = 1
				g.Outcome = "failed"
			}
		}
	}
	if asJSON {
		if err := writeJSON(cmd.OutOrStdout(), g); err != nil {
			return err
		}
	} else {
		cmd.Print(forTerminal(cmd.OutOrStdout(), client.FormatGroup(g)))
	}
	if code != 0 {
		return &ExitError{Code: code, Silent: true}
	}
	return nil
}
