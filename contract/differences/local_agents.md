# Where the Blood local agents differ from Go on purpose

The suites in contract/ hold everything else equal.

- A Bear search ignores case for 20 rare capitals that Unicode 18 added. Go
  1.27 does not know them yet. contract/sqlite_contract.py lists them.
