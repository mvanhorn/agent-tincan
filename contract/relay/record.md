# Relay recording format

A recording is what one relay was asked, what it saw of the outside world and
what it answered, together with a copy of the state it started from. It is
enough to run another relay through the same traffic with no network.

Only a relay built with `-tags tincan_record` records. Such a build has no
extra flag: it records from its first start. A normal build has none of this.

## Where it is

    <state-dir>/recordings/<start time, UTC>/
        recording.jsonl    one JSON object per line, in the order written
        state/             the state copy

Directories are mode 0700 and files 0600. Every start makes a new directory,
so an interrupted recording is started over by starting the relay again, and
a finished one is never overwritten. The relay deletes nothing.

A recording that ended says so in its last line (`end`). A file with no `end`
line was cut off, and its last line may be incomplete.

Recording stops, and the relay keeps running, when:

- all recordings in the state directory together reach 10 GiB
- less than 5 GiB is free on the disk
- a write or the state copy fails
- the recorder itself fails

If the copy cannot be made, or another relay answers on the state directory's
admin socket, nothing is recorded and the relay logs why.

## Lines

Every line has `type`. Times are RFC 3339 in UTC with fractions of a second.
Unless said otherwise, a missing field is empty, false or zero.

`recording` is always first.

| field | meaning |
| --- | --- |
| `format` | 1 |
| `version` | the relay's version |
| `at` | when the relay started; the state copy is from this moment |
| `flags` | relay flags by name, as text |
| `hidden_flags` | names of flags left out: directories, listen addresses and host names |

`secret` introduces a stand-in, before the first line that uses it.

| field | meaning |
| --- | --- |
| `stand_in` | the test value written wherever the secret was |
| `kind` | see the table of kinds |
| `stored` | the value the state copy holds for it, when the relay keeps only a hash and the copy has that hash |

`surface` is one place the relay serves.

| field | meaning |
| --- | --- |
| `name` | `tailnet`, `admin`, `phone` or `gateway` |
| `address` | the public base URL for `gateway`, the certificate name for `phone` |

`serving` has `urls`, the addresses the relay advertises, `hosts`, the names
it accepts in Host, and `self`, its own tailnet node.

`tailnet` is one distinct answer from Tailscale. It has `id`, and `answer`
with `node`, `peers`, `online`, `found` or `error`. A lookup that repeats an
earlier answer refers to the same `id`.

`lookup` is one question to Tailscale.

| field | meaning |
| --- | --- |
| `at` | when it was asked |
| `call` | `whois`, `node`, `peers` or `online` |
| `arg` | the address or node id asked about |
| `request` | the `n` of the request it was asked for, absent for timed work |
| `answer` | the `id` of the `tailnet` line |

`timed` is one start of work the relay does by the clock: `work` is `sweep`,
`attachments`, `email`, or `subscriptions`, and `at` is when it began. The
order of these lines is the order they began.

`request` is one HTTP request, written when it ends. `n` counts arrivals, so
order by `n` or `at`, not by line.

| field | meaning |
| --- | --- |
| `n` | arrival number, from 1 |
| `surface` | the surface it came in on |
| `at`, `end` | when it arrived and when its answer was complete |
| `from` | source address and port |
| `agent` | the agent the relay took it to be from, absent if none |
| `method`, `path` | `path` has no query; an unknown path is `/tincan-unlisted` |
| `query` | query fields, each a list |
| `headers` | request headers, each a list, `Host` included |
| `body` | see Bodies |
| `gone` | the caller hung up before the answer was complete |
| `status`, `answer_headers`, `answer` | the relay's answer |
| `hidden` | how many fields were left out of this line |

A gateway call has the agent its token belongs to in `agent`. The calls the
gateway then makes to the relay inside the same process are not separate
requests.

`send` is one HTTP request the relay made, written when it ends.

| field | meaning |
| --- | --- |
| `kind` | `webhook`, `email`, `push` or `callback` |
| `at`, `end` | when it started and when the answer or failure came |
| `method`, `url`, `headers`, `body` | what was sent |
| `status`, `answer_headers`, `answer` | what came back |
| `error` | instead of an answer: `timeout`, `canceled` or `failed` |
| `hidden` | how many fields were left out |

Each poll for email replies is `send` lines of kind `email` with method GET.

`stopping` has `at`, when the relay was told to stop.

`end` is last: `at`, `reason` (`stopped`, `size limit`, `disk reserve` or
`failed`), and `unlisted`, how many times each field name of the relay's own
was left out. Names are given only when they appear in the relay's source;
all others are counted together as `other`.

## Bodies

A body is one of:

| field | body |
| --- | --- |
| `json` | a JSON value |
| `events` | an event stream: a list of `event`, `id` and `json` |
| `form` | form fields, each a list |
| `text` | plain text from the relay itself |
| `base64` | an uploaded attachment, byte for byte |
| `opaque` | anything else: its `bytes` count, its content `type`, and `sha256` for a downloaded file |

Web pages, program downloads, encrypted push messages, and bodies that are
not the format they claim are `opaque`. `cut` is true for an answer over
4 MiB, which is recorded up to that point as `opaque`.

## What is written

A field is written only if its name is in the lists in
`internal/relay/record_fields.go`. There is one list each for JSON, query and
form fields, for headers, and for paths. A field in no list is left out:

- its value never reaches the file
- in JSON, `null` stands under the key `tincan_unlisted_1`, `_2` and so on
- the line's `hidden` counts it

So a new field is hidden until somebody adds it. Each listed field is either
plain or a secret of a named kind. A secret's value is replaced by its
stand-in. The same secret has the same stand-in everywhere, and it is also
replaced wherever it turns up inside a plain field, such as a message that
quotes a join code. Values under 8 characters are replaced only in their own
field.

The recording still holds private messages, attachments, email addresses,
machine names and logins. Treat it like the relay's database. A secret that
somebody typed into a message, and that the relay itself never handled, is
part of that message and is not found.

### Kinds of secret

| kind | what it is | how the state holds it |
| --- | --- | --- |
| `join-code` | invite and join codes | HMAC-SHA256 with the invite pepper, of the code in upper case, hex |
| `login-code` | gateway sign-in codes | SHA-256 of the code in upper case, hex |
| `auth-code`, `token` | OAuth codes, access and refresh tokens, bearer tokens | SHA-256, hex |
| `signing-secret`, `hmac-secret`, `mail-key`, `bearer` | wake and callback settings | in the clear |
| `url` | wake and callback addresses | in the clear |
| `push-endpoint`, `push-key`, `push-auth` | phone alert subscriptions | in the clear |
| `challenge` | a callback's proof, or a sign-in's PKCE challenge | in the clear |
| `verifier` | a sign-in's PKCE verifier | not held |
| `node-key` | Tailscale node keys | in the clear |
| `nonce` | one-time tokens on the phone page and in emails | not held |
| `relay-key` | the relay's own keys | its key files |
| `session`, `state`, `page` | session ids, OAuth state, page tokens | not held |

Stand-ins contain `tincan-test` where the format allows it. They pass the
same checks as the real value: a signing secret still decodes, a push key is
a real point on the curve, and a PKCE verifier matches its challenge. An
invalid signing secret keeps an invalid stand-in. Addresses become
`https://tincan-test-host-1.invalid/tincan-test-url-1`, or `192.0.2.1` in
place of the name when the original was a private or local address; both are
reserved and reach nothing. A push endpoint keeps its push service's name,
because the relay checks it, with a test path.

## The state copy

The relay takes it while starting: after the old process has stopped, before
the database is opened and before anything is listening. No request can fall
between the copy and the recording.

These files are copied, and no others: `relay.db`, `relay.db-wal`,
`invite-pepper`, `email-tag-key`, `push-vapid-key`, `relay.key`, `wake.json`,
`approval.json`, `failover.json`, `a2a.json`, and the files in
`attachments/`. The Tailscale directories, which hold node keys, are never
opened. The write-ahead log is folded into the copied `relay.db`.

In the copy, these are replaced by their stand-ins:

- in `wake.json`: addresses, bearer tokens, HMAC and signing secrets, mail keys
- in `relay.db`: callback addresses and signing secrets, push endpoints and
  keys, PKCE challenges, node keys of join requests

### Secrets that stay in the copy

| secret | why it must stay |
| --- | --- |
| `relay.key` | a relay with another key gives other answers to the hello check |
| `invite-pepper` | open invites are stored as hashes made with it |
| `email-tag-key` | tags in emails already sent are checked with it |
| `push-vapid-key` | the relay serves its public half |
| hashes of tokens and codes in `relay.db` | they decide who is signed in; the values behind them are random and not recoverable |
| messages, replies, tasks and attachments | they are the state |

Someone with the copy and a way onto the tailnet could pass for this relay to
its agents, or check a guess at an open invite code. Unused space inside the
copied `relay.db` may also still hold rows deleted before the copy was made,
because rebuilding the file would renumber rows the relay refers to.

The copy is protected the way the live state is: readable only by the account
that runs the relay, on the same disk. Keep it there. Do not put it in a
backup, a repository or a CI store. Delete `recordings/` as soon as the
replay no longer needs it, and at the latest when it is replaced, when relay
work stops, or after 14 days:

    rm -r <state-dir>/recordings

## Replaying

1. Copy `state/` to a new directory. Refuse to go on if any address in
   `wake.json` or in `gw_event_subscriptions.callback_url` is not under
   `.invalid` or `192.0.2.0/24`, or any push endpoint has no test path.
2. For each `secret` with `stored`, replace `stored` in the database with the
   same hash of the stand-in.
3. Start the relay on the copy with `flags`, a clock set to `recording.at`,
   and stand-ins for Tailscale and for every HTTP client. It resumes old
   wakes and schedules at once, so the stand-ins must be in place first.
4. Send each request at its `at`, from its `from`, on its `surface`. A
   request that was held is still open when later ones arrive. Hang up at
   `end` when it is `gone`.
5. Answer each lookup from the `lookup` line for the same request, call and
   argument, or else from the latest earlier one for that call and argument.
   Answer each send from the matching `send` line.
6. Start each piece of timed work at its `timed` line.
7. Stop the relay at `stopping`.

The relay makes up ids, codes and tokens, so a replay's differ from the
recording's. Line up each answer and each send with the recorded one: where
the recording has an id or a stand-in and the replay has something else, that
is what to put in later requests and answers. A stand-in the relay did not
make up is sent as it is.

`internal/cli/relay_record_test.go` does all of this in one process.
