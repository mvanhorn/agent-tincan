# Where Blood's setup and services differ from Go on purpose

The suites in contract/ hold everything else equal.

- A folder or service file that cannot be written is reported with its path and
  the system's reason in Blood's words, not with the name of the system call.
- `services refresh` says "not a property list of names and values" of a plist
  that holds something else, where Go prints its JSON library's error.
