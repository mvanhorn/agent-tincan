package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/mvanhorn/agent-tincan/internal/client"
)

// ageKeyCmd is tincan age-key: this agent's machine's age public key.
func ageKeyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "age-key",
		Short: "Give the relay this machine's post-quantum age public key, so the owner can encrypt secrets to it",
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "set <public key | ->",
		Short: "Set this agent's age public key; - reads it from stdin",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			key := args[0]
			if key == "-" {
				b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64<<10))
				if err != nil {
					return err
				}
				key = string(b)
			}
			key = strings.TrimSpace(key)
			// Checked here too, so a private key pasted by mistake never
			// leaves this machine.
			if err := client.CheckAgeKey(key); err != nil {
				return err
			}
			r, _, err := connect()
			if err != nil {
				return err
			}
			if err := client.SetAgeKey(cmd.Context(), r, key); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Set this machine's age public key.")
			return nil
		},
	}, &cobra.Command{
		Use:   "clear",
		Short: "Remove this agent's age public key from the relay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, _, err := connect()
			if err != nil {
				return err
			}
			if err := client.ClearAgeKey(cmd.Context(), r); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "The relay has no age public key for this agent.")
			return nil
		},
	})
	return cmd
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
machine. Use it with age -R or any tool that takes age recipients.

  tincan age-keys codex,gemini-cli
  tincan age-keys --room launch

Each agent sets its machine's key once with tincan age-key set. An agent
without one is named on stderr and left out. A name that is not on the team
is an error and prints no keys. Tincan only prints the list: read the keys
before you encrypt to them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var agents []string
			if len(args) == 1 {
				for a := range strings.SplitSeq(args[0], ",") {
					if a = strings.TrimSpace(a); a == "" {
						return errors.New("the list of agents has an empty name")
					}
					agents = append(agents, a)
				}
			}
			if (room == "") == (len(agents) == 0) {
				return errors.New("name the agents, or a room with --room")
			}
			r, err := adminRelay(socket, relayURL)
			if err != nil {
				return err
			}
			list, err := client.AgeKeys(cmd.Context(), r, agents, room)
			if err != nil {
				return err
			}
			if len(list.Unknown) > 0 {
				return fmt.Errorf("not on the team: %q", list.Unknown)
			}
			if err := checkAgeKeyAnswer(list, agents); err != nil {
				return err
			}
			out, err := ageRecipients(list.Keys)
			if err != nil {
				return err
			}
			for _, m := range list.Missing {
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Left out: %q %q\n", m.Agent, m.Why); err != nil {
					return err
				}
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
