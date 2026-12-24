package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/history"
	"github.com/mvanhorn/agent-tincan/internal/mcpserver"
	"github.com/mvanhorn/agent-tincan/internal/selfexe"
)

// check is one line of the doctor's report.
type check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // ok, warn, or fail
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

type doctorReport struct {
	Version  string             `json:"version"`
	Binary   string             `json:"binary"`
	Checks   []check            `json:"checks"`
	Launches []mcpserver.Launch `json:"launches,omitempty"`
	Configs  []mcpConfigEntry   `json:"mcp_configs,omitempty"`
	Fix      []string           `json:"fix,omitempty"`
	OK       bool               `json:"ok"`
}

// doctorExecutable resolves the current binary path; tests override it to avoid
// spawning the test binary as `tincan mcp`.
var doctorExecutable = os.Executable

func doctorCmd() *cobra.Command {
	var asJSON bool
	var configs []string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Find out why this agent's tincan tools are missing, and how to fix it",
		Long: `Check everything between this agent and its teammates, and print a fix for
each problem found. Run it whenever the tincan MCP tools are missing, show 0
tools, or stop answering. It works without MCP, so an agent whose app lost
the tools can still run it from a shell.

It checks, in order: the saved join, the relay, a join request this
machine filed with tincan join --request and has not finished, whether this binary is the
relay's current release, on an admin device any webhook or email agent that
was woken and has not checked in and whether task hosts have a fallback, and whether the setup console at /admin/ answers,
this machine's Tailscale (its version against
the minimum, Tailscale SSH, and whether the machine is tagged, including whether it carries the relay's --admin-tag), a self-test of
tincan mcp in both stdio framings,
the MCP config entries that point at tincan, whether the app has
actually been starting tincan mcp (every tincan mcp records its launch),
whether a running tincan mcp is on a different build than this
binary, as after tincan upgrade until the app reloads it, and the Tincan
Chrome extension's native hosts: the Chrome profile each one serves, and
any host waiting because another holds its socket.

Exit status is 1 when a check fails.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			exe, err := doctorExecutable()
			if err == nil {
				exe, _ = filepath.EvalSymlinks(exe)
			}
			rep := runDoctor(cmd.Context(), exe, configs)
			if asJSON {
				if err := printJSON(cmd, rep); err != nil {
					return err
				}
			} else {
				printDoctor(cmd.OutOrStdout(), rep)
			}
			if !rep.OK {
				return errDoctorFailed
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	cmd.Flags().StringSliceVar(&configs, "config", nil, "extra MCP config file to inspect (repeatable)")
	return cmd
}

// errDoctorFailed makes tincan exit 1 without repeating the report.
var errDoctorFailed = errors.New("tincan doctor found problems (see above)")

func runDoctor(ctx context.Context, exe string, extraConfigs []string) doctorReport {
	rep := doctorReport{Version: Version, Binary: exe}
	// Apps and services run tincan, which is not this process when the Go
	// program was handed the command.
	public := exe
	if exe != "" {
		public = selfexe.PublicOf(exe)
	}
	add := func(c check) { rep.Checks = append(rep.Checks, c) }

	// 1. Join and relay.
	cfg, err := client.LoadConfig()
	joined, guest := false, false
	var r *client.Relay
	switch {
	case err != nil:
		add(check{"config", "fail", fmt.Sprintf("cannot read %s: %v", client.ConfigPath(), err), "Fix or delete the file, then run tincan rejoin --relay <relay URL>."})
	case cfg.Relay == "":
		if client.ConfigPath() == client.DefaultConfigPath() {
			if found := client.DiscoverAgentConfigs(); len(found) > 0 {
				parts := make([]string, len(found))
				for i, f := range found {
					parts[i] = fmt.Sprintf("%s (%s)", f.Agent, f.Path)
				}
				noun := "configs"
				if len(found) == 1 {
					noun = "config"
				}
				add(check{
					"config",
					"fail",
					fmt.Sprintf("no default client.json at %s, but found %d joined agent %s: %s", client.ConfigPath(), len(found), noun, strings.Join(parts, ", ")),
					fmt.Sprintf("Pick an agent with --agent <name> (for example: tincan doctor --agent %s), tincan --config %s doctor, or TINCAN_CONFIG=%s tincan doctor.", found[0].Agent, found[0].Path, found[0].Path),
				})
				break
			}
		}
		add(check{"config", "fail", "no relay configured at " + client.ConfigPath(), "Run tincan rejoin --relay <relay URL> (a machine that was never joined needs an invite: tincan join <code> --relay <relay URL>)."})
	default:
		add(check{"config", "ok", fmt.Sprintf("relay %s, agent %q (%s)", cfg.Relay, cfg.Agent, client.ConfigPath()), ""})
		r, err = client.NewRelayFor(cfg)
		if err != nil {
			add(check{"relay", "fail", err.Error(), "Check the relay URL and proxy in " + client.ConfigPath() + "."})
			break
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		// whoami also says whether this relay hands out its key, which
		// decides what a key missing from the saved config means below.
		var me struct {
			Name       string    `json:"name"`
			RelayKey   string    `json:"relay_key"`
			GuestUntil time.Time `json:"guest_until"`
		}
		err = r.Raw(cctx, "GET", "/v1/whoami", nil, &me)
		cancel()
		switch {
		case client.IsNotJoined(err):
			add(check{"relay", "fail", "the relay does not know this machine: " + err.Error(), "Run tincan rejoin. If it says the machine was never joined, ask the owner for an invite."})
		case err != nil:
			add(relayUnreachableCheck(cfg, r, err))
		default:
			joined, guest = true, !me.GuestUntil.IsZero()
			add(check{"relay", "ok", fmt.Sprintf("reachable at %s; this machine is agent %q", r.Base(), me.Name), ""})
			client.LearnRelayKey(ctx, r)
			if !guest {
				add(secretKeyCheck(ctx, r))
			}
			saved, _ := client.LoadConfig()
			switch {
			case saved.RelayKey != "":
				add(relayMovesCheck(ctx))
				if len(saved.RelayURLs) > 0 {
					add(addressCheck(ctx, r, saved.RelayURLs))
				}
			case !me.GuestUntil.IsZero():
				add(check{"guest", "ok", "this machine is a guest until " + me.GuestUntil.Local().Format(time.RFC1123) + "; if the relay's address changes, ask the owner for the new one", ""})
			case me.RelayKey == "":
				add(check{"relay moves", "warn", "the relay did not hand out its key (relay older than 0.5.0-rc12), so this agent cannot find the relay by itself if its address changes", "Upgrade the relay, then run tincan doctor again."})
			case os.Getenv("TINCAN_RELAY") != "":
				// The client never writes a relay it was given by the
				// environment back to the file, so the key is dropped.
				add(check{"relay moves", "warn", "the relay hands out its key, but TINCAN_RELAY overrides the saved config, so the key is not saved and this agent cannot find the relay by itself if its address changes",
					"Save the relay in " + client.ConfigPath() + " instead: run tincan rejoin --relay " + cfg.Relay + " with TINCAN_RELAY unset, and stop setting it."})
			default:
				add(check{"relay moves", "warn", "the relay hands out its key, but it could not be saved to " + client.ConfigPath(),
					"Check that the file is writable and names the relay at " + r.Base() + ", then run tincan doctor again."})
			}
		}
	}

	// 1b. A join request this machine filed and has not finished.
	if c, ok := joinRequestCheck(ctx); ok {
		add(c)
	}

	// 2. Version against the relay's release.
	if joined && exe != "" {
		add(versionCheck(ctx, r, exe))
	}
	if c, ok := engineCheck(ctx, exe); ok {
		add(c)
	}

	// 2b. Relay-woken agents that did not check in after a wake.
	if joined {
		add(unansweredCheck(ctx, r, time.Now()))
		add(webStatusCheck(ctx, r))
		add(webLimitCheck(ctx, r, time.Now()))
	}
	// An admin device can read the roster without joining as an agent.
	if !guest && (joined || client.IsNotJoined(err)) {
		if warn := taskFallbackCheck(ctx, r); warn != nil {
			add(*warn)
		}
		if gw := gatewayEventsCheck(ctx, r); gw != nil {
			add(*gw)
		}
		// The setup console an admin device opens at /admin/: it answers
		// the same admin routes, so a never-joined admin laptop with a
		// configured relay gets the check too.
		add(setupConsoleCheck(ctx, r))
	}

	// 2c. This host's Tailscale, which matters joined or not.
	var joinedRelay *client.Relay
	if joined {
		joinedRelay = r
	}
	// The configured relay rides along so the stopped and proxy checks
	// below see it. The tag read is best-effort and costs a round trip,
	// so it runs only when the last call got a definitive answer:
	// joined, or answered but unknown (IsNotJoined). After a timeout or
	// an unreachable relay, asking it again only adds a second wait to
	// the outage.
	tagLookup := joined || client.IsNotJoined(err)
	rep.Checks = append(rep.Checks, tailnetChecks(ctx, joinedRelay, r, guest, tagLookup)...)

	// 3. Self-test of tincan mcp in both framings.
	if exe != "" {
		for _, framed := range []bool{false, true} {
			add(probeCheck(ctx, public, framed, joined))
		}
	}

	// 4. MCP config entries that point at tincan.
	rep.Configs = findMCPConfigs(extraConfigs)
	add(configCheck(rep.Configs, public))

	// 5. Whether an app has been starting tincan mcp at all.
	launches := mcpserver.ReadLaunches(mcpserver.LaunchDir(client.ConfigPath()))
	rep.Launches = launches
	if len(rep.Launches) > 5 {
		rep.Launches = rep.Launches[:5]
	}
	add(launchCheck(rep.Launches, time.Now()))

	// 6. tincan mcp servers left on another build by an upgrade.
	add(buildCheck(launches, mcpserver.LaunchRunning))

	if home, err := os.UserHomeDir(); err == nil {
		if cfg, err := filepath.Abs(client.ConfigPath()); err == nil {
			if c, ok := listenerCheck(runtime.GOOS, home, cfg, os.Getenv("CODEX_HOME"), client.DefaultConfigPath(), launchctl{uid: os.Getuid()}.Loaded); ok {
				add(c)
			}
		}
	}

	// 7. The Tincan extension's native hosts, one per Chrome profile.
	add(nativeHostsCheck(history.ReadNativeHosts(history.NativeHostsDir())))
	if runtime.GOOS == "darwin" && exe != "" {
		if env, err := defaultLoginItemsEnv(public); err == nil {
			add(loginItemsCheck(env))
		}
	}

	rep.OK = true
	for _, c := range rep.Checks {
		if c.Status == "fail" {
			rep.OK = false
		}
	}
	if hostFixNeeded(rep.Checks, rep.Launches) {
		rep.Fix = hostFix(public)
	}
	return rep
}

// taskFallbackCheck warns on an admin device when a named host has no fallback.
func taskFallbackCheck(ctx context.Context, r *client.Relay) *check {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, err := r.TaskFallback(ctx)
	if err != nil || status == nil {
		return nil
	}
	if warning := status.Warning(); warning != "" {
		return &check{"task fallback", "warn", warning, client.TaskFallbackFix}
	}
	return nil
}

// gatewayEventsCheck reports active gateway MCP Events subscriptions on an admin
// device when the relay runs with --chatgpt-gateway. It never shows signing
// secrets or callback query strings.
func gatewayEventsCheck(ctx context.Context, r *client.Relay) *check {
	const name = "gateway mcp events"
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out struct {
		Subscriptions []struct {
			ID                  string    `json:"id"`
			Agent               string    `json:"agent"`
			EventName           string    `json:"event_name"`
			Callback            string    `json:"callback"`
			ExpiresAt           time.Time `json:"expires_at"`
			ConsecutiveFailures int       `json:"consecutive_failures"`
			HasGap              bool      `json:"has_gap"`
			LastError           string    `json:"last_error"`
		} `json:"subscriptions"`
	}
	if err := r.Raw(ctx, "GET", "/v1/admin/gateway/events", nil, &out); err != nil {
		return nil
	}
	if len(out.Subscriptions) == 0 {
		return &check{name, "ok", "gateway enabled; no active MCP Events subscriptions", ""}
	}
	var parts []string
	var failing []string
	for _, s := range out.Subscriptions {
		desc := fmt.Sprintf("%s %s -> %s (expires %s)", s.Agent, s.EventName, s.Callback, s.ExpiresAt.UTC().Format(time.RFC3339))
		if s.ConsecutiveFailures > 0 || s.HasGap {
			if s.LastError != "" {
				desc += fmt.Sprintf(" [failures=%d: %s]", s.ConsecutiveFailures, s.LastError)
			} else if s.HasGap {
				desc += " [gap pending]"
			}
			failing = append(failing, desc)
		}
		parts = append(parts, desc)
	}
	if len(failing) > 0 {
		return &check{name, "warn", fmt.Sprintf("%d active subscription(s) with delivery issues: %s", len(out.Subscriptions), strings.Join(parts, "; ")),
			"Check that each callback endpoint is reachable over public HTTPS and accepting Standard Webhooks POSTs."}
	}
	return &check{name, "ok", fmt.Sprintf("%d active subscription(s): %s", len(out.Subscriptions), strings.Join(parts, "; ")), ""}
}

// unansweredCheck lists the webhook and email agents whose last wake went
// unanswered, with each wake's result. The relay keeps nudging the same
// path; the owner still has to repair a dead receiver. Naming other agents'
// wake results is for the owner, so the check runs only on an admin device
// and is skipped elsewhere.
func unansweredCheck(ctx context.Context, r *client.Relay, now time.Time) check {
	const name = "unanswered wakes"
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := r.Raw(ctx, "GET", "/v1/admin/held", nil, &[]json.RawMessage{}); err != nil {
		if e, ok := errors.AsType[*client.APIError](err); ok && (e.Code == 403 || e.Code == 404) {
			return check{name, "ok", "skipped: listing unanswered wakes needs an admin device", ""}
		}
		return check{name, "warn", "could not tell whether this is an admin device: " + err.Error(), ""}
	}
	roster, err := r.Roster(ctx)
	if err != nil {
		return check{name, "warn", "could not read the roster: " + err.Error(), ""}
	}
	var stuck []string
	for _, a := range roster.Agents {
		if note := a.UnansweredNote(now); note != "" {
			stuck = append(stuck, a.Name+" "+note)
		}
	}
	if len(stuck) == 0 {
		return check{name, "ok", "no webhook or email agent is waiting on an unanswered wake", ""}
	}
	return check{name, "warn", strings.Join(stuck, "; "),
		"The relay keeps sending the same webhook or email until the agent checks in, the queue is empty, or the hourly cap is spent. The mark clears on the agent's next check-in. Also check each named agent's own platform: its webhook receiver, routine or email loop may have stopped."}
}

// setupConsoleCheck confirms the setup console at /admin/ answers for an
// admin device: the console reads its agent kinds from GET /v1/admin/kinds,
// and its Tailnet devices section from GET /v1/admin/peers. Both are
// admin-only, so a non-admin device skips the check, as does a relay that
// predates the console.
func setupConsoleCheck(ctx context.Context, r *client.Relay) check {
	const name = "setup console"
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var kinds struct {
		Kinds []string `json:"kinds"`
	}
	if err := r.Raw(ctx, "GET", "/v1/admin/kinds", nil, &kinds); err != nil {
		if e, ok := errors.AsType[*client.APIError](err); ok && e.Code == 403 {
			return check{name, "ok", "skipped: the setup console needs an admin device", ""}
		}
		if e, ok := errors.AsType[*client.APIError](err); ok && e.Code == 404 {
			return check{name, "ok", "skipped: the relay predates the setup console at /admin/", ""}
		}
		return check{name, "warn", "could not check the setup console: " + err.Error(), ""}
	}
	if len(kinds.Kinds) == 0 {
		return check{name, "warn", "the setup console answered with no agent kinds", "Upgrade the relay, then run tincan doctor again."}
	}
	var peers struct {
		Peers []json.RawMessage `json:"peers"`
	}
	if err := r.Raw(ctx, "GET", "/v1/admin/peers", nil, &peers); err != nil {
		return check{name, "warn", fmt.Sprintf("setup console at /admin/ serves %d agent kinds, but the tailnet devices section cannot load: %s", len(kinds.Kinds), err.Error()),
			"Check that the relay can read the tailnet peer list, then run tincan doctor again."}
	}
	return check{name, "ok", fmt.Sprintf("setup console at /admin/ serves %d agent kinds; tailnet devices section lists %d peers", len(kinds.Kinds), len(peers.Peers)), ""}
}

// relayUnreachableCheck explains a failed whoami: no key, an error that
// set off no search, no local netmap, or a netmap whose peers did not prove
// they are this relay.
func relayUnreachableCheck(cfg client.Config, r *client.Relay, reachErr error) check {
	fixTailnet := "Check that this machine is on the tailnet (tailscale status) and the relay is running."
	if cfg.RelayKey == "" {
		return check{"relay", "fail", "cannot reach the relay at " + cfg.Relay + ": " + reachErr.Error(),
			fixTailnet + " If the relay moved to a new address, run tincan rejoin --relay <new URL>; this config has no relay key, so tincan cannot find it by itself."}
	}
	listed, source, searched := r.LastFind()
	if !searched {
		// The error was not a dead address (or a search ran moments
		// ago), so there was no search to report on.
		return check{"relay", "fail", "cannot reach the relay at " + cfg.Relay + ": " + reachErr.Error(), fixTailnet}
	}
	if source == "" {
		return check{"relay", "fail", "cannot reach the relay at " + cfg.Relay + ", and this client cannot search the tailnet: " + reachErr.Error(),
			fixTailnet + " A proxy-only sandbox cannot search the tailnet: run tincan rejoin --relay <new URL>."}
	}
	return check{"relay", "fail", fmt.Sprintf("cannot reach the relay at %s, and none of %d tailnet peers listed via %s proved they are this relay: %s", cfg.Relay, listed, source, reachErr.Error()),
		fixTailnet + " If the relay moved, wait until this machine can see the new node, or run tincan rejoin --relay <new URL>."}
}

// addressCheck asks each address the relay advertises to prove it is this
// relay. Besides the report, it makes a sandbox that approves each new site
// ask for the relay's name and IP now, at setup, not after a move.
func addressCheck(ctx context.Context, r *client.Relay, urls []string) check {
	var ok, bad []string
	for _, u := range urls {
		if r.Proves(ctx, u) {
			ok = append(ok, u)
		} else {
			bad = append(bad, u)
		}
	}
	if len(bad) == 0 {
		return check{"relay addresses", "ok", "reachable at every address the relay advertises: " + strings.Join(ok, ", "), ""}
	}
	return check{"relay addresses", "warn", "not reachable from here: " + strings.Join(bad, ", "),
		"If this agent's app asks before each new site, allow these addresses always; otherwise it cannot follow the relay to them after a move."}
}

// distErrorFix is the fix for a relay that answered that it does not serve
// upgrades. Only whoever runs the relay can change that. Any other error,
// including a bare 404 from a relay too old to have the route, gets none.
func distErrorFix(err error) string {
	e, ok := errors.AsType[*client.APIError](err)
	if !ok || e.Code != 404 || !strings.Contains(e.Message, "does not serve upgrades") {
		return ""
	}
	return "Whoever runs the relay: run tincan relay install --self-upgrade with the relay's other flags, or add --dist <dir> and --release-url " + GitHubReleaseURL + " to the relay's start command (the flags you gave tincan relay install, or its service file) and restart it. Then tincan relay-upgrade --from-github <tag> from the relay host or an admin device can update it, and agents can run tincan upgrade. See Upgrading in docs/quickstart.md."
}

func versionCheck(ctx context.Context, r *client.Relay, exe string) check {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	m, err := r.Dist(cctx)
	if err != nil {
		return check{"version", "warn", fmt.Sprintf("tincan %s; the relay does not say which release is current (%v)", Version, err), distErrorFix(err)}
	}
	want := m.SHA256Of(releaseAsset(runtime.GOOS, runtime.GOARCH))
	have, err := fileSHA256(exe)
	if want == "" || err != nil {
		return check{"version", "warn", fmt.Sprintf("tincan %s; relay release %s has no build to compare for this platform", Version, m.Version), ""}
	}
	if have != want && client.Ahead(Version, m.Version) {
		return check{"version", "warn", fmt.Sprintf("tincan %s is newer than the relay's release %s", strings.TrimPrefix(Version, "v"), strings.TrimPrefix(m.Version, "v")), relayBehindAdvice(Version)}
	}
	if have != want {
		return check{"version", "fail", fmt.Sprintf("tincan %s at %s is not the relay's release %s", Version, exe, m.Version), "Run tincan upgrade, then restart the app that runs tincan mcp so it starts the new build."}
	}
	return check{"version", "ok", fmt.Sprintf("tincan %s matches the relay's release", Version), ""}
}

// probeCheck starts exe mcp the way an app would and asks it for its tools.
func probeCheck(ctx context.Context, exe string, framed, joined bool) check {
	name := "mcp self-test (newline)"
	if framed {
		name = "mcp self-test (content-length)"
	}
	tools, err := probeMCP(ctx, exe, framed)
	switch {
	case err != nil && !joined:
		return check{name, "fail", "tincan mcp did not start: " + err.Error(), "Fix the config and relay checks above first; tincan mcp needs a joined agent."}
	case err != nil:
		return check{name, "fail", "tincan mcp did not answer: " + err.Error(), "Run tincan upgrade. If this still fails, report it with the output of tincan doctor --json."}
	}
	var missing []string
	for _, t := range mcpserver.ToolNames {
		if !slices.Contains(tools, t) {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return check{name, "fail", fmt.Sprintf("tincan mcp listed %d tools, missing %s", len(tools), strings.Join(missing, ", ")), "Run tincan upgrade."}
	}
	return check{name, "ok", fmt.Sprintf("%s mcp lists all %d tools", exe, len(mcpserver.ToolNames)), ""}
}

// probeMCP runs initialize and tools/list against exe mcp and returns the
// tool names. The probe is not recorded as an app launch.
func probeMCP(ctx context.Context, exe string, framed bool) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, exe, "mcp")
	env := os.Environ()
	if override := client.ConfigOverride(); override != "" {
		env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "TINCAN_CONFIG=") })
		env = append(env, "TINCAN_CONFIG="+override)
	}
	c.Env = append(env, mcpserver.ProbeEnv+"=1")
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	c.Stderr = &stderr
	if err := c.Start(); err != nil {
		return nil, err
	}
	var waitOnce sync.Once
	finish := func() {
		waitOnce.Do(func() {
			_ = in.Close()
			_ = c.Wait()
		})
	}
	defer finish()
	send := func(msg string) error {
		if framed {
			_, err := fmt.Fprintf(in, "Content-Length: %d\r\n\r\n%s", len(msg), msg)
			return err
		}
		_, err := io.WriteString(in, msg+"\n")
		return err
	}
	msgs := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"tincan-doctor","version":"` + Version + `"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}
	for _, m := range msgs {
		if err := send(m); err != nil {
			cancel()
			finish()
			return nil, withStderr(err, stderr.String())
		}
	}
	br := bufio.NewReader(out)
	for {
		raw, err := readMessage(br, framed)
		if err != nil {
			if ctx.Err() != nil {
				err = errors.New("no reply within 20s")
			}
			cancel()
			finish()
			return nil, withStderr(err, stderr.String())
		}
		var resp struct {
			ID     json.RawMessage `json:"id"`
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &resp) != nil || string(resp.ID) != "2" {
			continue
		}
		if resp.Error != nil {
			return nil, errors.New(resp.Error.Message)
		}
		names := make([]string, len(resp.Result.Tools))
		for i, t := range resp.Result.Tools {
			names[i] = t.Name
		}
		return names, nil
	}
}

func withStderr(err error, stderr string) error {
	if s := strings.TrimSpace(stderr); s != "" {
		return fmt.Errorf("%w (stderr: %s)", err, s)
	}
	return err
}

// readMessage reads one reply in the framing the probe used.
func readMessage(br *bufio.Reader, framed bool) ([]byte, error) {
	if !framed {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		return line, nil
	}
	length := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if length >= 0 {
				break
			}
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			if length, err = strconv.Atoi(strings.TrimSpace(v)); err != nil {
				return nil, fmt.Errorf("bad Content-Length %q", v)
			}
		}
	}
	body := make([]byte, length)
	_, err := io.ReadFull(br, body)
	return body, err
}

// launchCheck reads the launch records every tincan mcp writes. They are
// the one view of what the app does: a host can show a server as connected
// with 0 tools without ever running it.
func launchCheck(ls []mcpserver.Launch, now time.Time) check {
	const name = "app launches"
	if len(ls) == 0 {
		return check{name, "warn", "no record of any app starting tincan mcp on this machine (every tincan mcp from this release on records its start). If your agent's tincan tools are missing, its app is not running tincan at all.", "Follow the steps under \"To fix the app's tincan connection\" below."}
	}
	l := ls[0]
	who := l.Client
	if who == "" {
		who = l.Parent
	}
	if who == "" {
		who = "an app"
	}
	when := fmt.Sprintf("%s ago", now.Sub(l.Started).Round(time.Second))
	switch {
	case l.Error != "" && l.Initialized.IsZero():
		return check{name, "fail", fmt.Sprintf("%s started tincan mcp %s but it stopped before the app connected: %s", who, when, l.Error), "Fix that error (tincan rejoin for a join problem), then restart the app."}
	case l.Initialized.IsZero() && !l.Ended.IsZero():
		return check{name, "fail", fmt.Sprintf("%s started tincan mcp %s and closed it without ever sending initialize", who, when), "The app gave up on tincan before talking to it. Remove and re-add the tincan server in the app, then restart the app."}
	case l.Initialized.IsZero():
		return check{name, "warn", fmt.Sprintf("%s started tincan mcp %s (pid %d) and has not sent initialize yet", who, when, l.PID), "If the tools are still missing, restart the app."}
	case l.ToolsListed.IsZero():
		return check{name, "fail", fmt.Sprintf("%s connected %s (framing %s) but never asked for the tool list, so it shows 0 tools", who, when, l.Framing), "Remove and re-add the tincan server in the app, then restart the app fully."}
	}
	detail := fmt.Sprintf("%s started tincan mcp %s and listed the tools", who, when)
	if l.ToolCalls > 0 {
		detail += " and called them"
	}
	if !l.Ended.IsZero() {
		detail += fmt.Sprintf("; that process ended %s ago", now.Sub(l.Ended).Round(time.Second))
		if l.Error != "" {
			detail += " with: " + l.Error
		}
		return check{name, "warn", detail, "If the tools are missing now, the app has not started tincan since. Restart the app."}
	}
	return check{name, "ok", detail, ""}
}

// buildCheck finds tincan mcp servers still running a different build
// than this binary, the state tincan upgrade leaves behind until each app
// reloads its server: the tools keep the old behavior, and a host can show
// 0 tools after a partial restart. The builds are called different, not
// older, since a relay can roll a release back. running says whether a
// recorded server still runs.
func buildCheck(ls []mcpserver.Launch, running func(mcpserver.Launch) bool) check {
	const name = "mcp builds"
	var stale []string
	var steps []string
	seen := map[string]bool{}
	for _, l := range ls {
		if !l.Ended.IsZero() || l.Version == "" || l.Version == Version || !running(l) {
			continue
		}
		who := l.Client
		if who == "" {
			who = "an app"
		}
		stale = append(stale, fmt.Sprintf("%s (pid %d) runs tincan %s", who, l.PID, l.Version))
		kind := mcpserver.HostKind(l.Client)
		if !seen[kind] {
			seen[kind] = true
			steps = append(steps, hostLabel(kind)+": "+mcpserver.ReloadStep(kind))
		}
	}
	if len(stale) == 0 {
		return check{name, "ok", "no running tincan mcp is on a different build than this binary (" + Version + ")", ""}
	}
	servers := "servers are"
	if len(stale) == 1 {
		servers = "server is"
	}
	return check{name, "warn", fmt.Sprintf("%d running tincan mcp %s on a different build than this binary (%s): %s",
		len(stale), servers, Version, strings.Join(stale, "; ")),
		"Reload each so it starts the new build. " + strings.Join(steps, ". ") + "."}
}

// hostLabel names a host kind for people.
func hostLabel(kind string) string {
	switch kind {
	case mcpserver.HostClaudeCode:
		return "Claude Code"
	case mcpserver.HostCodex:
		return "Codex"
	case mcpserver.HostCursor:
		return "Cursor"
	}
	return "other apps"
}

// hostFixNeeded reports whether the app on this machine is really not running
// tincan, so the numbered repair steps apply: a failed app launches or mcp
// config check, or no record that any app ever started tincan. Other warnings,
// such as a process that listed its tools and then ended, carry their own fix
// line, and the repair steps would have a healthy machine remove its server.
func hostFixNeeded(checks []check, launches []mcpserver.Launch) bool {
	for _, c := range checks {
		if c.Name != "app launches" && c.Name != "mcp config" {
			continue
		}
		if c.Status == "fail" {
			return true
		}
		if c.Name == "app launches" && c.Status == "warn" && len(launches) == 0 {
			return true
		}
	}
	return false
}

// hostFix is the repair for an app that lists tincan but does not run it.
func hostFix(exe string) []string {
	if exe == "" {
		exe = "/path/to/tincan"
	}
	entry, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"agent-tincan": map[string]any{"command": exe, "args": []string{"mcp"}}}})
	return []string{
		"Remove every tincan server from the app, including old or oddly named ones (for example \"user-tincan\" or \"user-tincan mcp\"). The mcp config entries above show where they are.",
		"Add exactly one server named agent-tincan: " + string(entry),
		"Use the full path to the binary and put mcp in args, not in the command. Claude Code adds --channel after mcp for channel wakes, and claude mcp add needs --scope user for the server to exist in every project (its default scope keeps it to the directory it was added in).",
		"Quit and reopen the app (a reload of one server is not always enough), then start a new chat.",
		"Run tincan doctor again: app launches should say the app listed the tools.",
	}
}

func printDoctor(w io.Writer, rep doctorReport) {
	fmt.Fprintf(w, "tincan %s at %s\n\n", rep.Version, rep.Binary)
	for _, c := range rep.Checks {
		fmt.Fprintf(w, "[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(w, "       fix: %s\n", c.Fix)
		}
	}
	if len(rep.Configs) > 0 {
		fmt.Fprintln(w, "\nMCP config entries that mention tincan:")
		for _, e := range rep.Configs {
			fmt.Fprintf(w, "  %s", e.File)
			if e.Scope != "" {
				fmt.Fprintf(w, " (%s)", e.Scope)
			}
			fmt.Fprintf(w, ": %q runs %s %s", e.Name, e.Command, strings.Join(e.Args, " "))
			if len(e.Problems) > 0 {
				fmt.Fprintf(w, "  <- %s", strings.Join(e.Problems, "; "))
			}
			fmt.Fprintln(w)
		}
	}
	if len(rep.Fix) > 0 {
		fmt.Fprintln(w, "\nTo fix the app's tincan connection:")
		for i, s := range rep.Fix {
			fmt.Fprintf(w, "  %d. %s\n", i+1, s)
		}
	}
	if rep.OK {
		fmt.Fprintln(w, "\nNo failures.")
	}
}

func webStatusCheck(ctx context.Context, r *client.Relay) check {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	roster, err := r.Roster(ctx)
	if err != nil {
		return check{"web authentication", "warn", "could not read roster: " + err.Error(), ""}
	}
	var notes []string
	for _, a := range roster.Agents {
		if a.SignedOutSite != "" {
			notes = append(notes, client.SignedOutHint(a.Name, &a.Target))
		}
	}
	if len(notes) == 0 {
		return check{"web authentication", "ok", "no reported signed-out browser sessions; missing reports mean unknown", ""}
	}
	return check{"web authentication", "warn", strings.Join(notes, " "), "Sign in on each named browser host. Fresh authenticated traffic or a session probe clears the mark."}
}

// webLimitCheck lists each web teammate whose site reported it is out of
// messages, with the reset time. It is the relay's latest observation: a
// limit drops off once its reset passes. A relay that predates limits
// reports none.
func webLimitCheck(ctx context.Context, r *client.Relay, now time.Time) check {
	const name = "web limits"
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	roster, err := r.Roster(ctx)
	if err != nil {
		return check{name, "warn", "could not read the roster: " + err.Error(), ""}
	}
	var limited []string
	for _, a := range roster.Agents {
		if note := a.LimitNote(now); note != "" {
			limited = append(limited, a.Name+" is "+note)
		}
	}
	if len(limited) == 0 {
		return check{name, "ok", "no web teammate reports its site out of messages", ""}
	}
	return check{name, "warn", strings.Join(limited, "; "),
		"Nothing to fix: the relay moves each one's unsent asks to another web chat teammate that is free, or holds them until the reset. List a teammate in failover.json in the relay state dir to keep asks off it."}
}

// relayMovesCheck reports whether this agent can find its relay by itself
// after the relay's address changes: the key is saved, and the search
// needs to list the tailnet, through tailscaled's LocalAPI or the
// tailscale CLI. A sandbox whose userspace tailscaled keeps its socket
// where tincan cannot find it, or one that reaches the tailnet only through
// a proxy, cannot list it and so would never find a moved relay.
func relayMovesCheck(ctx context.Context) check {
	n, source := client.TailnetNodes(ctx)
	if source == "" {
		return check{"relay moves", "warn",
			"the relay key is saved, but this machine cannot list its tailnet (no tailscaled socket tincan can find, and no working tailscale CLI), so it cannot find the relay by itself if its address changes",
			"If tailscaled runs in userspace, set TS_SOCKET to the path it was started with (its --socket flag) wherever tincan runs, then run tincan doctor again. Through a proxy alone, a moved relay has to be set by hand with tincan rejoin --relay."}
	}
	via := map[string]string{"localapi": "tailscaled's LocalAPI", "cli": "the tailscale CLI"}[source]
	if n == 0 {
		return check{"relay moves", "warn",
			"the relay key is saved, but " + via + " lists no tailnet addresses, so this agent cannot find the relay by itself if its address changes",
			"Check that tailscaled is logged in to the tailnet the relay is on (tailscale status), and if more than one tailscaled runs here, set TS_SOCKET to the one on that tailnet. Then run tincan doctor again."}
	}
	return check{"relay moves", "ok", fmt.Sprintf("the relay key is saved and this machine lists %d tailnet addresses through %s, so it finds the relay by itself if its address changes", n, via), ""}
}

// nativeHostsCheck lists the running native hosts, one per Chrome profile
// with the extension, from the presence file each keeps. A waiting host is
// a warning: two profiles that are both unnamed (or share a name) leave
// the second one's account unreachable until one is renamed.
func nativeHostsCheck(hosts []history.NativeHostPresence) check {
	const name = "chrome profiles"
	if len(hosts) == 0 {
		return check{name, "ok", "no Tincan extension native host is running (Chrome is closed, or no profile has the extension connected); web agents and live history reads need one", ""}
	}
	var serving, waiting []string
	storeYield := false
	for _, h := range hosts {
		label := "unnamed profile"
		if h.Profile != "" {
			label = "profile " + client.TerminalSafe(h.Profile)
		}
		build := client.TerminalSafe(h.Build) + " build"
		if h.Version != "" {
			build += " " + client.TerminalSafe(h.Version)
		}
		line := fmt.Sprintf("%s (%s, %s, pid %d)", label, build, filepath.Base(h.Socket), h.PID)
		if h.State != "waiting" {
			serving = append(serving, line)
			continue
		}
		waiting = append(waiting, line+": "+client.TerminalSafe(h.Reason))
		storeYield = storeYield || strings.Contains(h.Reason, "store build") || strings.Contains(h.Reason, "unpacked build")
	}
	detail := "serving: none"
	if len(serving) > 0 {
		detail = "serving: " + strings.Join(serving, "; ")
	}
	if len(waiting) == 0 {
		return check{name, "ok", detail, ""}
	}
	fix := "Two Chrome profiles are both unnamed or share a name, so only one of them is reachable. Name every profile but one in the extension's options page (" + history.OptionsPageHint + "), and run each named profile's web agents with --profile <name>."
	if storeYield {
		fix += " A host from the unpacked build waits while the store build's host runs; with both builds installed that is expected, and removing one of them stops the wait."
	}
	return check{name, "warn", detail + "; waiting: " + strings.Join(waiting, "; "), fix}
}

// secretKeyCheck gives the relay this agent's age public key again, so the
// owner can encrypt secrets to it.
func secretKeyCheck(ctx context.Context, r *client.Relay) check {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch err := client.SyncAgeKey(ctx, r); {
	case errors.Is(err, client.ErrAgeKeysUnsupported):
		return check{"secrets", "ok", "the relay is too old to take this agent's key for encrypted secrets", ""}
	case err != nil:
		return check{"secrets", "warn", "the owner cannot encrypt secrets to this agent: " + err.Error(), "Fix that, then run tincan doctor again."}
	}
	return check{"secrets", "ok", "the owner can encrypt secrets to this agent", ""}
}
