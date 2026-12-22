# endpoint — review rules

## iroh connections

- **A stream to a peer is opened through `acquire` and given back through
  `release`** (the `irohStream` a round tripper's dial returns does it on
  close). An iroh connection is shared by every caller to its peer, and the
  peer grants it about 100 concurrent streams; `acquire` keeps within
  `irohStreamsPerConn` by dialing another connection only because it counts
  every stream it handed out. A stream opened on a connection directly — as
  `presentCertificate` does on a connection not yet shared — is invisible to
  that count, and enough of them starve every other caller.
- **Bound every dial and every stream open.** An iroh call waits on its
  context alone, and net/http dials on a context nothing cancels: a connect
  with no bound held every request to its peer for good (#1275, #244), and a
  stream open past the peer's limit waits rather than fails.
- **A shared dial is not any one caller's.** It runs on the endpoint's
  context, and each caller waits for it only as long as its own context
  allows; tying it to the caller that happened to start it ends it for
  everyone waiting when that one gives up.

## Autolaunch probes

- **In `waitReady`, a probe that ran out its own timeout reached a live
  server; only a refused connection or a missing socket or pipe
  (`ListenerGone`) means it is gone.** It once counted every probe error
  toward "stopped while starting", and on a host at load 116 three slow
  `/healthz` answers in a row ended the wait of a server busy upgrading its
  pools (#1298); the earlier fix, a short run of failures before giving up,
  was the same mistake.
- **A probe that timed out against a listener is a busy server, not an
  absent one** (`errProbeUnanswered`). A listener is an accepted connection,
  a named pipe whose dial waited (a missing pipe fails at once), or a unix
  connect refused with EAGAIN (a full accept backlog, Linux). Reading it as
  absent launched a second server, which shut the busy one down (#1308).
  `isProbeConnectionError` is false for it, so a caller that does not handle
  it gives up rather than launching.
- **To the probes that decide whether to launch, a TCP dial that timed out
  is not a listener.** Windows refuses a closed loopback port only after about
  two seconds, past the probe timeout; do not widen `errProbeUnanswered` to
  every timeout, or every cold start there stalls. (Inside `waitReady` the
  server is already known to be there, so such a timeout keeps the wait going,
  as above.)
- **Every wait that decides whether to launch ends on the server's answer,
  and that answer is judged for its version** (`probeSettled`). A busy server
  says nothing about its version until it answers; returning once it is ready
  kept an older server the CLI should have replaced. The waits after a launch
  and in `replaceOlderServer` have nothing to judge, and drop it.
- **A wait under the launch lock ends the call** unless the server it found
  is older. Falling through to the launch after waiting out a server that
  appeared started a second one beside it.

- **A server that stopped answering has not exited.** `replaceOlderServer`
  returns once the listener is gone, and the server then drains providers and
  VMs for up to its stop grace with its executable still loaded. Anything in
  the switch-over gap (`Command.Install`) must not need the old process gone:
  on Windows a loaded image can be renamed but not replaced or deleted, which is
  why `serverstage.Install` moves a changed file aside. The first version
  renamed over it, and every upgrade would have lost the LSP exemption.

## Launch lock

- **Never wait on the launch lock in a blocking call.** A blocking `flock` or
  `LockFileEx` cannot be canceled, and a CLI stuck partway through a launch
  froze every later command on the machine with no word of why (#1790). Poll
  `filelock.TryAcquire` until ctx or `lockTimeout` ends it.
- **`lockTimeout`'s default outlasts every wait a holder makes under the
  lock.** It is their sum plus a download margin. A new wait under the lock,
  or a longer timeout, goes into it too, or the second of two concurrent first
  runs is told to kill a holder doing its job.
- **Never treat the lock wait's progress phase as one-shot.** A consumer of
  `OnProgress` must not close a channel on it, nor expect exactly one unless
  the holder wrote its record before the wait began and neither lets go nor
  exits during it. The wait reports again whenever its description of the
  holder changes, and that changes under one holder: `filelock.TryAcquire`
  locks before it writes the record and `filelock.Lock.Release` clears it
  before it unlocks, so a poll in either gap reports an unnamed holder, and a
  record whose pid exited or was reused stops being trusted. A test that
  closed a channel on the phase panicked (#2019).

## The systemd user unit

- **Never spell a forwarded value out on `systemd-run`'s command line.**
  `systemdRunArgs` names each variable (`--setenv=NAME`), and the launch puts
  the value in `systemd-run`'s own environment, where it copies it from. Any
  local user can read `/proc/<pid>/cmdline`, and `LaunchOptions.Env` carries
  secrets: an encryption provider's token, an OTLP collector's headers. An
  empty value is the one written out (`NAME=`), because `systemd-run` leaves a
  named empty variable unset, and an empty `DISCOBOX_CONFIG_FILE` means "read
  no file". A `systemd-run` older than the name-only form refuses
  it. The launch then logs the refusal and runs the server directly, which
  passes values in its environment.
