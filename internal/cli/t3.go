package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/envelope"
	"github.com/mvanhorn/agent-tincan/internal/t3bridge"
)

const (
	defaultT3ConfigPath     = "~/.config/tincan/t3.json"
	t3ThreadMCPInstructions = `- You are running inside a T3 Code thread connected to Agent Tincan. If an ask to a teammate does not answer inline, you do not need to wait or poll: Agent Tincan wakes this thread automatically when the reply arrives. You can also orchestrate other T3 Code threads across providers and models by asking your T3 teammate (supports project:, worktree:, provider:, model:, effort:, mode:, threads, find, projects, models, switch, steer, queue, stop, fork, settle, archive, pin, snooze).`
)

func t3Cmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "t3",
		Short: "Run T3 Code as a two-way Agent Tincan teammate (threads, watches, and multi-provider outbound)",
		Long: `Connect T3 Code to your Agent Tincan team in both directions:

  tincan t3 auth      authorize Agent Tincan against T3 Code's /mcp server (OAuth 2.1 PKCE)
  tincan t3 serve     run the local bridge (relay <-> T3 Code /mcp + SEP-3415 events/stream)
  tincan t3 install   wire T3's providers for outbound Tincan and install the background service
  tincan t3 threads   list T3 Code threads (optionally filtered by project or running state)
  tincan t3 models    list enabled T3 Code providers, models, effort options, and mode ceiling
  tincan t3 switch    switch an existing T3 thread to another provider, model, or effort level
  tincan t3 watch     opt in an interactive T3 thread to notify a teammate on settle/input/PR wake
  tincan t3 unwatch   stop watching a T3 thread
  tincan t3 doctor    check relay, T3 auth, mode ceiling, MCP Events stream, service, and providers

See docs/adapters/t3-code.md.`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		t3AuthCmd(),
		t3ServeCmd(),
		t3InstallCmd(),
		t3ThreadsCmd(),
		t3ModelsCmd(),
		t3SwitchCmd(),
		t3WatchCmd(),
		t3UnwatchCmd(),
		t3DoctorCmd(),
	)
	return cmd
}

func resolveT3ConfigPath(flagVal string) string {
	p, _ := resolveT3ConfigPathWithNote(flagVal)
	return p
}

// resolveT3ConfigPathWithNote chooses the t3 teammate config path. When
// --config is omitted and TINCAN_CONFIG points to a different standalone
// teammate (such as claude-code or codex), it falls back to the default
// ~/.config/tincan/t3.json when that file exists so `tincan t3 auth` updates
// the bridge's credentials instead of writing a stray t3-auth.json beside an
// unrelated teammate config.
func resolveT3ConfigPathWithNote(flagVal string) (string, string) {
	if strings.TrimSpace(flagVal) != "" {
		return expandHome(flagVal), ""
	}
	defaultCfg := filepath.Join(defaultT3ConfigDirFunc(), "t3.json")
	if env := strings.TrimSpace(os.Getenv("TINCAN_CONFIG")); env != "" {
		envPath := expandHome(env)
		if cfg, err := client.LoadConfigFrom(envPath); err == nil && cfg.Agent != "" && !isT3TeammateConfig(envPath, cfg) {
			if _, statErr := os.Stat(defaultCfg); statErr == nil {
				note := fmt.Sprintf("Note: TINCAN_CONFIG points to non-t3 teammate %q (%s); using %s instead (pass --config to override).", cfg.Agent, envPath, defaultCfg)
				return defaultCfg, note
			}
		}
		return envPath, ""
	}
	return defaultCfg, ""
}

func isT3TeammateConfig(cfgPath string, cfg client.Config) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.Agent)), "t3") {
		return true
	}
	base := strings.ToLower(filepath.Base(cfgPath))
	if base == "t3.json" || strings.HasPrefix(base, "t3-") {
		return true
	}
	return t3LateReplyRoutingActive(cfgPath, cfg)
}

func resolveT3Home(flagVal string) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return expandHome(flagVal), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return t3bridge.DefaultT3Home(home), nil
}

func resolveT3Origin(urlFlag, t3Home string, auth t3bridge.AuthConfig) (string, error) {
	if strings.TrimSpace(urlFlag) != "" {
		return t3bridge.ValidateOrigin(urlFlag)
	}
	// When credentials are already loaded, prefer their bound OAuth origin so a
	// remote login never sends its bearer token to a local T3 instance.
	if auth.Origin != "" {
		return t3bridge.ValidateOrigin(auth.Origin)
	}
	if rt, err := t3bridge.DiscoverLocalOrigin(t3Home); err == nil && rt.Origin != "" {
		return rt.Origin, nil
	}
	return "", fmt.Errorf("could not discover T3 Code server in %s/userdata/server-runtime.json; start T3 Code or pass --t3-url", t3Home)
}

func t3AuthCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag, tokenFile, listenHost, requireMode string
	var noBrowser, remoteApprove, fullAccess, yolo, noRestart bool
	cmd := &cobra.Command{
		Use:   "auth",
		Short: "Authorize Agent Tincan with T3 Code's /mcp server",
		Long: `Run T3 Code's OAuth 2.1 PKCE login so you can choose the access level
(recommended: Full access) in T3 Code's approval screen, then save the bearer
token privately (mode 0600) beside the t3 teammate's TINCAN_CONFIG.

Pass --full-access (or --yolo) to verify T3 Code granted a full-access ceiling
and fail non-zero instead of saving a Supervised-clamped token.

When T3 Code is installed locally, tincan also mints a fresh one-time sign-in
code beside the approval URL in case your browser asks to pair first. Pass
--remote-approve to approve from another computer: T3 Code takes a plain http
callback on loopback only, so tincan prints the ssh command that forwards the
callback port from that computer to this one.

For headless machines where you already have a bearer token file (mode 0600),
pass --token-file <path>. Note that T3 CLI-issued mcp-client tokens are clamped
to approval-required (Supervised); use browser OAuth for Full access.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			reqMode, err := resolveT3RequiredModeFlags(requireMode, fullAccess || yolo)
			if err != nil {
				return err
			}
			cfgPath, cfgNote := resolveT3ConfigPathWithNote(configPath)
			if cfgNote != "" {
				cmd.Println(cfgNote)
			}
			t3Home, err := resolveT3Home(t3HomeFlag)
			if err != nil {
				return err
			}
			origin, err := resolveT3Origin(t3URL, t3Home, t3bridge.AuthConfig{})
			if err != nil {
				return err
			}
			authPath := t3bridge.AuthPathForConfig(cfgPath)
			cmd.Printf("Authorizing %s -> %s\n", origin, authPath)

			var auth t3bridge.AuthConfig
			if tokenFile != "" {
				tok, err := t3bridge.LoadTokenFile(expandHome(tokenFile))
				if err != nil {
					return err
				}
				auth = t3bridge.AuthConfig{
					Origin:      origin,
					Token:       tok,
					TokenSource: "token-file",
					IssuedAt:    time.Now().UTC(),
				}
			} else {
				cbHost := strings.TrimSpace(listenHost)
				var openFn func(string) error
				if !noBrowser && !remoteApprove {
					openFn = openBrowser
				}
				auth, err = t3bridge.RunOAuthPKCE(cmd.Context(), t3bridge.OAuthOptions{
					Origin:       origin,
					CallbackHost: cbHost,
					ClientName:   "Agent Tincan",
					OpenBrowser:  openFn,
					PrintURL: func(u string) {
						cmd.Printf("Open this URL to approve Agent Tincan in T3 Code (pick Full access for unattended threads):\n  %s\n", u)
						if remoteApprove {
							cmd.Print(t3CallbackForwardHint(cmd.Context(), u))
						}
						if (remoteApprove || cbHost != "") && isLoopbackURL(origin) {
							cmd.Printf("Note: T3 Code is listening on loopback (%s). If approving from another device on Tailscale, open T3 over Tailscale Serve (--t3-url https://<host>) or open the URL on this Mac.\n", origin)
						}
						if code := tryCreateLocalT3PairingCode(cmd.Context()); code != "" {
							cmd.Printf("Sign-in code (if T3 asks to pair this browser): %s\n", code)
						}
					},
				})
				if err != nil {
					return err
				}
			}

			// Verify the token immediately with events/list and read runtimeMode ceiling before saving.
			mcpCli, err := t3bridge.NewMCPClient(auth.Origin, auth.Token, Version)
			if err != nil {
				return err
			}
			evRes, err := mcpCli.ListEvents(cmd.Context())
			if err != nil {
				return fmt.Errorf("T3 Code accepted login but events/list failed: %w", err)
			}
			caps, capErr := mcpCli.Capabilities(cmd.Context())
			switch {
			case capErr != nil:
				cmd.PrintErrf("Warning: could not read the token's runtime-mode ceiling (orchestrator_capabilities: %v); `tincan t3 serve` records it on start.\n", capErr)
			case caps.RuntimeMode != "":
				auth.RuntimeModeCeiling = caps.RuntimeMode
			}
			if reqMode != "" && reqMode != "inherit" {
				if capErr != nil {
					return fmt.Errorf("could not verify T3 runtime-mode ceiling for required mode %q (orchestrator_capabilities failed: %w); credentials were not saved", reqMode, capErr)
				}
				if !t3bridge.RuntimeModeMeets(auth.RuntimeModeCeiling, reqMode) {
					return fmt.Errorf("T3 Code granted mode ceiling %q, narrower than required %q; credentials were not saved. Re-run `tincan t3 auth --full-access --config %s` in a browser and choose Full access on T3 Code's approval page (CLI --token-file tokens are always clamped to approval-required)",
						nonEmptyStr(auth.RuntimeModeCeiling, "unknown"), reqMode, cfgPath)
				}
			}
			auth.ConfigPath = cleanAbsPath(cfgPath)
			if cfg, err := client.LoadConfigFrom(cfgPath); err == nil && cfg.Agent != "" {
				auth.Agent = cfg.Agent
			}
			if err := t3bridge.SaveAuth(authPath, auth); err != nil {
				return err
			}
			cmd.Printf("Authorized with %s (%s) at %s (%d MCP event types available).\nSaved private credentials to %s.\n",
				nonEmptyStr(evRes.ServerInfo.Name, "T3 Code"), evRes.ServerInfo.Version, auth.Origin, len(evRes.Events), authPath)
			if auth.RuntimeModeCeiling != "" {
				cmd.Printf("Mode ceiling: %s.\n", auth.RuntimeModeCeiling)
			}
			if t3bridge.RuntimeModeBelow(auth.RuntimeModeCeiling, "full-access") {
				cmd.Printf("Warning: T3 Code clamped this token to %s. The bridge cannot send into full-access threads (runtime_mode_escalation_denied), so late replies to them fall back to the asker's Tincan inbox.\nRun `tincan t3 auth --full-access --config %s` in a browser and choose Full access on T3 Code's approval page.\n", auth.RuntimeModeCeiling, cfgPath)
			}
			if !noRestart {
				restarted, detail, rErr := t3ServiceRestarter(cmd.Context(), cfgPath)
				switch {
				case rErr != nil:
					cmd.Printf("Note: saved credentials, but could not restart the T3 bridge service (%v). %s\n", rErr, detail)
				case restarted:
					cmd.Printf("%s\n", detail)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from ~/.t3/userdata/server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().StringVar(&tokenFile, "token-file", "", "read an existing bearer token from a private 0600 file instead of running OAuth")
	cmd.Flags().StringVar(&listenHost, "listen-host", "", "bind the OAuth callback listener to this host/IP instead of 127.0.0.1 (T3 Code refuses a plain http callback that is not on loopback)")
	cmd.Flags().BoolVar(&remoteApprove, "remote-approve", false, "approve from another computer: print the ssh command that forwards the OAuth callback port, and skip opening a local browser")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the OAuth approval URL without opening a browser")
	cmd.Flags().StringVar(&requireMode, "require-mode", "", "require T3 Code to grant at least this runtime-mode ceiling (full-access/yolo, auto, auto-accept-edits, approval-required)")
	cmd.Flags().BoolVar(&fullAccess, "full-access", false, "require T3 Code to grant a full-access ceiling (shorthand for --require-mode full-access)")
	cmd.Flags().BoolVar(&yolo, "yolo", false, "alias for --full-access")
	cmd.Flags().BoolVar(&noRestart, "no-restart", false, "do not restart a running local T3 bridge service after saving credentials")
	return cmd
}

func t3ServeCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag, defaultProject, defaultProvider, defaultModel, runtimeMode, notifyExpiry string
	var yolo bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the T3 Code bridge service (relay <-> T3 Code /mcp + SEP-3415 events)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer useServiceLog()()
			resolvedMode, err := resolveT3RuntimeModeFlags(runtimeMode, yolo, "full-access")
			if err != nil {
				return err
			}
			runtimeMode = resolvedMode
			cfgPath := resolveT3ConfigPath(configPath)
			cfg, err := client.LoadConfigFrom(cfgPath)
			if err != nil {
				return fmt.Errorf("load %s: %w", cfgPath, err)
			}
			if cfg.Relay == "" {
				return fmt.Errorf("no relay configured in %s: join first with TINCAN_CONFIG=%s tincan join <code> --relay <relay url>", cfgPath, cfgPath)
			}
			r, err := client.NewRelayFor(cfg)
			if err != nil {
				return err
			}
			learnRelayKeyWithin(cmd.Context(), r)

			t3Home, err := resolveT3Home(t3HomeFlag)
			if err != nil {
				return err
			}
			authPath := t3bridge.AuthPathForConfig(cfgPath)
			auth, err := t3bridge.LoadAuth(authPath)
			if err != nil {
				return fmt.Errorf("load T3 auth (%s): %w (run tincan t3 auth first)", authPath, err)
			}
			if auth.ConfigPath == "" || auth.Agent == "" {
				auth.ConfigPath = cleanAbsPath(cfgPath)
				if cfg.Agent != "" {
					auth.Agent = cfg.Agent
				}
				_ = t3bridge.SaveAuth(authPath, auth)
			}
			origin, err := resolveT3Origin(t3URL, t3Home, auth)
			if err != nil {
				return err
			}
			mcpCli, err := t3bridge.NewMCPClient(origin, auth.Token, Version)
			if err != nil {
				return err
			}

			state := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath))
			routes := t3bridge.NewRouteStore(t3bridge.RoutesPathForConfig(cfgPath))
			logger := newT3BridgeLogger(cmd.ErrOrStderr(), time.Now)
			recordT3RuntimeModeCeiling(cmd.Context(), mcpCli, authPath, &auth, runtimeMode, cfgPath, logger)
			br, err := t3bridge.NewBridge(t3bridge.Config{
				Relay:                     r,
				T3:                        mcpCli,
				State:                     state,
				Routes:                    routes,
				OwnAgent:                  cfg.Agent,
				AuthPath:                  authPath,
				NotifyExpiryAgent:         strings.TrimSpace(notifyExpiry),
				AllowedExternalConfigDirs: allowedT3ExternalConfigDirs(),
				DefaultProject:            defaultProject,
				DefaultProvider:           defaultProvider,
				DefaultModel:              defaultModel,
				DefaultRuntimeMode:        runtimeMode,
				Logger:                    logger,
				LateReplyGrace:            5 * time.Second,
			})
			if err != nil {
				return err
			}

			runCtx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			logger.Printf("t3 bridge: serving as %s against T3 Code at %s (runtimeMode=%s)", cfg.Agent, origin, runtimeMode)
			err = br.Run(runCtx)
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().StringVar(&defaultProject, "default-project", "", "default T3 project title or folder basename for asks without a project")
	cmd.Flags().StringVar(&defaultProvider, "default-provider", "", "default T3 provider instance or driver (e.g. claudeAgent, codex, antigravity) for launched threads")
	cmd.Flags().StringVar(&defaultModel, "default-model", "", "default T3 model id for launched threads (default: auto-selected from orchestrator_capabilities)")
	cmd.Flags().StringVar(&runtimeMode, "runtime-mode", "full-access", "default T3 runtimeMode for launched threads (full-access/yolo, auto, auto-accept-edits, approval-required/supervised, inherit)")
	cmd.Flags().BoolVar(&yolo, "yolo", false, "launch non-guest threads in full-access mode (shorthand for --runtime-mode full-access)")
	cmd.Flags().StringVar(&notifyExpiry, "notify-expiry", "", "Agent Tincan teammate to notify when T3 OAuth credentials are within 5 days of expiry")
	return cmd
}

func t3WatchCmd() *cobra.Command {
	var configPath, notifyAgent, note string
	var eventsCSV string
	var oneShot bool
	cmd := &cobra.Command{
		Use:   "watch <thread-id-or-url>",
		Short: "Opt an interactive T3 thread in to notify a teammate on settle, input, or PR watch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tid := t3bridge.ExtractThreadID(args[0])
			if tid == "" {
				return fmt.Errorf("invalid T3 thread id or URL %q", args[0])
			}
			if strings.TrimSpace(notifyAgent) == "" {
				return errors.New("--notify <agent> is required (for example --notify grokbot)")
			}
			cfgPath := resolveT3ConfigPath(configPath)
			events := parseWatchEvents(eventsCSV)
			state := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath))
			w := t3bridge.ThreadWatch{
				ID:          fmt.Sprintf("cli-%d", time.Now().UnixNano()),
				ThreadID:    tid,
				NotifyAgent: strings.TrimSpace(notifyAgent),
				OneShot:     oneShot,
				Note:        strings.TrimSpace(note),
				Events:      events,
				CreatedAt:   time.Now().UTC(),
			}
			if err := state.Update(func(d *t3bridge.StateData) error {
				d.Watches[tid] = append(d.Watches[tid], w)
				return nil
			}); err != nil {
				return err
			}
			cmd.Printf("Watching T3 thread %s -> notify %s on %s.\n", tid, w.NotifyAgent, strings.Join(events, ", "))
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&notifyAgent, "notify", "", "Agent Tincan teammate to notify (e.g. grokbot)")
	cmd.Flags().StringVar(&eventsCSV, "events", "settled,needs_input,pr_watch", "comma-separated events: settled, needs_input, pr_watch")
	cmd.Flags().StringVar(&note, "note", "", "optional instruction or context included in notifications")
	cmd.Flags().BoolVar(&oneShot, "once", false, "remove the watch after the first settled notification")
	return cmd
}

func t3UnwatchCmd() *cobra.Command {
	var configPath, notifyAgent string
	cmd := &cobra.Command{
		Use:   "unwatch <thread-id-or-url>",
		Short: "Stop watching a T3 thread",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tid := t3bridge.ExtractThreadID(args[0])
			if tid == "" {
				return fmt.Errorf("invalid T3 thread id or URL %q", args[0])
			}
			cfgPath := resolveT3ConfigPath(configPath)
			state := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath))
			removed := 0
			if err := state.Update(func(d *t3bridge.StateData) error {
				list := d.Watches[tid]
				var kept []t3bridge.ThreadWatch
				for _, w := range list {
					if notifyAgent == "" || w.NotifyAgent == notifyAgent {
						removed++
						continue
					}
					kept = append(kept, w)
				}
				if len(kept) == 0 {
					delete(d.Watches, tid)
				} else {
					d.Watches[tid] = kept
				}
				return nil
			}); err != nil {
				return err
			}
			cmd.Printf("Removed %d watch(es) on T3 thread %s.\n", removed, tid)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&notifyAgent, "notify", "", "remove only watches notifying this agent")
	return cmd
}

func t3DoctorCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check T3 Code teammate relay, auth, MCP Events stream, service, and provider wiring",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath := resolveT3ConfigPath(configPath)
			t3Home, err := resolveT3Home(t3HomeFlag)
			if err != nil {
				return err
			}
			home, _ := os.UserHomeDir()
			checks, providers := runT3DoctorChecks(cmd.Context(), home, t3Home, cfgPath, t3URL)
			ok := true
			for _, c := range checks {
				if c.Status == "fail" {
					ok = false
				}
			}
			if asJSON {
				rep := struct {
					OK        bool                      `json:"ok"`
					Checks    []check                   `json:"checks"`
					Providers []t3bridge.ProviderStatus `json:"providers,omitempty"`
				}{OK: ok, Checks: checks, Providers: providers}
				if err := printJSON(cmd, rep); err != nil {
					return err
				}
				if !ok {
					return &ExitError{Code: 1, Silent: true}
				}
				return nil
			}
			for _, c := range checks {
				cmd.Printf("[%s] %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
				if c.Fix != "" {
					cmd.Printf("      fix: %s\n", c.Fix)
				}
			}
			if len(providers) > 0 {
				cmd.Println("\nT3 providers:")
				for _, p := range providers {
					cmd.Printf("  - %s (%s): %s [%s]\n", p.InstanceID, p.Driver, p.State, p.ConfigPath)
					if p.Detail != "" {
						cmd.Printf("    %s\n", p.Detail)
					}
				}
			}
			if !ok {
				return &ExitError{Code: 1, Silent: true}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print checks as JSON")
	return cmd
}

func runT3DoctorChecks(ctx context.Context, home, t3Home, cfgPath, t3URL string) ([]check, []t3bridge.ProviderStatus) {
	var checks []check

	// 1. Tincan relay config & reachability.
	cfg, err := client.LoadConfigFrom(cfgPath)
	if err != nil || cfg.Relay == "" {
		checks = append(checks, check{
			Name:   "relay",
			Status: "fail",
			Detail: fmt.Sprintf("not joined in %s", cfgPath),
			Fix:    fmt.Sprintf("On an admin device run `tincan invite t3 --kind t3-code`, then `TINCAN_CONFIG=%s tincan join <code> --relay <relay url>`.", cfgPath),
		})
	} else {
		r, rErr := client.NewRelayFor(cfg)
		if rErr != nil {
			checks = append(checks, check{Name: "relay", Status: "fail", Detail: rErr.Error()})
		} else {
			pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, aErr := r.Agents(pctx)
			cancel()
			if aErr != nil {
				checks = append(checks, check{Name: "relay", Status: "fail", Detail: fmt.Sprintf("relay %s unreachable as %s: %v", cfg.Relay, cfg.Agent, aErr), Fix: fmt.Sprintf("Check Tailscale or run TINCAN_CONFIG=%s tincan rejoin.", cfgPath)})
			} else {
				checks = append(checks, check{Name: "relay", Status: "ok", Detail: fmt.Sprintf("joined as %s on %s", cfg.Agent, cfg.Relay)})
			}
		}
	}

	// 2. T3 auth file & token validity (never print token).
	authPath := t3bridge.AuthPathForConfig(cfgPath)
	auth, authErr := t3bridge.LoadAuth(authPath)
	if authErr != nil {
		checks = append(checks, check{
			Name:   "t3 auth",
			Status: "fail",
			Detail: authErr.Error(),
			Fix:    fmt.Sprintf("Run `tincan t3 auth --config %s` to authorize Agent Tincan with T3 Code.", cfgPath),
		})
	} else {
		sum := auth.Summary()
		status := "ok"
		detail := fmt.Sprintf("credentials valid in %s (origin %s", authPath, sum.Origin)
		if sum.TokenSource != "" {
			detail += ", source " + sum.TokenSource
		}
		if sum.HasRefreshToken {
			detail += ", refresh_token present"
		}
		if !sum.ExpiresAt.IsZero() {
			rem := time.Until(sum.ExpiresAt)
			if rem <= 0 {
				status = "fail"
				detail = fmt.Sprintf("T3 OAuth token in %s expired at %s", authPath, sum.ExpiresAt.Format(time.RFC3339))
			} else {
				detail += fmt.Sprintf(", expires in %s", rem.Round(time.Hour))
			}
		}
		if status != "fail" {
			detail += ")"
		}
		fix := ""
		if !sum.ExpiresAt.IsZero() {
			rem := time.Until(sum.ExpiresAt)
			if rem <= 0 {
				fix = fmt.Sprintf("Run `tincan t3 auth --config %s` to re-authorize.", cfgPath)
			} else if rem < 72*time.Hour {
				status = "warn"
				fix = fmt.Sprintf("Run `tincan t3 auth --config %s` before it expires.", cfgPath)
			}
		}
		checks = append(checks, check{Name: "t3 auth", Status: status, Detail: detail, Fix: fix})
	}

	// 3. T3 server + SEP-3415 MCP Events + runtimeMode ceiling check.
	origin, origErr := resolveT3Origin(t3URL, t3Home, auth)
	if origErr != nil {
		checks = append(checks, check{Name: "t3 server", Status: "fail", Detail: origErr.Error(), Fix: "Start T3 Code Nightly or pass --t3-url."})
	} else if authErr == nil {
		mcpCli, cErr := t3bridge.NewMCPClient(origin, auth.Token, Version)
		if cErr != nil {
			checks = append(checks, check{Name: "t3 server", Status: "fail", Detail: cErr.Error()})
		} else {
			lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			evRes, lErr := mcpCli.ListEvents(lctx)
			cancel()
			if lErr != nil {
				checks = append(checks, check{Name: "t3 events", Status: "fail", Detail: fmt.Sprintf("events/list at %s failed: %v", origin, lErr), Fix: "Confirm T3 Code Nightly is running with MCP Events enabled and re-run `tincan t3 auth` if 401."})
			} else {
				available := make(map[string]bool, len(evRes.Events))
				for _, ev := range evRes.Events {
					available[ev.Name] = true
				}
				var missing []string
				for _, reqEv := range t3bridge.WatchedMilestoneEvents {
					if !available[reqEv] {
						missing = append(missing, reqEv)
					}
				}
				if len(missing) > 0 {
					checks = append(checks, check{
						Name:   "t3 events",
						Status: "fail",
						Detail: fmt.Sprintf("%s %s at %s is missing required MCP events: %s", nonEmptyStr(evRes.ServerInfo.Name, "T3 Code"), evRes.ServerInfo.Version, origin, strings.Join(missing, ", ")),
						Fix:    "Upgrade T3 Code Nightly to a build that exposes thread.run_settled, thread.needs_input, thread.input_resolved, and pr.watch_wake on /mcp.",
					})
				} else {
					sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
					pErr := mcpCli.ProbeEventStream(sctx, t3bridge.WatchedMilestoneEvents[0])
					scancel()
					if pErr != nil {
						checks = append(checks, check{
							Name:   "t3 events",
							Status: "fail",
							Detail: fmt.Sprintf("events/stream probe at %s failed: %v", origin, pErr),
							Fix:    "Confirm T3 Code Nightly supports SEP-3415 SSE streaming on /mcp and re-run `tincan t3 auth` if unauthorized.",
						})
					} else {
						checks = append(checks, check{
							Name:   "t3 events",
							Status: "ok",
							Detail: fmt.Sprintf("%s %s at %s (%d SEP-3415 event types; events/stream handshake ok)", nonEmptyStr(evRes.ServerInfo.Name, "T3 Code"), evRes.ServerInfo.Version, origin, len(evRes.Events)),
						})
					}
				}
			}

			cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
			caps, capErr := mcpCli.Capabilities(cctx)
			ccancel()
			if c, ok := t3ModeCeilingCheck(auth.RuntimeModeCeiling, caps.RuntimeMode, capErr, t3ServiceRuntimeMode(home), cfgPath); ok {
				checks = append(checks, c)
			}
		}
	}

	// 4. Service status + active watches.
	if runtime.GOOS == "darwin" {
		loaded := launchctl{uid: os.Getuid()}.Loaded(t3ServiceLabel)
		if loaded {
			checks = append(checks, check{Name: "service", Status: "ok", Detail: t3ServiceLabel + " is loaded in launchd"})
		} else {
			checks = append(checks, check{Name: "service", Status: "warn", Detail: t3ServiceLabel + " is not loaded", Fix: fmt.Sprintf("Run `tincan t3 install --config %s --start`.", cfgPath)})
		}
	}
	if snap, err := t3bridge.NewStateStore(t3bridge.StatePathForConfig(cfgPath)).Snapshot(); err == nil {
		watchCount := 0
		for _, ws := range snap.Watches {
			watchCount += len(ws)
		}
		activeAsks := 0
		for _, a := range snap.Asks {
			if !a.Done {
				activeAsks++
			}
		}
		checks = append(checks, check{Name: "state", Status: "ok", Detail: fmt.Sprintf("%d active dispatched thread(s), %d watched thread(s)", activeAsks, watchCount)})
	}

	// 5. Provider MCP wiring.
	providers, pErr := t3bridge.InspectProviders(home, t3Home, cfgPath)
	if pErr != nil {
		checks = append(checks, check{Name: "t3 providers", Status: "warn", Detail: pErr.Error()})
	} else if len(providers) == 0 {
		checks = append(checks, check{Name: "t3 providers", Status: "warn", Detail: "no T3 provider MCP configs discovered yet", Fix: "Open T3 Code once, then run `tincan t3 install`."})
	} else {
		wired, missing, shared, broken := 0, 0, 0, 0
		for _, p := range providers {
			switch p.State {
			case t3bridge.ProviderWired:
				wired++
			case t3bridge.ProviderSharedOther:
				shared++
			case t3bridge.ProviderMissing:
				missing++
			case t3bridge.ProviderError:
				broken++
			}
		}
		st := "ok"
		fix := ""
		if broken > 0 {
			st = "fail"
			fix = "Fix malformed provider config JSON/TOML reported below."
		} else if missing > 0 {
			st = "warn"
			fix = fmt.Sprintf("Run `tincan t3 install --config %s` to wire the remaining T3 providers.", cfgPath)
		}
		checks = append(checks, check{
			Name:   "t3 providers",
			Status: st,
			Detail: fmt.Sprintf("%d wired to t3, %d using another tincan agent, %d missing, %d broken", wired, shared, missing, broken),
			Fix:    fix,
		})
	}

	if warnings := t3bridge.CheckAntigravityWrapperSessions(home, t3Home, cfgPath); len(warnings) > 0 {
		paths := make([]string, 0, len(warnings))
		for _, w := range warnings {
			paths = append(paths, w.SessionConfigPath)
		}
		checks = append(checks, check{
			Name:   "t3 antigravity wrapper",
			Status: "warn",
			Detail: fmt.Sprintf("%d ccswap staged Antigravity session(s) missing agent-tincan in mcp_config.json (%s)", len(warnings), strings.Join(paths, ", ")),
			Fix:    "Upgrade or reinstall ccswap (`uv tool upgrade ccswap`, or `uv tool install --force <path-to-ccswap-checkout>` for a local build) so staged Antigravity sessions symlink config/ to the T3 profile, then restart affected Neon threads.",
		})
	}

	return checks, providers
}

func parseWatchEvents(csv string) []string {
	var out []string
	for part := range strings.SplitSeq(csv, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case "settled", "thread.run_settled":
			out = append(out, "thread.run_settled")
		case "needs_input", "input", "thread.needs_input":
			out = append(out, "thread.needs_input")
		case "pr_watch", "pr", "pr.watch_wake":
			out = append(out, "pr.watch_wake")
		}
	}
	if len(out) == 0 {
		return []string{"thread.run_settled", "thread.needs_input", "pr.watch_wake"}
	}
	return out
}

// t3LateReplyRoutingActive reports whether outbound asks from a T3 Code thread
// using cfgPath/cfg should record routes for tincan t3 serve. It matches only
// the T3 bridge's own agent/config, never a standalone teammate whose config
// happens to share the same directory as t3-auth.json.
func t3LateReplyRoutingActive(cfgPath string, cfg client.Config) bool {
	if cfg.Agent == "t3" || cfg.Agent == "t3-code" {
		return true
	}
	if cfgPath == "" {
		return false
	}
	auth, err := t3bridge.LoadAuth(t3bridge.AuthPathForConfig(cfgPath))
	if err != nil {
		return false
	}
	if auth.ConfigPath != "" && cleanAbsPath(auth.ConfigPath) == cleanAbsPath(cfgPath) {
		return true
	}
	if auth.Agent != "" && cfg.Agent != "" && auth.Agent == cfg.Agent {
		return true
	}
	return auth.ConfigPath == "" && auth.Agent == "" && filepath.Base(cfgPath) == "t3.json"
}

func cleanAbsPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Clean(abs)
}

// Test hooks for default OS and T3 config directories so unit tests stay hermetic.
var (
	defaultT3ConfigDirFunc = func() string { return filepath.Dir(expandHome(defaultT3ConfigPath)) }
	defaultOSConfigDirFunc = func() string { return filepath.Dir(client.DefaultConfigPath()) }
)

func newT3BridgeLogger(w io.Writer, now func() time.Time) *log.Logger {
	return log.New(client.NewLogWriter(w, now), "", 0)
}

func allowedT3ExternalConfigDirs() []string {
	if dir := cleanAbsPath(defaultOSConfigDirFunc()); dir != "" {
		return []string{dir}
	}
	return nil
}

// t3BridgeRoutesPath reports the shared t3-routes.json path when a T3 bridge is
// configured alongside cfgPath (or cfg is itself the T3 bridge agent). When
// cfgPath is the default OS config (e.g. ~/Library/Application Support/tincan/client.json
// on macOS), it also checks the default T3 config directory (~/.config/tincan/)
// so standalone claude-code threads inside T3 record routes for late-reply
// wakeups without altering their relay sessions.
func t3BridgeRoutesPath(cfgPath string, cfg client.Config) (string, bool) {
	if cfgPath == "" {
		return "", false
	}
	if t3LateReplyRoutingActive(cfgPath, cfg) {
		return t3bridge.RoutesPathForConfig(cfgPath), true
	}
	dir := filepath.Dir(cfgPath)
	if hasT3BridgeFiles(dir) {
		return t3bridge.RoutesPathForConfig(cfgPath), true
	}
	osDir := cleanAbsPath(defaultOSConfigDirFunc())
	t3Dir := cleanAbsPath(defaultT3ConfigDirFunc())
	if osDir != "" && t3Dir != "" && cleanAbsPath(dir) == osDir && t3Dir != osDir && hasT3BridgeFiles(t3Dir) {
		return filepath.Join(t3Dir, t3bridge.DefaultRoutesFileName), true
	}
	return "", false
}

func hasT3BridgeFiles(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, t3bridge.DefaultAuthFileName)); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, t3bridge.DefaultStateFileName)); err == nil {
		return true
	}
	return false
}

// recordT3OutboundResult records pending asks in t3-routes.json and clears or
// marks inline-answered asks so tincan t3 serve never echoes a reply already read.
func recordT3OutboundResult(routes *t3bridge.RouteStore, threadID, fromAgent, fromConfig string, res client.Result) {
	if routes == nil || threadID == "" || res.Request.ID == "" {
		return
	}
	switch res.Status {
	case envelope.StatusAnswered, envelope.StatusFailed, envelope.StatusDeclined:
		_ = routes.MarkInlineDone(res.Request.ID)
	default:
		snippet := strings.Join(strings.Fields(strings.TrimSpace(res.Request.Body)), " ")
		if len(snippet) > 120 {
			snippet = snippet[:117] + "..."
		}
		_ = routes.RecordOutbound(t3bridge.OutboundRoute{
			RequestID:     res.Request.ID,
			ThreadID:      threadID,
			ToAgent:       res.Request.To,
			FromAgent:     strings.TrimSpace(fromAgent),
			FromConfig:    cleanAbsPath(fromConfig),
			PromptSnippet: snippet,
		})
	}
}

func resolveT3RuntimeModeFlags(runtimeMode string, yolo bool, defaultMode string) (string, error) {
	norm, ok := t3bridge.NormalizeRuntimeMode(runtimeMode)
	if !ok {
		return "", fmt.Errorf("invalid --runtime-mode %q: want full-access (or yolo), auto, auto-accept-edits, approval-required (or supervised), or inherit", runtimeMode)
	}
	if yolo {
		if norm != "" && norm != "full-access" {
			return "", fmt.Errorf("--yolo cannot be combined with --runtime-mode %s", runtimeMode)
		}
		return "full-access", nil
	}
	if norm == "" {
		return defaultMode, nil
	}
	return norm, nil
}

func resolveT3RequiredModeFlags(requireMode string, fullAccess bool) (string, error) {
	norm, ok := t3bridge.NormalizeRuntimeMode(requireMode)
	if !ok {
		return "", fmt.Errorf("invalid --require-mode %q: want full-access (or yolo), auto, auto-accept-edits, or approval-required (or supervised)", requireMode)
	}
	if norm == "inherit" {
		return "", errors.New("invalid --require-mode \"inherit\": specify a concrete mode such as full-access, auto, auto-accept-edits, or approval-required")
	}
	if fullAccess {
		if norm != "" && norm != "full-access" {
			return "", fmt.Errorf("--full-access/--yolo cannot be combined with --require-mode %s", requireMode)
		}
		return "full-access", nil
	}
	return norm, nil
}

func openT3MCPClient(configPath, t3URL, t3HomeFlag string) (*t3bridge.MCPClient, string, error) {
	cfgPath := resolveT3ConfigPath(configPath)
	t3Home, err := resolveT3Home(t3HomeFlag)
	if err != nil {
		return nil, "", err
	}
	authPath := t3bridge.AuthPathForConfig(cfgPath)
	auth, err := t3bridge.LoadAuth(authPath)
	if err != nil {
		return nil, "", fmt.Errorf("load T3 auth (%s): %w (run tincan t3 auth first)", authPath, err)
	}
	origin, err := resolveT3Origin(t3URL, t3Home, auth)
	if err != nil {
		return nil, "", err
	}
	mcpCli, err := t3bridge.NewMCPClient(origin, auth.Token, Version)
	if err != nil {
		return nil, "", err
	}
	return mcpCli, origin, nil
}

func t3ThreadsCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag, project string
	var running, asJSON bool
	var limit int
	cmd := &cobra.Command{
		Use:   "threads",
		Short: "List T3 Code threads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mcpCli, _, err := openT3MCPClient(configPath, t3URL, t3HomeFlag)
			if err != nil {
				return err
			}
			var projectID string
			if strings.TrimSpace(project) != "" {
				projs, err := mcpCli.ListProjects(cmd.Context())
				if err != nil {
					return err
				}
				want := strings.ToLower(strings.TrimSpace(project))
				for _, p := range projs {
					if strings.ToLower(p.ID) == want || strings.ToLower(p.Title) == want || strings.ToLower(filepath.Base(p.WorkspaceRoot)) == want {
						projectID = p.ID
						break
					}
				}
				if projectID == "" {
					return fmt.Errorf("T3 project %q not found", project)
				}
			}
			var statuses []string
			if running {
				statuses = []string{"running", "starting", "queued", "preparing", "waiting"}
			}
			threads, err := mcpCli.ListThreads(cmd.Context(), t3bridge.ListThreadsInput{
				ProjectID:   projectID,
				AllProjects: projectID == "",
				Statuses:    statuses,
				Limit:       limit,
			})
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd, threads)
			}
			if len(threads) == 0 {
				cmd.Println("No matching T3 threads.")
				return nil
			}
			for _, t := range threads {
				status := t.Status
				if status == "" {
					status = "idle"
				}
				title := strings.TrimSpace(t.Title)
				if title == "" {
					title = "(untitled)"
				}
				line := fmt.Sprintf("- [%s] %s (%s)", status, title, t.ResolvedID())
				if t.Link != "" {
					line += " " + t.Link
				}
				cmd.Println(line)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().StringVar(&project, "project", "", "filter to one T3 project (by ID, title, or workspace basename)")
	cmd.Flags().BoolVar(&running, "running", false, "show only active/running threads")
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum threads to list")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print threads as JSON")
	return cmd
}

func t3ModelsCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "models",
		Short: "List enabled T3 Code providers, models, effort options, and token mode ceiling",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mcpCli, _, err := openT3MCPClient(configPath, t3URL, t3HomeFlag)
			if err != nil {
				return err
			}
			caps, err := mcpCli.Capabilities(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(cmd, caps)
			}
			if caps.RuntimeMode != "" {
				cmd.Printf("Mode ceiling: %s\n", caps.RuntimeMode)
			}
			for _, p := range caps.Providers {
				if !p.CanRunChildTask {
					continue
				}
				cmd.Printf("\n%s (%s):\n", p.ProviderInstanceID, p.DriverKind)
				for _, m := range p.Models {
					var sb strings.Builder
					sb.WriteString("  - ")
					sb.WriteString(m.ID)
					if m.Label != "" && m.Label != m.ID {
						sb.WriteString(" (")
						sb.WriteString(m.Label)
						sb.WriteByte(')')
					}
					for _, opt := range m.Options {
						if len(opt.Values) > 0 {
							vals := make([]string, 0, len(opt.Values))
							for _, v := range opt.Values {
								vals = append(vals, fmt.Sprint(v))
							}
							fmt.Fprintf(&sb, " [%s: %s]", opt.ID, strings.Join(vals, "/"))
						}
					}
					cmd.Println(sb.String())
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print capabilities as JSON")
	return cmd
}

func t3SwitchCmd() *cobra.Command {
	var configPath, t3URL, t3HomeFlag, provider, model, effort string
	cmd := &cobra.Command{
		Use:   "switch <thread-id-or-url>",
		Short: "Switch an existing T3 Code thread to another provider, model, or effort level",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tid := t3bridge.ExtractThreadID(args[0])
			if tid == "" {
				return fmt.Errorf("invalid T3 thread id or URL %q", args[0])
			}
			if strings.TrimSpace(provider) == "" && strings.TrimSpace(model) == "" && strings.TrimSpace(effort) == "" {
				return errors.New("pass at least one of --provider, --model, or --effort")
			}
			mcpCli, _, err := openT3MCPClient(configPath, t3URL, t3HomeFlag)
			if err != nil {
				return err
			}
			sel, err := t3bridge.ResolveThreadModelSelection(cmd.Context(), mcpCli, tid, provider, model, effort)
			if err != nil {
				return fmt.Errorf("%w (run `tincan t3 models` to see available choices)", err)
			}
			if _, err := mcpCli.ConfigureThread(cmd.Context(), tid, sel); err != nil {
				return err
			}
			provLabel := sel.InstanceID
			if provLabel == "" {
				provLabel = sel.Provider
			}
			cmd.Printf("Switched T3 thread %s to %s / %s.\n", tid, provLabel, sel.Model)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "t3 teammate config (default: $TINCAN_CONFIG, else ~/.config/tincan/t3.json)")
	cmd.Flags().StringVar(&t3URL, "t3-url", "", "T3 Code server origin (default: discovered from server-runtime.json)")
	cmd.Flags().StringVar(&t3HomeFlag, "t3-home", "", "T3 Code data directory (default: $T3CODE_HOME, else ~/.t3)")
	cmd.Flags().StringVar(&provider, "provider", "", "target T3 provider instance or driver (e.g. claudeAgent, codex, antigravity)")
	cmd.Flags().StringVar(&model, "model", "", "target T3 model id or alias (e.g. opus, sonnet, codex, gemini, neon)")
	cmd.Flags().StringVar(&effort, "effort", "", "reasoning/thinking effort (e.g. low, medium, high, max)")
	return cmd
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	h := u.Hostname()
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// t3CallbackForwardHint says how a browser on another computer reaches the
// OAuth callback of the approval page authURL. T3 Code refuses a redirect that
// is neither https nor on loopback, so the listener stays on loopback here and
// ssh carries the port. It is "" when the callback is not on loopback.
func t3CallbackForwardHint(ctx context.Context, authURL string) string {
	u, err := url.Parse(authURL)
	if err != nil {
		return ""
	}
	redirect := u.Query().Get("redirect_uri")
	cb, err := url.Parse(redirect)
	if err != nil || !isLoopbackURL(redirect) {
		return ""
	}
	host, err := detectTailscaleIPv4(ctx)
	if err != nil {
		host = "<this machine>"
	}
	return fmt.Sprintf("To approve from another computer, first run this there and leave it running until you have approved:\n  ssh -N -L %s:%s %s\n", cb.Host, cb.Host, host)
}

func detectTailscaleIPv4(ctx context.Context) (string, error) {
	if path, err := exec.LookPath("tailscale"); err == nil {
		tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := exec.CommandContext(tctx, path, "ip", "-4").Output()
		cancel()
		if err == nil {
			for line := range strings.SplitSeq(string(out), "\n") {
				ip := strings.TrimSpace(line)
				if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
					return ip, nil
				}
			}
		}
	}
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() != nil && cgnat.Contains(ip) {
			return ip.String(), nil
		}
	}
	return "", errors.New("no 100.64.0.0/10 Tailscale interface found")
}

// t3PairingCandidateTimeout bounds one `auth pairing create` attempt. A cold
// Electron start of the bundled server can take several seconds on a busy Mac.
const t3PairingCandidateTimeout = 15 * time.Second

// t3MacAppNames lists the macOS T3 Code app bundles tried for a pairing code,
// in preference order.
var t3MacAppNames = []string{"T3 Code (Nightly)", "T3 Code (Beta)", "T3 Code"}

type t3PairingCmd struct {
	bin  string
	args []string
	env  []string
}

type t3PairingCode struct {
	Code    string
	Expires string
}

func (p t3PairingCode) String() string {
	if p.Expires == "" {
		return p.Code
	}
	return fmt.Sprintf("%s (expires %s)", p.Code, p.Expires)
}

func tryCreateLocalT3PairingCode(ctx context.Context) string {
	var candidates []t3PairingCmd
	if nodeBin, entry := strings.TrimSpace(os.Getenv("T3_ACP_MCP_NODE")), strings.TrimSpace(os.Getenv("T3_ACP_MCP_ENTRYPOINT")); nodeBin != "" && entry != "" {
		candidates = append(candidates, t3PairingCmd{bin: nodeBin, args: []string{entry, "auth", "pairing", "create"}})
	}
	if t3Bin, err := exec.LookPath("t3"); err == nil {
		candidates = append(candidates, t3PairingCmd{bin: t3Bin, args: []string{"auth", "pairing", "create"}})
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, t3MacAppPairingCandidates("/Applications", t3MacAppNames)...)
	}
	return runT3PairingCandidates(ctx, candidates, t3PairingCandidateTimeout).String()
}

// t3MacAppPairingCandidates returns one candidate per installed app bundle.
// The server entry lives inside app.asar, a single archive file that Electron
// reads as a directory but the OS does not, so we stat the archive itself
// rather than a path inside it.
func t3MacAppPairingCandidates(appsDir string, apps []string) []t3PairingCmd {
	var out []t3PairingCmd
	for _, app := range apps {
		bundle := filepath.Join(appsDir, app+".app")
		bin := filepath.Join(bundle, "Contents", "MacOS", app)
		asar := filepath.Join(bundle, "Contents", "Resources", "app.asar")
		if fi, err := os.Stat(bin); err != nil || fi.IsDir() {
			continue
		}
		if fi, err := os.Stat(asar); err != nil || fi.IsDir() {
			continue
		}
		out = append(out, t3PairingCmd{
			bin:  bin,
			args: []string{filepath.Join(asar, "apps", "server", "dist", "bin.mjs"), "auth", "pairing", "create"},
			env:  append(os.Environ(), "ELECTRON_RUN_AS_NODE=1"),
		})
	}
	return out
}

func runT3PairingCandidates(ctx context.Context, candidates []t3PairingCmd, timeout time.Duration) t3PairingCode {
	for _, c := range candidates {
		tctx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(tctx, c.bin, c.args...)
		if len(c.env) > 0 {
			cmd.Env = c.env
		}
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil {
			continue
		}
		if code := parseT3PairingCode(string(out)); code.Code != "" {
			return code
		}
	}
	return t3PairingCode{}
}

// parseT3PairingCode reads the output of `t3 auth pairing create`, e.g.
//
//	Issued client pairing token <uuid>.
//	Token: 3DJD...
//	Expires at: 2026-12-03T00:06:52.051Z
//
// A line labeled "Token:" or "...code:" carries the code; "Expires...:" the
// expiry, shown in local time when it parses as RFC 3339.
func parseT3PairingCode(out string) t3PairingCode {
	var res t3PairingCode
	var fallback string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		if strings.Contains(low, "://") {
			continue
		}
		if label, after, ok := strings.Cut(line, ":"); ok {
			label = strings.ToLower(strings.TrimSpace(label))
			value := strings.TrimSpace(after)
			switch {
			case strings.HasPrefix(label, "expires"):
				if res.Expires == "" && value != "" {
					res.Expires = formatT3PairingExpiry(value)
				}
				continue
			case res.Code == "" && (label == "token" || strings.HasSuffix(label, " token") || label == "code" || strings.HasSuffix(label, " code")):
				if fields := strings.Fields(value); len(fields) > 0 && len(fields[0]) >= 4 {
					res.Code = fields[0]
				}
				continue
			}
		}
		if fields := strings.Fields(line); len(fields) == 1 && len(fields[0]) >= 6 {
			fallback = fields[0]
		}
	}
	if res.Code == "" {
		res.Code = fallback
	}
	if res.Code == "" {
		return t3PairingCode{}
	}
	return res
}

func formatT3PairingExpiry(v string) string {
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.Local().Format("2006-01-02 15:04 MST")
	}
	return v
}

func nonEmptyStr(s, fallback string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return fallback
}

// recordT3RuntimeModeCeiling reads the token's live runtime-mode ceiling at
// serve start, saves it to t3-auth.json when it changed (tokens issued before
// v0.35 never recorded one), and warns when it is below the mode the bridge
// launches threads in.
func recordT3RuntimeModeCeiling(ctx context.Context, mcpCli *t3bridge.MCPClient, authPath string, auth *t3bridge.AuthConfig, runtimeMode, cfgPath string, logger *log.Logger) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	caps, err := mcpCli.Capabilities(cctx)
	cancel()
	if err != nil {
		logger.Printf("t3 bridge: could not read runtime-mode ceiling: %v", err)
		return
	}
	if caps.RuntimeMode == "" {
		return
	}
	if caps.RuntimeMode != auth.RuntimeModeCeiling {
		updated, saveErr := t3bridge.UpdateAuthCeilingIfTokenMatches(authPath, auth.Token, caps.RuntimeMode)
		if saveErr != nil {
			logger.Printf("t3 bridge: save runtime-mode ceiling to %s failed: %v", authPath, saveErr)
		} else if updated {
			auth.RuntimeModeCeiling = caps.RuntimeMode
		}
	}
	want := runtimeMode
	if want == "" || want == "inherit" {
		want = "full-access"
	}
	if t3bridge.RuntimeModeBelow(caps.RuntimeMode, want) {
		logger.Printf("t3 bridge: WARNING token runtime-mode ceiling is %s, below the %s threads it dispatches and watches; sends into those threads fail with runtime_mode_escalation_denied and late replies fall back to the asker's Tincan inbox. Run `tincan t3 auth --full-access --config %s` and choose Full access on T3 Code's approval page.", caps.RuntimeMode, want, cfgPath)
	}
}

// t3ServiceRuntimeMode returns the --runtime-mode the installed service (the
// macOS LaunchAgent or the Linux systemd user unit) passes to tincan t3 serve,
// or serve's default (full-access).
func t3ServiceRuntimeMode(home string) string {
	if home != "" {
		for _, f := range []struct {
			path string
			re   *regexp.Regexp
		}{
			{filepath.Join(home, "Library", "LaunchAgents", t3ServiceLabel+".plist"), t3PlistRuntimeModeRE},
			{filepath.Join(home, ".config", "systemd", "user", "tincan-t3.service"), t3UnitRuntimeModeRE},
		} {
			raw, err := os.ReadFile(f.path)
			if err != nil {
				continue
			}
			if m := f.re.FindSubmatch(raw); m != nil {
				return string(m[1])
			}
		}
	}
	return "full-access"
}

var (
	t3PlistRuntimeModeRE = regexp.MustCompile(`<string>--runtime-mode</string>\s*<string>([a-z-]+)</string>`)
	t3UnitRuntimeModeRE  = regexp.MustCompile(`(?m)^ExecStart=.*\s'?--runtime-mode'?\s+'?([a-z-]+)'?`)
)

// t3ModeCeilingCheck builds the doctor's "t3 mode ceiling" check from the
// ceiling saved in t3-auth.json, the live one from orchestrator_capabilities,
// and the mode the bridge's threads run in. ok is false when there is nothing
// to report.
func t3ModeCeilingCheck(saved, live string, liveErr error, threadMode, cfgPath string) (check, bool) {
	const name = "t3 mode ceiling"
	ceiling, source := live, "live from T3 Code"
	if liveErr != nil || live == "" {
		ceiling, source = saved, "saved in t3-auth.json"
	}
	if ceiling == "" {
		if liveErr != nil {
			return check{Name: name, Status: "warn", Detail: fmt.Sprintf("could not read orchestrator_capabilities and t3-auth.json records no ceiling: %v", liveErr)}, true
		}
		return check{}, false
	}
	if saved == "" {
		source += "; t3-auth.json records none, `tincan t3 serve` saves it on start"
	} else if saved != ceiling {
		source += fmt.Sprintf("; t3-auth.json says %s", saved)
	}
	if threadMode == "" || threadMode == "inherit" {
		threadMode = "full-access"
	}
	if t3bridge.RuntimeModeBelow(ceiling, threadMode) {
		return check{
			Name:   name,
			Status: "warn",
			Detail: fmt.Sprintf("token ceiling %s (%s) is below %s, the mode dispatched and watched threads run in. The bridge cannot send into those threads (runtime_mode_escalation_denied); late replies fall back to the asker's Tincan inbox", ceiling, source, threadMode),
			Fix:    fmt.Sprintf("Run `tincan t3 auth --full-access --config %s` and choose Full access on T3 Code's approval page.", cfgPath),
		}, true
	}
	return check{Name: name, Status: "ok", Detail: fmt.Sprintf("%s (%s) covers %s threads", ceiling, source, threadMode)}, true
}
