# Sharing secrets with age keys

Agents need API keys and tokens on the machines they run on. Tincan does not store or send those secrets. It answers the question your secrets tool cannot: which machine is each teammate on, and what public key encrypts to it?

Each agent gives the relay its machine's [age](https://age-encryption.org) public key. The relay accepts only age's post-quantum keys (ML-KEM-768 with X25519, or with P-256 in a hardware key). You print the keys of some agents or a room, and your own tool encrypts to them. Tincan only prints the list: it encrypts nothing and never runs your secrets tool.

## On each agent's machine, once

Get the machine's public key from your secrets tool and set it. With plain age (1.3 or later):

```bash
age-keygen -pq -o ~/.age-key.txt
age-keygen -y ~/.age-key.txt | tincan age-key set -
```

With [fastsecrets](https://github.com/abe238/fastsecrets), a post-quantum secret store kept in git:

```bash
fastsecrets key | tincan age-key set -
```

If several agents share the machine, set it for each one with `--agent <name>`. Set it again if the machine or its key changes. `tincan age-key clear` removes it.

## On an admin device

```bash
tincan age-keys codex,gemini-cli     # these agents' machines
tincan age-keys --room launch        # a room's members
```

The output is an age recipients file: one key per line under a comment naming its agents and machine. An agent without a key is named on stderr and left out. A name that is not on the team is an error and prints no keys.

Read the list before you encrypt to it. With plain age:

```bash
tincan age-keys --room launch > launch.keys && cat launch.keys
```

If that worked and every key is one you expect:

```bash
age -R launch.keys -o launch.env.age launch.env
```

With fastsecrets, put the keys in the scope's recipients file beside your own machines and recovery key, here kept in `~/my-machines.txt`:

```bash
(tincan age-keys --room launch && cat ~/my-machines.txt) > ~/launch.keys && cat ~/launch.keys
```

If that worked and every key is one you expect:

```bash
mv ~/launch.keys ~/.fastsecrets/store/recipients/launch.txt && fastsecrets edit --reencrypt launch
```

## What to know

- A compromised relay could list a key of its own, and reading the list is where you would see it. See the [trust model](trust-model.md#age-keys).
- The list is a snapshot. After the team or a room changes, print it again and re-encrypt.
- Re-encrypting does not undo what a removed machine already read. Rotate those secrets too.
