# Where Blood's relay differs from Go on purpose

The suites in contract/ hold everything else equal.

- Requests to the outside go through the `curl` program, which must be 7.59 or
  later. A failed one is reported in Blood's words, which name the host and what
  went wrong and never the URL. Go prints its HTTP library's error.
- No request follows a redirect. Go follows them for wake webhooks and AgentMail.
- A webhook on the tailnet goes to an address that was checked: every address of
  its name must be in Tailscale's ranges. Go looks at the name only.
- When the first address of a callback's host does not answer, the next one gets
  a part of the time. Go waits for the first until the time is up. Web push and
  wake webhooks share the time in Go too.
- A URL whose host has characters outside ASCII is refused. Go turns the name
  into its ASCII form, also in `NO_PROXY`.
- A space or a character outside ASCII in the query of a URL is sent escaped. Go
  sends it as it is, which many servers refuse.
