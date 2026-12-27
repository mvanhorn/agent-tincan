# Where Blood's relay differs from Go on purpose

The suites in contract/ hold everything else equal.

- Requests to the outside go through the `curl` program, which must be 7.54 or
  later. A failed one is reported in Blood's words, which name the host and what
  went wrong and never the URL. Go prints its HTTP library's error.
- No request follows a redirect. Go follows them for wake webhooks and AgentMail.
- A webhook on the tailnet goes to an address that was checked: every address of
  its name must be in Tailscale's ranges. Go looks at the name only.
- A URL whose host has characters outside ASCII is refused. Go turns the name
  into its ASCII form.
- A space or a character outside ASCII in the query of a URL is sent escaped. Go
  sends it as it is, which many servers refuse.
