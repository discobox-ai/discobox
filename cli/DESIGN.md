# CLI design

[Commands](internal/cli/DESIGN.md) and the [console](internal/tui/DESIGN.md)
are two frontends in one process. Cobra owns command parsing. Bubble Tea owns
the console model and defines the interfaces it consumes. The command package
provides the console's API and terminal adapters. Keep shared behavior below
both frontends, as in [sandbox creation](internal/sandboxcreate/DESIGN.md),
[sign-in](internal/signin) and [route conversion](internal/apiroute).

Use the generated control-plane client for ordinary requests. Streaming and
subprocess transports still need to honor the selected server's identity,
credentials and cancellation. The CLI and server ship independently, so an
older server can lack a route and a newer one can send a shape this client
cannot decode.

## Command Naming

Use the [command tree conventions](internal/cli/command_conventions_test.go)
for new commands. Teach `ls` and `rm` consistently. Cobra prints ordinary
aliases in help. Use [hiddenSpelling](internal/cli/help.go) to keep a legacy
spelling working without advertising it.

On updates, omitting a list flag preserves the list and supplying it replaces
the list. An empty string can itself be an entry. Use the mutually exclusive
[`--clear-<flag>`](internal/cli/clearflag.go) to remove every entry.

## Many servers

An `App` targets one server. The primary can come from a flag, the environment,
the saved preference or local discovery. Listings can span registered servers.
Resolve a box **together with its server**, then use the returned App for
everything from API reads to Git, SSH, attach and subprocesses. A project ID,
sandbox ID or display name alone is insufficient across servers.

[Server selection](internal/cli/servers.go) gives a secondary App its own
default project and disables auto-start. The primary's explicit token belongs
only to the primary. A local child process can inherit that token even when
the App did not, so construct its environment for the selected server.

The local server runs as a separate executable. Its staged artifacts and
images belong to the selected server release. Keep staging and verification
in the shared staging code so an independently selected version can start
with its own artifacts.

## Choosing a Sandbox Interactively

Use [selectSandbox](internal/cli/picker.go) to resolve a displayed name or ID
across servers. An address `discobox://<server>/<box>` selects that server,
while `discobox:///<box>` selects only the primary. A blank positional must
fail. Otherwise an unset shell variable could silently target the only box
available. Use `selectOptionalSandbox` for `[DISCOBOX]` forms so only a
missing argument can trigger the picker.

## CLI state directory

[Client configuration](internal/clientconfig) and saved server registrations
are user choices. Treat malformed configuration as an error. Machine-local
keys, generated SSH files and console state belong under the
[CLI state directory](internal/cli/statedir.go), separate from staged
servers and images. Restrict private files even when replacing an existing
installation. Windows permissions require ACLs as well as a private parent
directory.

## A client remembers where a server answered

The enrolled iroh identity authenticates a process-specific transport key.
The endpoint owns reusable connections. An App owns its API client.
[Remembered peer addresses](internal/cli/peer_addrs.go) speed up the next
dial to a peer. They can go stale after a move or restart, so discovery
must still work when none of them answer. Only the peer identity determines
which server was reached.

## Source and host operations

Creation records the client's origin and the source it prepared. Local
[push](internal/sandboxpush) updates the pool's copy under a lease. A remote
source refresh goes through the creation package's credential and delivery
logic. [Git transport](internal/sandboxgit) bridges Git to the selected
server even when Git cannot dial the endpoint itself. Keep credentials
scoped to that transport, separate from Git's other remotes and helpers.

A declared tool can originate in a sandbox. Host execution, clipboard
access and writing local files cross a trust boundary. The frontend owns
consent. The same applies to [harness sign-in](../harness/DESIGN.md),
where a bundle can supply the destination of a browser or HTTP request.

## Attach stream pattern

[Attach](internal/cli/attach.go) supplies transport and reconnection policy.
[execstream](../pkg/execstream) owns frames and session behavior. A terminal
can survive disconnection. A one-off command needs its exit status before
a caller can claim success.

Input, output and keepalive share capacity. A paused output consumer or a
command that stopped reading stdin can delay a heartbeat without losing the
connection. Exercise both negotiated in-stream keepalive and the fallback
for older peers. Preserve unacknowledged input across reconnects.

A raw TTY sends control keys to the remote job as bytes. A pipe may need
explicit signal forwarding. Local terminal restoration must also survive
an abnormal console exit, which is why the [console guard](internal/cli/console_guard.go)
lives outside the rendering loop.
