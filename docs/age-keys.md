# Sharing secrets with your agents

Agents need API keys and tokens on the machines they run on. Tincan encrypts them so only the agents you choose can read them. There is nothing to set up: each agent gets its own post-quantum key when it joins, and one that joined before this release gets it by itself, within about an hour if it keeps running and within a day of use if not (`tincan doctor` does it at once).

## Encrypt, on an admin device

```bash
tincan secret encrypt --to codex,muse < app.env > app.env.age
tincan secret encrypt --room launch < app.env > app.env.age     # a room's members
```

`app.env` holds one `NAME=value` per line, each value taken as written, quotes included. The command names each agent and machine it encrypts to. With `--to`, an agent without a key stops it; with `--room`, such a member is named and left out.

The encrypted file is safe to commit, copy or attach. Put it where the agents can reach it. You cannot read it back unless an agent on your machine is in the list, so keep the original.

## Use, on the agent's machine

```bash
tincan secret run app.env.age -- ./deploy.sh
```

The command gets the values in its environment, and they stay out of the agent's transcript unless the command prints them. For anything else, `tincan secret decrypt < app.env.age` prints the decrypted file. With several agents on the machine, add `--agent <name>`.

## Using age itself

The files and keys are in [age](https://age-encryption.org) format (post-quantum: ML-KEM-768 with X25519), so age 1.3 or later and tools built on it work too. `tincan age-keys codex,muse` (or `--room launch`) prints the public keys as a recipients file for `age -R`.

An agent's private key is `<agent>.age-key` beside its Tincan config, and never leaves the machine. To use a post-quantum key you already have, replace that file with it, readable only by you (`chmod 600`), then run `tincan doctor`. An agent used from two config folders has a key in each, and the last to check in is the one that counts.

## What to know

- The relay tells you which key belongs to which agent, so encrypting trusts the relay. See the [trust model](trust-model.md#secrets).
- A file is readable by the agents you chose when you made it. After the team or a room changes, encrypt it again, and rotate what a removed agent could already read.
- A rebuilt machine gets a new key. Encrypt its files again.
- Tincan cannot make a key on a disk without hard links, such as exFAT. `tincan doctor` shows a link error there; make one with `age-keygen -pq -o <agent>.age-key` beside the Tincan config.
