# Review delivery across state changes

- Follow one event through stream startup, live delivery, disconnect and
  replay. Race a new event against catch-up. A cursor must not acknowledge
  an unseen event or silently cross a truncated history. Check poll and
  stream paths for the same lost range.
- Race a send with recovery, then enqueue a newer reply. Check that retry
  state identifies the relay, recipient and reply generation. An older
  completion must not suppress the newer reply or deliver twice.
- Queue a notice while the recipient has host access, then revoke it before
  polling or claiming. Recheck visibility on the read path, including
  cached task titles, deadlines and briefing fields.
- During bridge startup, replace the saved credentials while the capability
  request is pending. A late response must not overwrite newer credentials.
  For installer changes, compare unrelated provider entries before and
  after both normal setup and explicit replacement.

Identify the exact event order, affected client and broken guarantee. Check
the existing trust rules before reporting the same issue a second time.
