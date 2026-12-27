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

Directories are mode 0700 and files 0600. The relay logs
`recording this relay's traffic in <directory>` once the copy is made.

### When it stops

Recording stops, and the relay keeps running, when:

- everything under `recordings/` together would pass 2 GiB
- less than 5 GiB would be left free on the disk
- a write fails
- the disk falls behind: more than 64 MiB wait to be written
- there are more than 32 MiB of secrets to look for
- the recorder itself fails

A request never waits for the recorder. The relay's own goroutines hand over
what they saw, and one goroutine redacts and writes it. What waits is in
memory only. A relay that is stopping gives the disk 5 seconds for the rest,
then logs `the recording is cut short` and ends.

The log then says `recording stopped (<reason>: <detail>); the relay keeps
running`. Recording does not resume until the relay is started again.

If the state copy fails or is incomplete, if there is no room for it, or if
another relay answers on the state directory's admin socket, nothing is
recorded. The same goes for a relay that is told to stop during the copy.
What was copied is deleted, the log says `recording is off, and the relay
runs without it: <why>`, and the relay starts as usual.

### A restart

A recording covers one run of the relay and is never continued. Each start,
planned or after a crash, copies the state again and begins a new recording
in a new directory, so a period that must be unbroken counts from the last
start. The earlier recording is left as it is:

- after an ordinary stop it ends with an `end` line
- after a crash or a kill it has none, its last line may be incomplete, and
  what was still open or waiting to be written is missing

An earlier recording can still be replayed up to where it ends. The relay
never deletes one. All of them count toward the 2 GiB, so a relay that keeps
restarting runs out of room for recordings and keeps serving. Delete the ones
that are not needed by hand.

The exception is a directory whose name ends in
`.partial`: its state copy was cut short by a kill, and until a copy is
finished its `relay.db` holds secrets as they are. The next start that
records deletes it. If no such start follows, delete it by hand.

### Why 2 GiB

The scripted run in `internal/cli/relay_record_test.go` writes 1.8 KB per
request. That is everything around a request too: Tailscale lookups, sends
and timed work. A poll that finds nothing is about 0.7 KB. Three things
are counted apart: an attachment takes four thirds of its size, the clock's
own lines take 1.2 MB a day, and each start adds a copy of the state.

An agent that is always listening polls every 20 to 25 seconds, up to 4,320
times a day. Ten of them for seven days are 300,000 requests, or 550 MB. The
limit is close to four times that, 1.2 million requests, which leaves room
for the state copy, attachments and a start-over. The size of a real relay's
traffic was not measured, so look at the directory after the first day.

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
| `length` | the body length the caller announced, when the relay did not read that far |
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
| `status`, `answer_headers`, `answer` | what came back; of the body, only what the relay read |
| `error` | the send failed: `timeout`, `canceled` or `failed`; with a `status`, while the body was read |
| `detail` | what the failure said, with secrets replaced |
| `hidden` | how many fields were left out |

A send the relay follows a redirect with is a `send` line of its own.
`end` is when the relay was done with the answer. For a body it did not want,
such as a push service's, there is no `answer`. When the relay stops reading
in the middle of a JSON body, the part it read is `opaque`.

Each poll for email replies is `send` lines of kind `email` with method GET.

`stopping` has `at`, when the relay was told to stop.

`end` is last: `at` and `reason` (`stopped`, `size limit`, `disk reserve`,
`queue full` or `failed`).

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
not the format they claim are `opaque`. So is plain text that another server
answers a send with. `cut` is true for a relay's answer over 4 MiB and for an
answer to a send over 8 MiB, the most the relay reads of one. Such a body is
`opaque`.

## What is written

A field is written only if its name is in the lists in
`internal/relay/record_fields.go`. There is one list each for JSON, query and
form fields, for headers, and for paths. A field in no list is left out:

- its value never reaches the file
- in JSON, `null` stands under the key `tincan_unlisted_1`, `_2` and so on
- the line's `hidden` counts it

Headers about the connection, such as `Connection` and `Content-Length`, are
left out without being counted.

So a new field is hidden until somebody adds it. Each listed field is either
plain or a secret of a named kind, with three exceptions: a tool's schema is
written as its `sha256`, `taskPushNotificationConfig` as an empty object, and
the signature on a send as `tincan-test-signature`. A secret's value is
replaced by its stand-in. The same secret has the same stand-in everywhere,
and it is also replaced wherever it turns up inside a plain field, such as a
message that quotes a join code. Values under 8 characters are replaced only
in their own field.

What the relay keeps out of its own logs when a webhook repeats it is kept
out here too, by the same code: an address and its parts, bearer and signing
keys, a signing key without its prefix or decoded, and the signature just
sent. Where a send is redirected to counts as an address.

Anyone can reach the public gateway, so values that come through it, and
one-time values, are remembered only up to 20,000 of them and 16 MiB. The one
not used for longest is forgotten, and gets a new stand-in if it comes again.
Such a value over 4 KiB is written as `tincan-test-<kind>-too-long`. A text
made so that searching it would take too long is written as
`tincan-unlisted`.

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
| `pkce-challenge` | a sign-in's PKCE challenge | in the clear |
| `challenge` | what a callback must echo to prove itself | not held |
| `email-tag` | the tag that lets an email answer a request | not held, made with `email-tag-key` |
| `verifier` | a sign-in's PKCE verifier | not held |
| `node-key` | Tailscale node keys | in the clear |
| `nonce` | one-time tokens on the phone page and in emails | not held |
| `relay-key` | the relay's own keys | its key files |
| `session`, `state`, `page` | session ids, OAuth state, page tokens | not held |

Stand-ins contain `tincan-test` where the format allows it. They pass the
same checks as the real value: a signing secret still decodes, a push key is
a real point on the curve, and a PKCE verifier matches its challenge. An
invalid signing secret keeps an invalid stand-in. Addresses become
`https://tincan-test-host-1.invalid/tincan-test-url-000001`, or `192.0.2.1` in
place of the name when the original was an IP address or `localhost`; both are
reserved and reach nothing. A push endpoint keeps its push service's name,
because the relay checks it, with a test path.

## The state copy

The relay takes it while starting: after the old process has stopped, before
the database is opened and before anything is listening. No request can fall
between the copy and the recording. A state directory no relay has run on yet
has no `relay.key`, so start a relay on it once first.

These files are copied, and no others: `relay.db`, `relay.db-wal`,
`invite-pepper`, `email-tag-key`, `push-vapid-key`, `relay.key`, `wake.json`,
`approval.json`, `failover.json`, `a2a.json`, and the files in
`attachments/`. The Tailscale directories, which hold node keys, are never
opened.

After a crash the newest rows are only in the write-ahead log,
`relay.db-wal`. It is copied with the database and folded into the copy,
which is then checked and is one file. The live files are only read.

In the copy, these are replaced by their stand-ins:

- in `wake.json`: addresses, bearer tokens, HMAC and signing secrets, mail keys
- in `relay.db`: callback addresses and signing secrets, push endpoints and
  keys, PKCE challenges, node keys and matching codes of join requests, and
  sign-in redirect addresses that have a query

`wake.json` is written with the stand-ins in it, never as it was. The matching
code of a join request is no credential, but the recording has a stand-in for
it, and the two must agree. Invite codes from before the relay stored them as
hashes are deleted, as the relay itself does when it opens the database.

### Secrets that stay in the copy

| secret | why it must stay |
| --- | --- |
| `relay.key` | a relay with another key gives other answers to the hello check |
| `invite-pepper` | open invites are stored as hashes made with it |
| `email-tag-key` | tags in emails already sent are checked with it |
| `push-vapid-key` | the relay serves its public half |
| hashes of tokens and codes in `relay.db` | they decide who is signed in; the values behind them are random and not recoverable |
| messages, replies, tasks and attachments | they are the state |
| names, logins, machine names and addresses, email addresses | they are the state |
| host names of wake addresses in the audit log | the log is chained by hashes, so changing it would break the chain |
| subscription and client ids, sign-in redirect addresses without a query | the recording has them as they are |

Someone with the copy and a way onto the tailnet could pass for this relay to
its agents, or check a guess at an open invite code.

Deleted rows can outlive their deletion inside a database file. In the copy
they are cleared from every table where something is replaced, from the
invites, and from all free pages. In other tables, a page still in use can
hold parts of rows deleted earlier, such as an old message.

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
   Keep the redirect and timeout rules of the clients they replace.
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
make up is sent as it is. Accept a new value only in the fields and places
where the relay makes one, and only in the shape it gives it; everything else
must be the same, words in messages included. A tag in an email sent before
the recording began is made again from `email-tag-key`, the request, the agent
and the round.

Check each signature on a send with the stand-in for its key: webhook and
callback signatures with the key set for that address, a push token with
`push-vapid-key`. Report headers the recording does not have. A header that is
in no list is only counted in `hidden`.

A recording that was cut off replays to its last line. Requests are numbered
as they arrive and written as they end, so the first missing number, or the
newest request, tells from when on something may be missing. Differences after
that moment are not certain.

Rows written at the same moment may come in another order, which also changes
the hashes that chain the audit log. Check that chain by itself.

Program downloads and relay upgrades are not replayed: they need files and a
network the recording does not have. A relay upgrade during a recording also
replaces the recording build, so do not run one.

`internal/cli/relay_replay_test.go` does all of this in one process. To
replay a recording:

    TINCAN_RECORDING=<directory> go test -tags tincan_record ./internal/cli -run TestReplayRecording -v
