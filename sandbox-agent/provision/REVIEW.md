# Provision Review

- **What measures the box's own traffic also sees the pool calling it.** The
  pool's check-in, its status wait and the reads a status change wakes cross
  the box's interfaces, a few KiB at a time. A count of what the box received
  (a step's progress, `received`) moves only past a floor above that traffic
  (`receivedFloor`), and reports what it held at that move: counted raw, a hung
  download shows as receiving, and each publish the pool's traffic caused
  wakes the pool to make more of it.
- **A step's stdout is a pipe the agent reads, not the log file.** A
  process a step leaves running inherits it: it does not hold the step up,
  and its lines stay its step's (`commandOutput` pins each command's streams),
  but it is sent SIGPIPE on its next write once the agent exits (a restart,
  an upgrade). A feature step that starts a daemon sends the daemon's output
  to a file or `/dev/null`, as `node`'s profile sends its store refresh.
  And a change to `commandOutput` keeps a stream's lines its own step's: the
  log's current step is whichever runs now, which a script must not be able
  to write as (ADR 26-11-25-752 §1).
- **Reading a log reads its tail, never the whole of it.** A run's log grows
  without bound until the next run rotates it, and one written before lines
  were stamped never was: `LogReader` seeks to the tail's window
  (`tailFrom`) and reads in chunks, a request's memory bounded by its tail.
  A read of one run's lines (`Run`) is the exception: they can be anywhere in
  the file, so it reads the whole of it, still in chunks, still keeping only
  its tail. A tail's window was once taken before the run filter, and
  `--run` found nothing of a run the log held. Every line (tail 0) is merged as it is read, never
  collected first; a tail is capped at `provisionspec.MaxLogTail`; and one
  follow poll reads a bounded piece of each log. Each was once unbounded.
- **A change to `RedactLine` keeps redacting every URL shape it did before.**
  Add the new shapes to `TestRedactLine`'s table beside the old ones, never
  in place of them. Splitting the fragment off first once stopped a query
  inside a hash route (`#/cb?code=…`) from being redacted, which the version
  before had caught.
- **A goroutine serving a stream has no recover: a panic there stops the
  agent,** and every terminal and exec it serves with it. Cleanup that walks
  a slice filled in a loop walks only what was filled (`readAll` appends
  its sources as it opens them); a `defer` over a pre-sized slice once read
  a nil entry when an earlier log failed to open.
- **A feature with `adopt` marks `install: true` only on the step that
  installs the tool.** A record of any such step means the feature's copy is
  ours, and `adopt` is not checked again. Install what that step itself needs
  from inside it, under `apt: true`. A separate `unzip` step marked
  `install: true` once recorded Go as ours before Go was downloaded, so a
  later run would have replaced a Go the user installed after that failure.
