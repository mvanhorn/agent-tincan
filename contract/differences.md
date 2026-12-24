# Where the Blood client differs from Go on purpose

The suites in this folder hold everything else equal.

- When a call may have reached the relay but no answer came, Blood says so and
  names the request when there is one. Go prints its HTTP library's error.
- A received file that cannot be saved, or one to send that cannot be read, is
  reported with the system's reason in Blood's words.
- `search` passes on each result as the relay sent it. Go drops fields it does
  not know, so a newer relay shows more here.
- `--json` output passes on what the relay sent, so a newer relay's fields show
  there too.
- On a terminal every command leaves out characters that could drive it. Go
  does so for most.
- `ping` and `wait` try a lost pong again before the next look at the relay, not
  beside it.
- With the relay named by TINCAN_RELAY, Blood does not ask it for the key and
  addresses that find a moved relay, since it saves neither.
- A call that found no way to the relay on its whole schedule goes to Go, which
  tries once more, then searches the tailnet and words the error. Blood itself
  looks only at the addresses the relay named.
- `check_inbox` marks replies read after the app has the result, not before, so
  a reply is not lost when the app goes away in between. A mark that fails is
  reported on stderr, since the result is already out.
- Two looks at the inbox at once do not show the same reply twice, however the
  calls are written.
- A relay address that appears in the config while a session runs is used only
  if the config still names this agent and the relay there proves its key.
- An empty answer to a call that makes something (an ask, a reply, a task, a
  schedule, a room post) is not taken for a yes.
- `check_inbox` never hands over to Go once it has asked the relay, so two
  programs do not show one reply twice. It words a refusal itself.
- A session keeps its agent and relay. When its config is given to another, the
  tools that need Go are refused until the server is started again.
- A look at the inbox that is cancelled after it began to claim requests is
  still answered, with what it claimed. Its replies stay unread.
- A call the app cancels is answered in Blood's words, and says that something
  may already have been sent. Go prints its HTTP library's error.
- More than 256 calls at once, or a message over 64 MB, is refused. A session
  with Content-Length headers is Go's alone and has no such limit, nor one on
  how long Go may take.
- A file to send that was changed or replaced after the check stops the message
  even when its size is the same.
- Calls the relay may hold, such as looks at the inbox, run at most 60 at once,
  so that others always have room.
- A tool that needs Go gets an error when Go says nothing for two minutes, or
  ten when Go has the whole session.
- An app that leaves 64 MB of answers unread is taken for stuck, and its session
  ends.
- When the Go program behind a session's MCP events is lost, the next one numbers
  its events far higher, so an old cursor is answered as truncated.
- A look at the inbox with a request or reply that cannot be shown or marked
  read takes nothing.
- A command that began in Blood and goes to Go keeps its agent, relay and time
  limit, whatever the config says by then.
- A wake notice names only senders whose name could be an agent's.
