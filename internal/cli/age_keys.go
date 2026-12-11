package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
)

// secretCmd is tincan secret: files only the agents they are for can read.
// The relay never sees one; the owner moves the file like any other.
func secretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Encrypt a secret so only the agents you choose can read it",
		Long: `Encrypt API keys and other secrets so only the agents you choose can read
them. Every agent has its own post-quantum key, made when it joins.

  tincan secret encrypt --to codex,muse < app.env > app.env.age   # an admin device
  tincan secret run app.env.age -- ./deploy.sh                    # the agent's machine

The encrypted file is safe to commit or copy. It is in age format, so age 1.3
or later reads it too.`,
	}
	cmd.AddCommand(secretEncryptCmd(), secretDecryptCmd(), secretRunCmd())
	return cmd
}

func secretEncryptCmd() *cobra.Command {
	var relayURL, socket, room string
	var to []string
	cmd := &cobra.Command{
		Use:   "encrypt --to <agent,agent,...> | --room <room>",
		Short: "Encrypt stdin for some agents or a room's members (admin devices only)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			list, err := teamAgeKeys(cmd, relayURL, socket, to, room)
			if err != nil {
				return err
			}
			// An agent asked for by name must be able to read the result.
			if room == "" && len(list.Missing) > 0 {
				return fmt.Errorf("cannot encrypt to %q: %s", list.Missing[0].Agent, strconv.Quote(list.Missing[0].Why))
			}
			if err := printMissing(cmd, list); err != nil {
				return err
			}
			if len(list.Keys) == 0 {
				return errors.New("no agent with a key to encrypt to")
			}
			if _, err := ageRecipients(list.Keys); err != nil {
				return err
			}
			var recipients []age.Recipient
			for _, k := range list.Keys {
				r, err := age.ParseHybridRecipient(k.Key)
				if err != nil {
					return err
				}
				recipients = append(recipients, r)
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Encrypting to %s @ %s\n", k.Agent, k.Node); err != nil {
					return err
				}
			}
			a := armor.NewWriter(cmd.OutOrStdout())
			w, err := age.Encrypt(a, recipients...)
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, cmd.InOrStdin()); err != nil {
				return err
			}
			if err := w.Close(); err != nil {
				return err
			}
			return a.Close()
		},
	}
	cmd.Flags().StringSliceVar(&to, "to", nil, "the agents that can read it")
	cmd.Flags().StringVar(&room, "room", "", "the members of this room")
	adminFlags(cmd, &relayURL, &socket)
	return cmd
}

func secretDecryptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "decrypt",
		Short: "Decrypt stdin with this agent's key",
		Long: `Decrypt stdin with this agent's key and print it. An agent should prefer
tincan secret run, which keeps the secret out of its transcript.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			plain, err := decryptSecret(cmd.InOrStdin())
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(plain)
			return err
		},
	}
}

func secretRunCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "run <file> -- <command> [args...]",
		Short: "Run a command with the NAME=value lines of an encrypted file in its environment",
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 1 || len(args) < 2 {
				return errors.New("usage: tincan secret run <file> -- <command> [args...]")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			f, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer f.Close()
			plain, err := decryptSecret(f)
			if err != nil {
				return err
			}
			env, err := envLines(string(plain))
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			c := exec.CommandContext(cmd.Context(), args[1], args[2:]...)
			c.Env = append(os.Environ(), env...)
			c.Stdin, c.Stdout, c.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
			err = c.Run()
			if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() > 0 {
				return &ExitError{Code: exit.ExitCode(), Silent: true}
			}
			return err
		},
	}
}

// decryptSecret decrypts r with the saved agent's key. It returns nothing
// from a file that is cut short or changed.
func decryptSecret(r io.Reader) ([]byte, error) {
	cfg, err := client.LoadConfig()
	if err != nil {
		return nil, err
	}
	if cfg.Agent == "" {
		return nil, errors.New("no agent is configured here: run tincan join first, or pick one with --agent")
	}
	path, err := client.AgeIdentityPath(client.ConfigPath(), cfg.Agent)
	if err != nil {
		return nil, err
	}
	id, err := client.LoadAgeIdentity(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s has no key on this machine yet: run tincan doctor", cfg.Agent)
	}
	if err != nil {
		return nil, err
	}
	b := bufio.NewReader(r)
	var src io.Reader = b
	if start, _ := b.Peek(len(armor.Header)); string(start) == armor.Header {
		src = armor.NewReader(b)
	}
	d, err := age.Decrypt(src, id)
	if _, ok := errors.AsType[*age.NoIdentityMatchError](err); ok {
		return nil, fmt.Errorf("this was not encrypted to %s on this machine: ask the owner to encrypt it again with tincan secret encrypt", cfg.Agent)
	}
	var plain []byte
	if err == nil {
		plain, err = io.ReadAll(d)
	}
	if err != nil {
		// age's error can quote its input, which may be the secret itself.
		return nil, errors.New("this is not a complete file from tincan secret encrypt")
	}
	return plain, nil
}

// envLines is the NAME=value lines of s. Blank lines and # comments are
// skipped, and a value is taken as written, quotes included. Errors give the
// line number only, since the line may be a secret.
func envLines(s string) ([]string, error) {
	var env []string
	n := 0
	for line := range strings.Lines(s) {
		n++
		line = strings.TrimRight(line, "\r\n")
		if t := strings.TrimSpace(line); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		name, _, ok := strings.Cut(line, "=")
		if !ok || name == "" || strings.ContainsAny(name, " \t") || strings.Contains(line, "\x00") {
			return nil, fmt.Errorf("line %d is not NAME=value", n)
		}
		env = append(env, line)
	}
	if len(env) == 0 {
		return nil, errors.New("no NAME=value lines")
	}
	return env, nil
}

// ageKeysCmd is tincan age-keys: the team's age public keys, as an age
// recipients file.
func ageKeysCmd() *cobra.Command {
	var relayURL, socket, room string
	cmd := &cobra.Command{
		Use:   "age-keys [agent,agent,...]",
		Short: "Print agents' age public keys as an age recipients file (admin devices only)",
		Long: `Print the age public keys of a list of agents, or of a room's members, as an
age recipients file: one key per line under a comment naming its agents and
machine. Use it with age -R, or use tincan secret encrypt, which needs no
other tool.

  tincan age-keys codex,gemini-cli
  tincan age-keys --room launch

An agent without a key is named on stderr and left out. A name that is not on
the team is an error and prints no keys.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var agents []string
			if len(args) == 1 {
				agents = strings.Split(args[0], ",")
			}
			list, err := teamAgeKeys(cmd, relayURL, socket, agents, room)
			if err != nil {
				return err
			}
			out, err := ageRecipients(list.Keys)
			if err != nil {
				return err
			}
			if err := printMissing(cmd, list); err != nil {
				return err
			}
			if out == "" {
				return errors.New("no age public keys to print")
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), out)
			return err
		},
	}
	cmd.Flags().StringVar(&room, "room", "", "the members of this room")
	adminFlags(cmd, &relayURL, &socket)
	return cmd
}

// teamAgeKeys asks the relay for the keys of agents or of room's members,
// and checks its answer. A name that is not on the team is an error.
func teamAgeKeys(cmd *cobra.Command, relayURL, socket string, names []string, room string) (client.AgeKeyList, error) {
	var none client.AgeKeyList
	var agents []string
	for _, a := range names {
		if a = strings.TrimSpace(a); a == "" {
			return none, errors.New("the list of agents has an empty name")
		}
		agents = append(agents, a)
	}
	if (room == "") == (len(agents) == 0) {
		return none, errors.New("name the agents, or a room with --room")
	}
	r, err := adminRelay(socket, relayURL)
	if err != nil {
		return none, err
	}
	list, err := client.AgeKeys(cmd.Context(), r, agents, room)
	if err != nil {
		return none, err
	}
	if len(list.Unknown) > 0 {
		return none, fmt.Errorf("not on the team: %q", list.Unknown)
	}
	return list, checkAgeKeyAnswer(list, agents)
}

// printMissing names on stderr the agents list has no key for.
func printMissing(cmd *cobra.Command, list client.AgeKeyList) error {
	for _, m := range list.Missing {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Left out: %q %q\n", m.Agent, m.Why); err != nil {
			return err
		}
	}
	return nil
}

// checkAgeKeyAnswer refuses a relay's answer that names an agent twice or,
// when agents were asked for by name, is not about exactly those.
func checkAgeKeyAnswer(list client.AgeKeyList, asked []string) error {
	seen := map[string]bool{}
	check := func(agent string) error {
		if agent == "" || seen[agent] || len(asked) > 0 && !slices.Contains(asked, agent) {
			return fmt.Errorf("unexpected answer from the relay for %q", agent)
		}
		seen[agent] = true
		return nil
	}
	for _, k := range list.Keys {
		if err := check(k.Agent); err != nil {
			return err
		}
	}
	for _, m := range list.Missing {
		if err := check(m.Agent); err != nil {
			return err
		}
		if m.Why == "" {
			return fmt.Errorf("the relay left out %q and did not say why", m.Agent)
		}
	}
	for _, a := range asked {
		if !seen[a] {
			return fmt.Errorf("the relay did not answer for %q", a)
		}
	}
	return nil
}

// ageRecipients renders keys as an age recipients file, each key once with
// the agents and machine that share it. It refuses a key or name that could
// put another line in the file.
func ageRecipients(keys []client.AgeKey) (string, error) {
	var order []string
	who := map[string][]string{}
	for _, k := range keys {
		if err := client.CheckAgeKey(k.Key); err != nil {
			return "", fmt.Errorf("the relay's key for %q: %w", k.Agent, err)
		}
		if k.Agent == "" || k.Node == "" {
			return "", errors.New("the relay listed a key without its agent or machine")
		}
		label := k.Agent + " @ " + k.Node
		if strings.ContainsFunc(label, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return "", fmt.Errorf("the relay sent an unprintable name: %q", label)
		}
		if who[k.Key] == nil {
			order = append(order, k.Key)
		}
		who[k.Key] = append(who[k.Key], label)
	}
	var b strings.Builder
	for _, key := range order {
		fmt.Fprintf(&b, "# %s\n%s\n", strings.Join(who[key], ", "), key)
	}
	return b.String(), nil
}
