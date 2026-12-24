# Where the Blood client differs from Go on purpose

The suites in this folder hold everything else equal.

- When a call may have reached the relay but no answer came, Blood says so and
  names the request when there is one. Go prints its HTTP library's error.
- A received file that cannot be saved, or one to send that cannot be read, is
  reported with the system's reason in Blood's words.
- `search` passes on each result as the relay sent it. Go drops fields it does
  not know, so a newer relay shows more here.
