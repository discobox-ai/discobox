# Monitors

The CLI, sandbox agent and monitor runners communicate through files in the
run user's home. The CLI publishes an enabled instance. The agent reconciles
that directory with supervised pipe execs after provisioning and source
delivery. Each runner reads its own script output directly, so it can keep
queuing events through an agent restart without reconstructing output from
transcripts. Monitor output does not keep a sandbox awake.

## Identity and updates

A fresh enable assigns a new ID even if the name was just in use. An update
keeps the ID and state. The reconciler replaces an exec with a stale ID or
command. Relaunch uses the stable agent path because an old layer can
disappear on upgrade.

The runner reloads the declaration and options between polls. A changed
streaming command restarts without failure backoff. A queue change alone
applies on the next event. A final run can remove only the enabled instance
it actually ran, leaving status available after completion.

## Delivery

Each queue owns its pending and read directories, sequence floor, waiters
and retention. The default keeps the original layout. Named queues qualify
event IDs at the CLI boundary. A move changes future delivery and leaves
earlier events in their original queue.

A hard link claims an event in the read directory before removing the pending
name. This makes two concurrent pops compete for one exclusive name.
Replacement coalesces pending events by instance and key. A recovery can
therefore supersede an unread failure, but a claimed event has already
been delivered.

## Built-ins written in Go

An image script declares the monitor and invokes the agent's
`monitor-builtin` command. Register the implementation in
[the agent command](../cmd/discobox-sandbox-agent) and use [builtin](builtin)
for state and emission. [GitHub](githubrepo/DESIGN.md) and
[Discobox](discoboxbox/DESIGN.md) use the same runner, lifecycle and queues
as scripts. Monitors run on Linux and macOS.
