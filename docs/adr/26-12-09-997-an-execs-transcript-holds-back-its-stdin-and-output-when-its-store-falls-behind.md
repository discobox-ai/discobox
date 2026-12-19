# 26-12-09-997 — An exec's transcript holds back its stdin and output when its store falls behind

- **Status**: Accepted with #2471
- **Date**: 2026-12-09

## Context

Every byte an exec takes on stdin and writes on stdout or stderr goes into its
transcript: `execs.AsyncLogger` (`sandbox-agent/execs/logs.go`), in the exec's
shim, batches it into compressed rows in the box's SQLite store (ADR 0028).
`Record` copies each chunk onto an in-memory queue and returns; one goroutine
(`run`) takes the whole queue, compresses each 256 KiB bucket and inserts it.

Nothing bounds that queue. The shim records input as soon as the command takes
it (`writeInput`, `execs/shim.go`) and output as soon as it reads it
(`copyOutput`), so a stream faster than compression plus the insert leaves the
difference on the shim's heap. `yes | discobox exec <box> -- cat >/dev/null`
grew a shim to 6.9 GB in four and a half minutes before the kernel OOM-killed
it and the exec was reported `lost` (#2248). Triage measured the heap after
10 s at 400 MiB/s of input: 3.5 GiB. Output has the same defect, with no stdin
involved. The shim's 64 MiB soft memory limit (`shimMemoryLimit`,
`cmd/discobox-sandbox-agent/main.go`) only makes the collector run back to back
while it happens; it cannot free what the queue still references.

The shim already holds an exec back for a slow peer: input backed up behind a
command that is not reading stops the attach's reads, and a client that paused
reading output backs up the shim's output writes (`sandbox-agent/DESIGN.md`,
`shimproxy`). The transcript store is the one consumer that is never allowed
to push back.

## Decision

1. **The transcript has a byte budget.** `AsyncLogger` counts the raw bytes it
   holds and has not yet flushed: those queued and those `run` has taken into
   its batch or bucket. That count, not the queue's length, is what is bounded,
   because `nextBatch` takes the whole queue at once and those entries stay
   referenced until their bucket is flushed. The budget is a few buckets
   (`maxPendingBytes`, 1 MiB, four times `flushSizeThreshold`), so `run` can
   compress and insert one bucket while the next fills.
2. **A full budget blocks `Record`.** A caller whose chunk does not fit waits
   until a flush frees room. Its bytes are released when its bucket's flush
   returns, whether the insert succeeded or failed: a failed flush drops its
   bucket, as it does today, and is reported through `onFlushErr`. While a
   `Record` waits, `run` flushes its open bucket at once instead of on its
   15-second timer, since nothing else may arrive to fill it. A chunk larger
   than the whole budget (a one-shot attach sends its whole stdin as one frame)
   is taken once nothing else is held, so a single large write cannot wait
   forever.
3. **`Close` keeps what a waiting `Record` holds.** The shim records input
   after the command has taken it, so a `Record` still waiting when the exec
   ends holds bytes the command read. `Close` wakes it, it queues its chunk
   past the budget, and `run` does not finish until every such chunk is
   flushed. A `Record` called after `Close` records nothing, as today.
4. **The exec runs at the store's speed while it is behind.** A blocked
   `Record` in `writeInput` stops the attach's reads of input, as a command not
   reading its stdin already does; a blocked `Record` in `copyOutput` stops the
   shim reading the command's output, so the command's writes block as they
   would into any full pipe. The transcript stays complete: every byte the
   command took or wrote is recorded, in order, unless a flush failed.

## Alternatives rejected

**Drop transcript data past the budget, with a marker for the gap.** The
command would never be slowed by its transcript. Rejected: the transcript is
the forensic record of what an exec took and wrote (ADR 0028), and a record
with holes exactly where the exec was busiest is least useful where it is
most needed. The store's normal speed is far above what a terminal or an
ordinary pipeline produces (triage: no growth at 50 MiB/s), so only a stream
already running at memory speed is slowed, and slowing it to tens of MiB/s
costs it far less than losing the record of it.

**Bound the queue by entries, not bytes.** Chunks range from one byte to the
32 KiB `copyOutput` reads and whatever size an attach's input frame is, so a
count bounds nothing useful.

**Bound only the queue, not what `run` holds.** `nextBatch` takes the whole
queue, so a bound on `l.queue` alone lets a second full queue build while the
first is in `run`'s hands, and each time `run` empties the queue it admits a
budget's more. The bytes are released only after their flush.

**Rely on the shim's memory limit.** `GOMEMLIMIT` makes the collector work
harder; it frees nothing the queue still references, and the shim it was meant
to back stop grew a hundred times past it.

## Consequences

- An exec whose stdin or output outruns its transcript store runs at the
  store's speed: compression and one SQLite insert per 256 KiB. A store that
  is slow for a while, such as an insert waiting out another process's write
  lock (up to `flushTimeout`), holds the exec's input and output for that
  long, and an attached terminal sees its output pause with it.
- A signal or resize frame sent on an attach whose input is held behind a full
  transcript waits behind that input frame, as it already does behind input a
  command is not reading.
- The shim's transcript memory is bounded by the budget plus the one bucket
  being compressed (its base64-JSON form and its compressed copy), a few MiB
  however much passes through it.
- Under sustained pressure `run` flushes a part-filled bucket after each
  batch, so a transcript written at the store's speed has somewhat more,
  smaller rows than one written below it.
- The rex launcher (ADR 26-12-08-817 §4.5) records a run's output with
  `Record` too, so a held `Record` stops it reading its run's data
  connection from rex-server. Each run has a data connection and a control
  client of its own (`rexexec.OpenRunData`). Measured against rex 1.0.1, with
  one run's data connection unread for 30 seconds: that run's program blocked
  writing to its terminal, a second run's output went on at the same rate,
  rex-server's memory did not grow, and the held connection stayed open and
  went on once it was read. So the launcher is held back as the shim is, and
  holds no other exec. The input the agent sends a rex run is written with
  `AppendLogEntries`, one insert per write, and does not pass through the
  budget. A later rex release that changes how it treats an unread data
  connection reopens this consequence.
