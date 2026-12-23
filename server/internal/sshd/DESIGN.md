# sshd Design

`internal/sshd` is the SSH control-plane ingress ADR 0024 describes: a real
SSH server (`golang.org/x/crypto/ssh`) that maps SSH session channels onto the
existing exec primitive. It routes TCP and Unix socket forwarding through
the sandbox agent's stream attach endpoints. The sandbox runs no `sshd` — every SSH primitive here
is translated into the same `execs` primitive and `pkg/execstream/frame` codec the
CLI already drives.

It binds no listener. The one way in is `GET /api/ssh/connect` on the API router
(ADR 0057); there is no `Serve(net.Listener)` and no port to configure.

That route is authenticated over HTTP first: `auth.SSHConnectAuthorizer`
admits only the CLI's own user, which is what lets the CLI's `ProxyCommand`
open the tunnel. The SSH client on the other end still needs a registered
key, in `authorized_keys` or a project's keys (ADR 0024 §5), and which layer
it matched still decides what the session may do. With
`authRequired` that user is the CLI over iroh, as its enrolled peer.

## Why this package authenticates independently of `internal/auth`

`internal/auth`'s `Authentication`/`Authorization` middleware chain is HTTP
middleware: it reads an `*http.Request`. sshd has no HTTP request — a
connection's identity is decided once, during the SSH key exchange's
`PublicKeyCallback`, before any channel (let alone any HTTP-shaped request)
exists. So sshd does not register an `auth.Authenticator`/`Authorizer`; it
builds an `auth.Principal` directly from the callback's grant
(`principalFromPermissions`) and carries it on the connection's
`context.Context` via `auth.WithPrincipal`, then calls
`services.SandboxService.AcquireSandboxHTTPClient` — the exact same choke
point `internal/server`'s hand-wired HTTP proxies call — for every
session-channel attach and every forwarded stream dial. This is what makes ADR
0024's "does not skip authorization" true without new authorization logic:
the scope check inside `AcquireSandboxHTTPClient` cannot tell an SSH-derived
principal from an HTTP one.

The principal also carries the key that admitted the connection
(`Principal.SSHKey`): a project key's ID, or the fingerprint of an
`authorized_keys` line. It authorizes nothing. An exec started over the
connection records it as its caller's credential
([ADR 26-12-21-903](../../../docs/adr/26-12-21-903-an-exec-records-its-caller-from-a-claim-the-server-signs.md) §2).

## Two authorized-key layers

- `<data dir>/authorized_keys` — a plain `authorized_keys(5)` file
  (`authorizedkeys.go`), reloaded on every connection attempt (not cached),
  so editing it takes effect without a restart. Malformed lines are skipped. A
  match authenticates as the server's default user with
  `Scopes: [auth.ScopeAll]`.
- Project-scoped `model.SSHKey` rows (`server/internal/resources/sshkeys`) —
  a match authenticates as the enrolling user (`SSHKey.CreatedBy`) with
  `Scopes: [exec:read, exec:write, tcp:connect, unix:connect]`, valid only for that
  project's sandboxes.

`publicKeyCallback` resolves the username first (a username that does not
resolve fails authentication), then checks the file layer; a key present in
both layers gets the broader (file) grant, per ADR 0024 §5. The grant, user
ID, and resolved project/sandbox IDs travel from `publicKeyCallback` to the
post-handshake connection handler via `ssh.Permissions.Extensions` — the only
channel `x/crypto/ssh` provides for this.

## Removing a key ends the connections it admitted

`grants.go`'s `Grants` keeps every open connection by the grant that admitted
it (ADR 26-12-10-628): a file grant by its key's fingerprint, a project grant
by its project and key ID. `handleConn` registers the connection once the
handshake succeeds, and `Grants` closes it once that grant is gone, which ends
every channel on it.

```mermaid
flowchart LR
  del["DELETE a project's key<br/>(sshkeys service)"] -- "SSHKeyRevoked → Recheck" --> g[Grants]
  tick["every 15 s, while a<br/>connection is open"] --> g
  g -- "fingerprint in authorized_keys?<br/>key ID in the project's keys?" --> ans{answer}
  ans -- "gone" --> close["close the connection"]
  ans -- "still there, or<br/>cannot answer" --> keep["keep it"]
```

- **The admitting grant, not any grant.** A connection the file admitted ends
  when its line is removed, even if the project still has the key: the
  principal is fixed for the connection's life, and a file grant's cannot
  become a project grant's.
- **At once on an API delete, else within the interval.** The SSH keys
  service calls `SSHKeyRevoked` (`Grants.Recheck`) after a delete. The
  interval catches `authorized_keys` edits, a project deleted with its keys,
  and a connection registered just after a re-check.
- **A re-check that cannot answer ends nothing**: an unreadable
  `authorized_keys`, or a store error. The handshake still fails closed.
- **A half-written `authorized_keys` is read as it stands.** An editor that
  saves the file in place empties it before writing the new content. A
  re-check that reads the file during the save ends the connections of every
  key it doesn't see. The server can't tell a half-written file from one the
  operator emptied. It doesn't read the file a second time to confirm, because
  nothing bounds how long a save takes, so a second read can also land in the
  middle of one. A client whose key is still in the file can reconnect once the
  save finishes.
- **Built before the services.** `internal/server`'s `NewApp` builds `Grants`
  before `service.New`, because the SSH keys service that asks it is built
  before the `Server` that holds the connections. It reads the project layer
  through the current-read store, so the re-check a delete asks for sees the
  delete.

## Username routing

`route.go`'s `ResolveUsername` implements ADR 0024 §1's two forms, in this
precedence:

1. `sbx_<id-or-prefix>` — always parsed as a bare sandbox ID/prefix, even if
   it contains a literal `.`, resolved across all projects via
   `store.FindSandboxByIDPrefix` (a project-agnostic sibling of
   `store.GetSandbox`, needed because project membership isn't known before
   the username is parsed).
2. `<sandbox>.<project>` — split on the *last* `.`. The project component
   resolves by exact name (unique per owner), then `id.ResolveShort` against
   project IDs; the sandbox component resolves by `id.ResolveShort` against
   that project's sandbox IDs only (not by display name). Both reuse
   `github.com/discobox-ai/x/id`'s prefix-match rules, the same ones the CLI
   uses for short-ID arguments.

Either form may spell the sandbox ID with a hyphen (`sbx-…`, the discobox's
hostname); `id.Canonical` reads it back as `sbx_…` before matching.

Ambiguous or zero matches in either form is a hard resolution failure that
never distinguishes "no such sandbox" from "no such project" on the wire —
an unauthenticated connection attempt must not learn what exists.

## Connection handling

`handleConn` runs the handshake, builds the principal, and dispatches channels
by type. Each `session`, `direct-tcpip`, and `direct-streamlocal@openssh.com`
gets a goroutine. Any other channel
type is rejected with `UnknownChannelType`. Global requests are handled
separately (see the last section).

## Session channel → exec mapping (ADR 0024 §2)

`session.go`'s `sshSession` records pty-req and env state per channel (env is
limited to `TERM`, `LANG`, and `LC_*`; others are silently dropped, and the
pty's terminal type fills `TERM` if the client sent none) and dispatches
`shell`/`exec`/`subsystem` (only one legal per channel) to `attach`:

- `shell` → a login-shell exec.
- `exec "cmd"` → a shell exec with `ShellCommandLine` set. SSH's `exec`
  carries one opaque command-line string and sshd, running outside the
  sandbox, cannot resolve a login shell path itself, so the sandbox runs its
  login shell with `-lc <cmd>` (`CreateRequest.ShellCommandLine` in
  `sandbox-agent/execs`; see `sandbox-agent/DESIGN.md`).
- `subsystem sftp` → an exec of `/usr/lib/openssh/sftp-server` (installed by
  the platform's core feature), never with a pty. Any other subsystem is refused.

`attach` calls `AcquireSandboxHTTPClient` with `exec:read`/`exec:write`, POSTs
a `CreateSandboxExecRequest` to the pool-agent target
(`sandboxagentclient.TargetURL`), dials the exec's attach websocket
(`dial.go`'s `dialFrameWebSocket`, shared with the TCP tunnel below), and
only then POSTs `/start`. That order is load-bearing and matches the CLI's:
an exec is created suspended, and a fast command broadcasts its output as it
exits, so starting before the attach is open races the exec to its own
output — while never starting leaves the session hanging on a suspended exec.

Every session channel requests `workdir: "~"`: SSH starts a session in the
user's home directory and `scp`/`sftp` resolve relative paths against it,
while the sandbox's own exec default is the primary source directory — right
for `discobox exec`, but it would land uploads inside the sandbox's git
working tree. The tilde is expanded in the sandbox (`sandbox-agent/execs`),
the only place that knows the run user's home.

Once attached, `pump` bridges the SSH channel and the exec's frame stream:
channel data and EOF become `Input`/`CloseInput` one way, and
`Stdout`/`Stderr`/`Exit` come back the other (an `Error` frame closes the
channel). `window-change` and `signal` requests become `Resize` and `Signal`
frames on the same attach connection.

`dialFrameWebSocket` asks for the in-band keepalive (`discobox-exec-keepalive`,
[ADR 26-11-24-684](../../../docs/adr/26-11-24-684-an-exec-attachs-keepalive-is-a-frame-in-its-own-stream.md) §5).
An exec attach agrees it, and its frame stream is then a
`pkg/execstream/keepalive` `Conn`, the CLI's transport: pings every 30s,
queued pongs, the agent taken for gone only after 40s with nothing arriving
on a waiting read, and the attach closed once the exit is read. An sftp
upload or a paste into a command that reads slowly backs up behind the
command with nothing to time out. An endpoint that does not agree it (the
tunnel attaches below, an older agent) gets a plain frame stream with the
websocket's automatic pong and no keepalive of its own.

A session that cannot be started is reported as one that ran and failed:
accept the request, write the reason to the channel's stderr, and exit
`sessionSetupExitStatus` (255, ssh's own convention for "the session never
ran"). Refusing the request instead is what produces `shell request failed on
channel 0` with the cause reaching only the server log —
`SSH_MSG_CHANNEL_FAILURE` has no message field, and writing stderr *before*
refusing does not help either, because OpenSSH discards extended data on a
refused request. The Go client does show it, so a unit test against the Go
client alone cannot catch this; the behavior is pinned to what the real
OpenSSH client prints.

A **subsystem** is still refused outright. Its client is waiting to speak a
protocol rather than to read prose, and `sftp` reports the refusal legibly by
itself.

What the reason may say depends on which failure it is.
`AcquireSandboxHTTPClient` answers both "may this connection reach this
sandbox" and "is the sandbox reachable at all". The first must not distinguish
"no such sandbox" from "not yours" (ADR 0024 §1), so `acquireFailureReason`
collapses 401/403/404 into one generic message; everything else — a pool
that is not reachable, a sandbox that is being deleted, an exec that cannot be
created or started — says what happened, because reporting it as an
authorization problem sends the reader to look at keys and grants for
something that is neither. A session and a forwarded stream dial are actions
(ADR 26-10-12-711 §1), so the acquire waits for a sandbox or pool that is still
coming up, under the stall budget every action shares, and a session to a
sandbox that failed and lost its container repairs it once. A repair the
session caused is said on its stderr before the shell starts, with the failure
it answered: landing clears that failure from the sandbox, and a rebuilt
container has lost what was installed outside its volumes. A subsystem's
channel is left alone.

Exit always sends SSH's `exit-status`, never `exit-signal`: the shim already
converts a signal death to the shell convention (128+signum), so
`frame.ExitPayload` never carries a bare signal name to build an
`exit-signal` message from.

## Direct stream forwarding (ADR 0024 §3–4)

`tcpip.go`'s `handleDirectTCPIPChannel` unmarshals the RFC 4254 §7.2
payload, authorizes with `tcp:connect`, and dials the sandbox-agent's
`/tcp/attach?host=&port=` endpoint via the same `dialFrameWebSocket` helper
session channels use — reusing `pkg/execstream/frame`'s
`Input`/`Stdout`/`CloseInput`/`CloseOutput` rather than raw bytes is
specifically what lets a half-close cross this tunnel (a websocket has none of
its own; TCP does, and `rsync`-shaped protocols depend on it). An
authorization or dial failure rejects the channel before accepting it
(`ConnectionFailed`), matching what a real `sshd` does for a refused `-L`
target.

OpenSSH's `direct-streamlocal@openssh.com` channel carries a socket path.
It uses the same per-channel authorization and frame pump through
`/unix/attach?path=`, with its own `unix:connect` scope. The path is resolved
by the selected sandbox's agent under the default SSH session identity.

`pumpForwardedStream` ends each direction on its own, because a forwarded
connection's two halves do. `CloseInput` carries the client's EOF to the
target; `CloseOutput` carries the target's back and becomes `CloseWrite` on the
SSH channel, leaving the other half open. Only the attach connection ending
closes the channel — once it is gone nothing can be delivered either way, and
closing is also what unblocks the reader. `Error` frames are logged rather than
dropped: a tunnel that failed inside the sandbox must not look like one that
simply ended. `tcpip_concurrency_test.go` covers what a forwarded connection is
actually asked to do (a VS Code Remote-SSH session is the demanding case):
sixteen channels at once, four megabytes through one, and a remote half-close.
See `sandbox-agent/DESIGN.md` for the sandbox-side dial and pump, and
`pool-agent/DESIGN.md` for the proxy route.

## One front door

`sshd.Server` is fed by one thing: `GET /api/ssh/connect` (`connect_route.go`'s
`RegisterConnectRoute`), which accepts a websocket and hands
`websocket.NetConn`'s byte stream to `handleConn`. `internal/server`'s
`NewApp` registers it once it has built the services sshd needs, on the same
router as the API.

There is no TCP listener (ADR 0057): a port to configure, publish, and
firewall would buy nothing the route does not already provide. SSH is
reachable wherever the API is, which is the property every client needs:
every client reaches it through a `ProxyCommand` that runs `discobox admin
ssh-proxy` — written into a persisted `ssh_config`, or passed on the command
line by `discobox tools ssh` and `discobox cp` — which is how every tool built
on the `ssh` binary rather than on our client gets in: VS Code Remote-SSH,
`scp`, `git`. See `cli/DESIGN.md`.

The route is not public: it passes the router's authentication and
authorization like any other, and `auth.SSHConnectAuthorizer` admits it only
for the CLI's own user, as the default user or as its enrolled iroh peer (see
[auth](../auth/DESIGN.md)). SSH then authenticates the key inside its own
protocol, before any channel exists.

The session runs on a context detached from the request's, but the
connection ends with the request: the route closes its websocket when the
request's context ends. That is how revoking the enrolled iroh peer that
carried a session in ends it (`auth.HoldIrohPeerRequests`, ADR
26-12-10-585). Removing the SSH key that admitted it ends it too, by its own
path (see "Removing a key ends the connections it admitted").

## Host key discovery

`GET /api/ssh` answers one question — what host key to pin. It is an ordinary
generated handler (`handlers.GetSSHIngress`) over `services.SSHIngress`, whose
only field is `HostKey`; `internal/server`'s `NewApp` loads it before the
router is built, so `discobox admin ssh-config` hard-codes nothing.
It is a public path because `ssh-config` reads it before any credential
exists. There is no address to advertise, because there is nowhere else to
dial, and nothing to enable, because every server serves it.

## Persistent host key

`hostkey.go`'s `LoadOrCreateHostKey` keeps the ed25519 host key in
`server_state` under `ssh_host_key` (ADR 26-12-01-961), the same way
[`auth/poolagent`](../auth/poolagent/DESIGN.md) keeps its issuer key: the
public half unsealed, for `GET /api/ssh`; the PKCS#8 PEM private half sealed with
`encryption.SSHHostKey` in the `server` scope, or unsealed on a server with no
`encryption.provider`, and sealed again on the first start that has one. A
sealed key with no provider to open it fails startup; nothing is generated in
its place. The server’s iroh identity is also kept sealed in the database
(see [The Server’s Own Peer ID](../../DESIGN.md#the-servers-own-peer-id)).

- **Created once, never regenerated.** No row means a new key; a create that
  conflicts with another process's row uses that row (first writer wins, as
  `EnsureTrustKey` does). A changed key is a host-key mismatch for tools on an
  ssh_config the CLI has not rewritten since; it locks no one out, because the
  CLI fetches `GET /api/ssh` and rewrites its managed `UserKnownHostsFile` each
  time it writes the config.
- **The old file is imported, then deleted.** A release before this one kept
  the key at `<data dir>/ssh_host_ed25519_key`. With no row, its key becomes
  the row; the file is deleted only once the row is committed, so a start
  interrupted in between finds the same key in both and finishes. A file
  holding another key than the row's refuses startup, naming both
  fingerprints, because the data directory and the database are then not one
  server's. A file that is not an ed25519 key refuses startup too. A file
  holding the row's key that cannot be removed (bind-mounted read-only) is
  logged as an error on every start and does not stop the server; the iroh
  endpoint key's import does the same.
- **Read before the router exists.** `internal/server`'s `NewApp` reads it
  after `PrepareEncryption` and the issuer key's reseal, and before it builds
  the router, through the write handle, which sees every committed write even
  where the read pool is a Postgres replica that may lag.
- **Backups.** The key goes with the database, not the data directory (the
  default SQLite database is in the data directory, so a copy of it still
  carries the key). With a provider, a restore needs the provider's key too.

`<data dir>/authorized_keys` stays a file: it is operator-edited and holds no
secret.

## Auto-start

Inherited for free. Every session-channel attach and forwarded stream dial
goes through `AcquireSandboxHTTPClient` as an action, which has the pool start
a stopped sandbox before anything is forwarded; the pool-agent's proxy routes
start it again by the token's mark if it stopped in between (`onUse`,
`pool-agent/server/autostart.go`, ADR 0024 §7, ADR 26-10-12-711 §2).

## Remote forwarding is out of scope by omission, not by a check

`handleConn` replies `false` to every global SSH request. This is the
entire implementation of ADR 0024 §8: `tcpip-forward`/`cancel-tcpip-forward`
are simply never among the recognized request types, so they fall through
to the same blanket refusal every other unrecognized global request gets.
No `-R`-specific code exists anywhere in this package.
