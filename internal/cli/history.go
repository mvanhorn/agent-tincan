package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
	"github.com/mvanhorn/agent-tincan/internal/history"
)

// historyNow is the clock for history reads; tests pin it.
var historyNow = time.Now

// historyReader returns the reader for a source name. The live sources go
// through the Tincan Chrome extension's native host.
func historyReader(source string) (history.Reader, error) {
	src := history.Source(source)
	if r, ok := history.NewLiveReader(src, history.NewClient(), historyNow); ok {
		return r, nil
	}
	switch src {
	case history.SourceCodex:
		r := history.NewCodex()
		r.Now = historyNow
		return r, nil
	case history.SourceClaudeCode:
		r := history.NewClaudeCode()
		r.Now = historyNow
		return r, nil
	case history.SourceGrokCLI:
		r := history.NewGrokCLI()
		r.Now = historyNow
		return r, nil
	case history.SourceCursorCLI:
		r := history.NewCursorCLI()
		r.Now = historyNow
		return r, nil
	case history.SourceCursorIDE:
		r := history.NewCursorIDE()
		r.Now = historyNow
		return r, nil
	case history.SourceCopilotCLI:
		r := history.NewCopilotCLI()
		r.Now = historyNow
		return r, nil
	case history.SourceGeminiCLI:
		r := history.NewGeminiCLI()
		r.Now = historyNow
		return r, nil
	case history.SourceOpenCode:
		r := history.NewOpenCode()
		r.Now = historyNow
		return r, nil
	}
	return nil, fmt.Errorf("unknown history source %q (want %s)", source, history.SourceNames())
}

func historyCmd() *cobra.Command {
	var list, offset, days, maxConvs int
	var all, latest, asJSON, archived bool
	var search, id, imagesDir string
	cmd := &cobra.Command{
		Use:   "history <chatgpt|claude-ai|grok|gemini|copilot|codex|claude-code|grok-cli|cursor-cli|cursor-ide|copilot-cli|gemini-cli|opencode>",
		Short: "Read the owner's ChatGPT, claude.ai, Grok, Gemini, Copilot, Codex, Claude Code, Grok CLI, Cursor, Copilot CLI, Gemini CLI or OpenCode history",
		Long: "Read the owner's ChatGPT, claude.ai, Grok, Gemini, Copilot, Codex, Claude Code, Grok CLI, Cursor (cursor-cli, cursor-ide), Copilot CLI, Gemini CLI or OpenCode history. With no mode flag it shows the latest prompt the owner typed.\n" +
			"gemini and copilot are the web apps; gemini-cli and copilot-cli are the terminal CLIs on this machine.\n" +
			"Unattended runs (codex exec wakes, Claude Code SDK sessions, the wake runs of command-woken CLI teammates recorded in ~/.config/tincan/<name>.wake-sessions, OpenCode subagent tasks, and chats the chatgpt-web, claude-web, grok-web, gemini-web and copilot-web agents sent into) are left out unless --all is given.\n" +
			"chatgpt, claude-ai, grok, gemini and copilot are read live through the Tincan Chrome extension and the user's logged-in Chrome; run tincan history install once.\n" +
			"Copilot's chat list is read from copilot.com's sidebar in a background tab the extension opens, and has no dates.\n" +
			"Latest and search look back through the last 50 conversations, up to 30 days; --max and --days widen or narrow that\n" +
			"(ChatGPT, claude.ai, Grok, Gemini and Copilot read at most 100). When that window cut the answer short, a note says so on stderr.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			modes := 0
			if cmd.Flags().Changed("list") {
				modes++
			}
			for _, on := range []bool{latest, search != "", id != ""} {
				if on {
					modes++
				}
			}
			if modes > 1 {
				return errors.New("use only one of --list, --latest, --search, --id")
			}
			r, err := historyReader(args[0])
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("offset") || archived {
				if err := checkListPage(r.Source(), cmd.Flags().Changed("list"), list, offset); err != nil {
					return err
				}
			}
			window, err := windowFlags(cmd, days, maxConvs)
			if err != nil {
				return err
			}
			opts := history.Options{All: all, Window: window}
			var page history.Page
			if cmd.Flags().Changed("list") {
				if list <= 0 || list > 200 {
					return errors.New("--list must be between 1 and 200")
				}
				opts.Paged, opts.Offset, opts.Archived = cmd.Flags().Changed("offset"), offset, archived
				page, err = r.List(cmd.Context(), list, opts)
			} else {
				q := history.Query{Source: r.Source(), Mode: history.ModeLatest, WantImages: imagesDir != ""}
				switch {
				case search != "":
					q.Mode, q.Terms = history.ModeSearch, strings.Fields(search)
				case id != "":
					q.Mode, q.ConversationID = history.ModeConversation, id
				}
				if err := q.Validate(); err != nil {
					return err
				}
				page, err = r.Read(cmd.Context(), q, opts)
				if err == nil && imagesDir != "" {
					err = history.SaveImages(imagesDir, page.Conversations)
				}
			}
			if err != nil {
				return err
			}
			convs := page.Conversations
			if asJSON {
				if convs == nil {
					convs = []history.Conversation{}
				}
				if err := printJSON(cmd, convs); err != nil {
					return err
				}
			} else {
				printHistory(cmd, convs, cmd.Flags().Changed("list"))
			}
			if note := limitNote(page, r.Source(), cmd.Flags().Changed("list")); note != "" {
				cmd.PrintErrln(note)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&list, "list", 20, "list the N most recent conversations with their working directory")
	cmd.Flags().IntVar(&offset, "offset", 0, "with chatgpt --list, skip this many of the newest conversations")
	cmd.Flags().BoolVar(&archived, "archived", false, "with chatgpt --list, list the archived conversations instead")
	cmd.Flags().BoolVar(&all, "all", false, "include unattended runs (codex exec, Claude Code SDK, CLI wakes) and the web agents' chats")
	cmd.Flags().BoolVar(&latest, "latest", false, "show the latest prompt and its reply (default)")
	cmd.Flags().StringVar(&search, "search", "", "find recent conversations whose title or a prompt contains every word")
	cmd.Flags().StringVar(&id, "id", "", "show one conversation by id")
	cmd.Flags().IntVar(&days, "days", 0, "look back this many days (1-3650, default 30)")
	cmd.Flags().IntVar(&maxConvs, "max", 0, "look back through this many conversations for --latest and --search (1-200, default 50)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON (a bare array; a limit note goes to stderr)")
	cmd.Flags().StringVar(&imagesDir, "images-dir", "", "save the selected turn's images here (created 0700, files 0600)")
	cmd.AddCommand(historyInstallCmd(), historyNativeHostCmd(), historyServeCmd())
	return cmd
}

// checkListPage checks --offset and --archived: only ChatGPT's list takes
// them. One request reads at most MaxListCount conversations, so a larger
// --list next to them is refused: a caller stepping --offset by it would
// skip the rest unseen.
func checkListPage(source history.Source, listing bool, list, offset int) error {
	switch {
	case source != history.SourceChatGPT || !listing:
		return errors.New("--offset and --archived work only with chatgpt --list")
	case offset < 0 || offset > history.MaxListOffset:
		return fmt.Errorf("--offset must be between 0 and %d", history.MaxListOffset)
	case list > history.MaxListCount:
		return fmt.Errorf("--list must be between 1 and %d with --offset or --archived", history.MaxListCount)
	}
	return nil
}

// windowFlags is the owner window from --days and --max. Only flags that
// were given are set; each must be inside the bounds.
func windowFlags(cmd *cobra.Command, days, maxConvs int) (history.Window, error) {
	if cmd.Flags().Changed("days") && (days < history.MinWindowDays || days > history.MaxWindowDays) {
		return history.Window{}, fmt.Errorf("--days must be between %d and %d", history.MinWindowDays, history.MaxWindowDays)
	}
	if cmd.Flags().Changed("max") && (maxConvs < history.MinWindowMax || maxConvs > history.MaxWindowMax) {
		return history.Window{}, fmt.Errorf("--max must be between %d and %d", history.MinWindowMax, history.MaxWindowMax)
	}
	return history.WindowOf(days, maxConvs)
}

// limitNote is the stderr line for a page the window cut short, or "".
// It suggests --max only when a larger --max could read more.
func limitNote(page history.Page, source history.Source, listing bool) string {
	const prefix = "tincan history: results may be incomplete: "
	switch page.Limited {
	case history.LimitCount:
		if listing && source == history.SourceChatGPT {
			return fmt.Sprintf(prefix+"at most %d conversations are listed at a time (use --offset for older ones).", history.MaxListCount)
		}
		if listing {
			return fmt.Sprintf(prefix+"only the newest %d conversations could be listed.", history.MaxListCount)
		}
		n := page.Window.Max
		hint := "use --max to widen it"
		switch {
		case history.IsLiveSource(source) && n >= history.MaxListCount:
			hint = fmt.Sprintf("%s read at most %d", history.LiveSourcesLabel(), history.MaxListCount)
		case n >= history.MaxWindowMax:
			hint = fmt.Sprintf("%d is the most --max allows", history.MaxWindowMax)
		}
		return fmt.Sprintf(prefix+"only the last %d conversations were read (%s).", n, hint)
	case history.LimitAge:
		days := "1 day"
		if n := int(page.Window.MaxAge.Hours() / 24); n != 1 {
			days = fmt.Sprintf("%d days", n)
		}
		return fmt.Sprintf(prefix+"only conversations from the last %s were read (use --days to widen it).", days)
	}
	return ""
}

func historyInstallCmd() *cobra.Command {
	var extID, binary, extDir string
	var noService bool
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Register the native messaging host the Tincan Chrome extension talks to",
		Long: "Writes the Chrome native messaging host manifest for " + history.NativeHostName + " into this user's Chrome\n" +
			"NativeMessagingHosts directory (no admin rights), allowed only for the Tincan extension, pointing at a\n" +
			"wrapper that runs tincan history native-host. On Windows it also prints the registry entry to add.\n" +
			"It also writes the history service definition (a launchd agent on macOS, a systemd user unit on Linux)\n" +
			"that runs tincan history serve, and prints the command that starts it. It never starts it itself.\n" +
			"With --extension-dir (the unpacked extension folder; default ./extension when it is the Tincan extension),\n" +
			"the host reloads the extension whenever the files there change, so updates need no Reload click.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if extDir == "" {
				extDir = detectExtensionDir(extID)
			} else if abs, err := filepath.Abs(extDir); err == nil {
				extDir = abs
			}
			res, err := history.InstallNativeHost(history.InstallOptions{ExtensionID: extID, Binary: binary, ExtensionDir: extDir})
			if err != nil {
				return err
			}
			cmd.Printf("native host manifest: %s\n", res.ManifestPath)
			cmd.Printf("native host wrapper: %s\n", res.WrapperPath)
			if extDir != "" {
				cmd.Printf("unpacked extension: %s (the extension reloads itself when these files change)\n", extDir)
			}
			if res.Note != "" {
				cmd.Println(res.Note)
			}
			if noService {
				return nil
			}
			svc, err := history.InstallService(history.ServiceOptions{Binary: binary})
			if err != nil {
				cmd.Printf("history service: not written: %v\n", err)
				return nil
			}
			cmd.Printf("history service definition: %s (not started)\n", svc.Path)
			cmd.Printf("start it with:\n  %s\n", svc.Next)
			return nil
		},
	}
	cmd.Flags().StringVar(&extID, "extension-id", history.DefaultExtensionID, "Chrome extension id allowed to start the host")
	cmd.Flags().StringVar(&binary, "binary", "", "tincan binary the host and the service run (default: this executable)")
	cmd.Flags().BoolVar(&noService, "no-service", false, "do not write the history service definition")
	cmd.Flags().StringVar(&extDir, "extension-dir", "", "the unpacked extension folder to keep Chrome in sync with (default ./extension when it holds the Tincan extension)")
	return cmd
}

// detectExtensionDir returns ./extension, absolute, when its manifest key
// gives extID, so running install from a repo checkout wires up automatic
// reloads. Anything else returns "".
func detectExtensionDir(extID string) string {
	b, err := os.ReadFile(filepath.Join("extension", "manifest.json"))
	if err != nil {
		return ""
	}
	var m struct {
		Key string `json:"key"`
	}
	if json.Unmarshal(b, &m) != nil || m.Key == "" {
		return ""
	}
	if id, err := history.ExtensionIDFromKey(m.Key); err != nil || id != extID {
		return ""
	}
	abs, err := filepath.Abs("extension")
	if err != nil {
		return ""
	}
	return abs
}

// defaultHistoryConfig is the history agent's own client config:
// TINCAN_CONFIG when set, else ~/.config/tincan/history.json.
func defaultHistoryConfig() string {
	if os.Getenv("TINCAN_CONFIG") != "" {
		return client.ConfigPath()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return client.ConfigPath()
	}
	return filepath.Join(home, ".config", "tincan", "history.json")
}

func historyServeCmd() *cobra.Command {
	var configPath, allowPath, windowPath, codexBin string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the history agent: answer teammates' history questions over the relay",
		Long: "Long-polls the relay as the history agent and answers each request itself, in order:\n" +
			"  1. with an allowlist file of names, every agent in the request's relay-set chain must be listed, or the request is declined;\n" +
			"     with no file (or a * entry) any joined agent may ask;\n" +
			"  2. a tool-less codex exec call turns the question text (and only that) into a structured query,\n" +
			"     unless the request is already one (a \"query:\" first line and JSON), which is checked in Go and never reaches a model;\n" +
			"  3. the matching source is read (ChatGPT, claude.ai, Grok, Gemini and Copilot through the Tincan Chrome extension);\n" +
			"  4. the reply is filled in from a fixed template, with the images attached.\n" +
			"Retrieved chat content is never sent to an LLM. The allowlist file is reread for every request.\n" +
			"The owner's window file ({\"days\": N, \"max\": N}) sets how far back lookups go and is also reread for every request;\n" +
			"no file means the last 50 conversations, up to 30 days, and a file that is not valid fails every request until it is fixed.\n" +
			"Normally started by the service definition tincan history install writes. See docs/adapters/history.md.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer useServiceLog()()
			if configPath == "" {
				configPath = defaultHistoryConfig()
			}
			configPath = expandHome(configPath)
			cfg, err := client.LoadConfigFrom(configPath)
			if err != nil {
				return fmt.Errorf("history config %s: %w", configPath, err)
			}
			if cfg.Relay == "" {
				return fmt.Errorf("no relay configured in %s: run TINCAN_CONFIG=%s tincan join <code> --relay http://tincan-relay", configPath, configPath)
			}
			if cfg.Agent != "" && cfg.Agent != "history" {
				return wrongHistoryAgent(configPath+" is joined as", cfg.Agent)
			}
			// An install from before the Chrome Web Store listing allows only
			// the unpacked extension; add the store build so it works the
			// moment it is installed.
			if home, err := os.UserHomeDir(); err == nil {
				if changed, err := history.EnsureStoreOrigin(runtime.GOOS, home); err != nil {
					log.Printf("history: could not add the store extension to the native host manifest: %v", err)
				} else if changed {
					log.Printf("history: the native host now also accepts the Chrome Web Store build")
				}
			}
			if allowPath == "" {
				allowPath = history.DefaultAllowlistPath()
			}
			allowed, err := history.LoadAllowlist(allowPath)
			if err != nil {
				return fmt.Errorf("history allowlist: %w", err)
			}
			if windowPath == "" {
				windowPath = history.DefaultWindowPath()
			}
			windowPath = expandHome(windowPath)
			// The service's own config file, not ConfigPath(), is where the
			// relay key and a moved relay's address are saved.
			r, err := client.NewRelayForFile(cfg, configPath)
			if err != nil {
				return err
			}
			readers := map[history.Source]history.Reader{}
			for _, src := range history.Sources {
				rd, err := historyReader(string(src))
				if err != nil {
					return err
				}
				readers[src] = rd
			}
			ext := history.NewCodexExtractor()
			ext.Binary = codexBin
			svc := &history.Service{
				Relay:      r,
				Extractor:  ext,
				Readers:    readers,
				Allowlist:  history.FileAllowlist(allowPath),
				WindowFile: windowPath,
				Log:        cmd.ErrOrStderr(),
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if client.NeedsRelayInfo(cfg) {
				// Nothing else runs as this agent, so the service learns the
				// relay key itself; without it a moved relay is never found.
				learnRelayKeyWithin(ctx, r)
			}
			// The relay, not the config file, says who this machine is. Serving
			// as any other agent would poll and claim that agent's inbox.
			me, err := r.WhoAmI(ctx)
			if err != nil {
				return fmt.Errorf("history serve: could not confirm this agent's identity with the relay: %w", client.RejoinHint(err, cfg.Relay))
			}
			if me.Name != "history" {
				return wrongHistoryAgent("the relay knows the machine using "+configPath+" as", me.Name)
			}
			cmd.PrintErrf("%stincan history: serving as %s on %s (%s)\n", serviceStamp(), me.Name, cfg.Relay, history.DescribeAllowlist(allowPath, allowed))
			w, werr := history.LoadWindow(windowPath)
			cmd.PrintErrf("%stincan history: %s\n", serviceStamp(), history.DescribeWindow(windowPath, w, werr))
			err = svc.Run(ctx)
			if ctx.Err() != nil {
				cmd.PrintErrf("%stincan history: stopped\n", serviceStamp())
				return nil
			}
			return err
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "the history agent's client config (default: $TINCAN_CONFIG, else ~/.config/tincan/history.json)")
	cmd.Flags().StringVar(&allowPath, "allowlist", "", "file of agents allowed to read history, one per line (default: ~/.config/tincan/history-allow.txt; missing or * means every joined agent)")
	cmd.Flags().StringVar(&windowPath, "window-file", "", `the owner's lookup window, {"days": N, "max": N} (default: ~/.config/tincan/history-window.json; missing means 30 days and 50 conversations)`)
	cmd.Flags().StringVar(&codexBin, "codex", "codex", "codex binary used for the tool-less query step")
	return cmd
}

// wrongHistoryAgent is the refusal when history serve would run as another
// agent and so poll and claim that agent's requests.
func wrongHistoryAgent(who, agent string) error {
	return fmt.Errorf("history serve refuses to run: %s %q, not \"history\", so it would claim that agent's requests. "+
		"Point --config (or TINCAN_CONFIG) at the history agent's own config, normally ~/.config/tincan/history.json "+
		"(join it with TINCAN_CONFIG=~/.config/tincan/history.json tincan join <code> --relay <relay url>)", who, agent)
}

func historyNativeHostCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "native-host",
		Short:  "The native messaging host Chrome starts for the Tincan extension (not run by hand)",
		Hidden: true,
		// Chrome passes the extension origin (and on Windows a
		// --parent-window flag); none of it is a tincan flag, and stdout
		// belongs to the native messaging protocol.
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			defer useServiceLog()()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			origin := ""
			for _, a := range os.Args {
				if strings.HasPrefix(a, "chrome-extension://") {
					origin = a
				}
			}
			host := &history.NativeHost{
				Origin:       origin,
				SocketPath:   history.DefaultSocketPath(),
				In:           os.Stdin,
				Out:          os.Stdout,
				ExtensionDir: os.Getenv(history.ExtensionDirEnv),
				Log:          os.Stderr,
			}
			return host.Run(ctx)
		},
	}
}

func printHistory(cmd *cobra.Command, convs []history.Conversation, listing bool) {
	if len(convs) == 0 {
		cmd.Println("Nothing found.")
		return
	}
	for i, c := range convs {
		if listing {
			cwd := client.TerminalSafe(c.Cwd)
			if cwd == "" {
				cwd = "-"
			}
			flag := ""
			if c.Automated {
				flag = "  [" + client.TerminalSafe(c.Originator) + "]"
			}
			when := "-               "
			if !c.UpdatedAt.IsZero() {
				when = c.UpdatedAt.Local().Format("2006-01-02 15:04")
			}
			cmd.Printf("%s  %s  %s  %s%s\n", when, client.TerminalSafe(c.ID), cwd, oneLine(c.Title), flag)
			continue
		}
		if i > 0 {
			cmd.Println()
		}
		// Titles, paths and messages come from chats and agent sessions,
		// so they hold model output and page text from anywhere.
		var b strings.Builder
		fmt.Fprintf(&b, "%s  %s  %s\n", c.Source, c.ID, c.Title)
		if c.Cwd != "" {
			fmt.Fprintf(&b, "cwd: %s\n", c.Cwd)
		}
		if c.Automated {
			fmt.Fprintf(&b, "originator: %s (unattended)\n", c.Originator)
		}
		for _, m := range c.Messages {
			ts := ""
			if !m.Time.IsZero() {
				ts = " " + m.Time.Local().Format("2006-01-02 15:04")
			}
			fmt.Fprintf(&b, "[%s%s] %s\n", m.Role, ts, m.Text)
			for _, im := range m.Images {
				fmt.Fprintf(&b, "  image: %s (%s, %d bytes)\n", im.Path, im.MIME, im.Size)
			}
		}
		cmd.Print(forTerminal(cmd.OutOrStdout(), b.String()))
	}
}
