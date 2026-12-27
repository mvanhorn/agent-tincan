# Where the Blood team commands and tools differ from Go on purpose

The suites in contract/ hold everything else equal.

- `search` passes on each result as the relay sent it. Go drops fields it does
  not know, so a newer relay shows more here.
