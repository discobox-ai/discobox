# 26-12-02-744 — A box reaches SSH remotes through its pool's SOCKS proxy and signs through a relay

- **Status**: Rejected. Merged as a proposal with #1939; on 2026-12-10, before
  anything shipped against it, the owner declined the signing relay for SSH
  terminated at the pool, as HTTPS is:
  [26-12-12-398](26-12-12-398-a-box-reaches-ssh-remotes-through-its-pools-socks-proxy-which-terminates-ssh.md).
- **Date**: 2026-12-02
- **Issue**: [#1800](https://github.com/discobox-ai/discobox/issues/1800)
- **Relates to**: [26-10-10-545](26-10-10-545-git-reaches-a-pool-only-from-a-client-and-is-cached-there-per-remote.md) §6 (origin is the source's remote),
  [0031](0031-agent-credentials-are-a-portable-protocol-with-ephemeral-sentinels.md),
  [26-10-02-924](26-10-02-924-a-secret-may-carry-routes-and-every-request-it-is-sent-in-must-fall-on-one.md),
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md),
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md),
  [26-10-02-678](26-10-02-678-a-sandbox-reads-its-own-egress-audit-through-the-access-protocol.md),
  [26-10-31-819](26-10-31-819-an-egress-policy-may-pass-a-hosts-connect-through-unread.md),
  [26-11-04-253](26-11-04-253-git-credential-delivery-is-an-explicit-client-policy.md).

## Context

Checked against `main` at `51c2b62c9`.

- **The box keeps the source's SSH remote as `origin`, and it cannot work.**
  `localRemote` and `networkRemoteURL` (`cli/internal/sandboxcreate/source.go`)
  send a checkout's remote as written, scp-style and `ssh://` included, and
  `configureOrigin` (`sandbox-agent/sourceconverge/git.go`) writes it as
  `origin`. A box's processes reach the network only through the loopback
  bridge at `127.0.0.1:17008` (`sandboxconfig.SandboxEgressListenAddress`),
  named in `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`. `ssh` ignores those, resolves
  the host itself, and fails with a DNS error (#1800). An `~/.ssh/config` alias
  such as `git@github:OWNER/REPO.git` means nothing in the box either: only
  `ssh -G` on the client knows its `HostName`.
- **The owner's decision on #1800** (2026-12-01): keep the remote URL as
  written, SSH included, and make SSH from the box work through the pool's
  SOCKS proxy. Mapping a GitHub SSH remote to HTTPS was offered and declined.
- **The pool proxy already speaks SOCKS5.** The pool listener sniffs the first
  byte: `0x05` is SOCKS5, served on the same mTLS listener as HTTP, so the
  client identity is the sandbox's certificate (`proxy/socks.go`). Each connect
  is checked against the client's allow list (`AllowHostForClient`) and audited
  (`RecordSOCKS`). The payload is not read. The bridge splices SOCKS to the
  pool unread (`proxy/DESIGN.md`, Architecture), and a WebSocket-tunnelled pool
  carries it inside the tunnel like any other bridge stream. SOCKS connects
  dial directly, ignoring the pool's upstream proxy (`proxy/DESIGN.md`,
  Upstream Egress).
- **The image has an SSH client but no route out for it.** The Docker sandbox
  image installs `openssh-client` and `socat`
  (`server/providers/dockerworker/sandbox-image/Dockerfile`). There is no
  `ssh_config`, no SOCKS-capable `ProxyCommand`, no `known_hosts` and no agent.
- **Credentials reach a box as sentinels the proxy swaps, which SSH cannot
  carry.** A binding delivers a sentinel, and the proxy substitutes the value in
  an HTTP request that falls on the binding's routes (`proxy/DESIGN.md`,
  Sentinel Secret Swapping; `pkg/secretroute`). SSH is encrypted end to end
  once its key exchange ends, so no swap is possible. The one way to get a key
  into a box today is a raw binding (26-10-27-840), which puts the private key
  on the box's `/run` tmpfs. 26-10-27-840 names SSH as a protocol the proxy
  cannot watch, so the binding's routes can't be enforced there either.
  Secret types are `token` and `oauth` (`server/internal/model/model.go`).
- **The owner's decision on the key** (2026-12-02): a signing relay. The key
  stays out of the box. The box gets an SSH agent socket, and each signature it
  serves is held to the binding's hosts and audited like any other spend. A raw
  binding is the fallback for keys the relay cannot serve.

## Decision

### 1. The remote stays as written

The CLI sends the remote's URL as it does today, SSH included, and the box's
`origin` is that URL. No mapping to HTTPS, and no `pushurl` or `insteadOf`
added in the box. `cli/internal/sandboxcreate/DESIGN.md`'s rule that a remote
the box can't reach sends nothing no longer applies to SSH, because §2 makes
SSH reachable.

### 2. Every `ssh` in the box goes through the pool's SOCKS proxy

- The box's platform lays a system SSH client config
  (`/etc/ssh/ssh_config.d/`) whose catch-all `ProxyCommand` is a new
  sandbox-agent personality, `discobox-ssh-proxy %h %p`. It opens the
  destination as a SOCKS5 connect (by name, so the pool resolves it) through
  the box's bridge, then copies stdin and stdout to that connection. It is a
  personality like `discobox-power`, so no `nc` or `socat` variant matters and
  the image needs nothing new.
- Like the bridge, the personality connects directly to a destination in one
  of the box's own subnets (`nestedbridge.LocalSubnets`), such as a nested
  container, since the pool can't reach those networks.
- The same config sets `IdentityAgent` to the relay socket (§4), and the box's
  login environment sets `SSH_AUTH_SOCK` to it, so tools that open the agent
  directly find it too. A user's own `~/.ssh/config` is read before the system
  file and wins where it sets something, as OpenSSH orders them.
- The pool proxy's SOCKS connects leave through the pool's upstream egress the
  way a passthrough `CONNECT` does (`Config.Outbound`, honoring its
  `NO_PROXY`), not by dialing directly. Without that, SSH would fail on any
  pool behind an upstream proxy. If the upstream proxy refuses a connection to
  a port, the connect is refused and audited with the upstream's answer.
- The allow list holds SSH as it holds everything else: an allowed host is
  reachable on any port (an `egress` entry has no port), and a denied one is
  refused at the SOCKS connect.

### 3. The client carries what only it knows about the remote's host

For a remote that is SSH (scp-style, or `ssh://`), the CLI gives the box what
the client's own SSH would use for that host, in the source spec beside
`UpstreamURL`:

- **Its resolved endpoint.** From `ssh -G <host>`: `hostname`, `port` and
  `user`, sent only when one of them differs from what the URL says. The box
  writes a `Host <alias>` block with them into its SSH config, so the URL stays
  as written (§1) and `git@github:OWNER/REPO.git` reaches `github.com`. Nothing
  else from the client's config is carried (`IdentityFile`, `ProxyJump`,
  `ProxyCommand`, `CertificateFile`): those are this machine's means of
  reaching the host, as `insteadOf` rewrites are today.
- **Its host keys.** `ssh-keygen -F` lines for the resolved `[host]:port` from
  the client's known-hosts files, hashed entries included. The box writes them
  to its system known-hosts file and checks the host strictly. A host the
  client has no line for is checked as `accept-new`: the box's first connection
  records the key, as a first connection on the client would have.

A failed `ssh -G` or `ssh-keygen` (no OpenSSH on the client, Windows without
it) sends neither, and the box connects to the URL's host as written with
`accept-new`. Both are public, so they ride the source spec in the clear.

### 4. The box's SSH agent is a relay, and the key never enters the box

- A new secret type, `ssh-key`, holds an OpenSSH private key. Its public key
  is derived and stored beside it, and is not secret.
- A binding of an `ssh-key` secret delivers no variable. It delivers an
  identity: the public key and the binding's handle (a sentinel as 26-10-27-880
  defines one, never swapped), named in the pool's runtime-config document for
  the sandbox and pushed to the proxy beside the sentinel set. The box's
  sandbox agent serves an SSH agent socket on `/run` that lists these
  identities and nothing else, and refuses to add, remove, lock or unlock keys.
- A sign request is relayed over the agent's mTLS link to its pool, like the
  credentials relay (`sandbox-agent/credentials`), with the handle, the data to
  sign, the flags, and the session binding from §5. The pool authorizes it
  (§5), resolves the key through the same `SecretResolver` path a swap uses
  (the server checks the binding stands and applies to the sandbox, and the
  value is held in the pool's memory under the swap cache's rules), signs, and
  answers with the signature. Nothing in the box, the runtime-config document,
  or any record on disk holds the private key.
- The pool signs, not the server: one round trip on a path every swap already
  depends on, and the pool already holds cleartext credentials in memory to
  swap them (`proxy/DESIGN.md`, Sentinel Secret Swapping; 26-10-27-840 §4).
- A refused or failed signature is an agent failure answer (`SSH_AGENT_FAILURE`).
  ssh then tries its next identity or fails authentication, and the refusal
  is audited (§6) with its reason, so `discobox-access` can show why.

### 5. A signature is held to a session the pool saw reach an allowed host

The pool won't sign for an arbitrary blob. It signs only user authentication
for a session it watched open:

- **The proxy peeks at SSH key exchange.** Before `NEWKEYS`, SSH's transport
  is in the clear. On a SOCKS connection whose server sends an `SSH-2.0-`
  banner, the proxy reads the server's key-exchange reply and keeps the host
  key and the server's signature over the exchange hash. It keeps them per
  client, with the destination it dialed by name and port, for the life of the
  connection. Nothing after `NEWKEYS` is read, and the connection is spliced as
  today. A connection that isn't SSH isn't touched.
- **The box's ssh binds its session.** OpenSSH (8.9 and later) sends the agent
  `session-bind@openssh.com`, with the server's host key, the session
  identifier, and the server's signature over it, before it asks for a
  signature. The relay passes the binding on with the sign request.
- **The pool matches them.** It signs only when the binding's host key and
  signature are byte for byte those it observed on a live SOCKS connection
  from the same client, when the data to sign is an SSH user-authentication
  request whose session identifier is that binding's, and when the binding
  says the session is not forwarded. The destination that connection dialed is
  then the host the signature is for. It must fall on one of the binding's
  routes (§6) to be signed.

The box can't forge the server's signature over a session identifier it
chose, and a signature is good only inside the session it names. So a binding
held to `github.com` signs only for sessions that reached `github.com` through
the proxy, whatever the box sends.

### 6. Routes and audit

- A route gains an `ssh` block (`secretroute.Route.SSH`), as `body` and
  `websocket` blocks are: a route with one grants user-authentication
  signatures for sessions to its `Hosts`, and nothing over HTTP; a route
  without one grants no signature. An `ssh-key` binding's routes are written,
  requested and approved through the credential request flow as any binding's
  are (`discobox-access request`, with the host the box needs).
- Each sign request is audited as a spend in the pool's trail, with the client,
  the binding, the destination host and port, the host key's fingerprint, and
  whether it was signed or refused and why. The SOCKS row for the connection
  also records the server's host-key fingerprint. The sandbox reads its own
  rows through the access protocol as it does its HTTP rows (26-10-02-678).

### 7. A raw binding is the fallback for keys the relay can't serve

The relay serves only what §5 can hold to a host. The following need a raw
binding of the key (26-10-27-840), which a person grants as today. Its file
under `/run/discobox/raw-secrets/` is named in the box's SSH config as an
`IdentityFile` when the binding says it is an SSH key:

- a client that reads the key file and never talks to an agent;
- a client that sends no session binding (OpenSSH before 8.9, and other SSH
  implementations that don't send it);
- a session the pool can't see open: a hop behind `ProxyJump` (its key
  exchange runs inside the first session), or SSH to a host in the box's own
  subnets (§2);
- agent forwarding from the box (`ssh -A`), which the relay refuses (§5).

Hardware-backed keys (`sk-` types) can't be served either way and stay out of
scope.

### 8. What the box says when SSH can't authenticate

The runtime-config document names each identity's route hosts beside its
public key (hosts aren't secret). When `discobox-ssh-proxy` opens a
destination that no identity's routes cover, it writes one line to stderr,
which ssh shows, saying the box holds no SSH key for that host and naming
`discobox-access request` as the way to ask for one. A refused signature's
reason is in the box's own audit rows (§6). A box no longer sees a DNS error
for an SSH remote.

## Open for implementation

- Whether an `ssh` route block carries ports, or every port of its hosts is
  granted (the egress allow list has none).
- How long the proxy keeps a connection's key-exchange observation after the
  connection closes. A sign request that comes after close is refused, and a
  short grace may be needed for a client that signs as the server hangs up.
- How the CLI's `ssh -G` behaves for a `Match exec` or other config that runs a
  command, and whether to skip `ssh -G` when the config has one.
- The console's and `discobox-access`'s wording when a person grants an
  `ssh-key` request.

## Alternatives rejected

- **Map a GitHub SSH remote to its HTTPS URL, and send no upstream for any
  other SSH remote** (the triage's option A). Works for GitHub with today's
  credentials and nothing new, but changes the remote the user wrote, and
  leaves every non-GitHub SSH host with no upstream. The owner declined it.
- **Resolve an `ssh_config` alias on the client and send the resolved URL**
  (option B). Also rewrites the remote. §3 keeps the URL and carries the
  alias's endpoint beside it.
- **Keep the SSH URL and add an HTTPS `pushurl` or `insteadOf` in the box**
  (option C, the reporter's suggestion). `origin` would show a URL the box
  never uses, and it covers only hosts with a known HTTPS twin.
- **A raw key binding as the default** (26-10-27-840 as it stands). Little new
  code, but the private key sits in the box, and SSH is a protocol 26-10-27-840
  says the proxy can't watch, so the binding's routes come down to the SOCKS
  allow list. It stays as §7's fallback.
- **Forward the client's ssh-agent while attached.** A box works unattended,
  and a forwarded agent offers every key the client holds, for any host.
- **Terminate SSH at the pool** (a man in the middle that holds the key and
  speaks to the origin itself). The proxy would need to be an SSH server to the
  box with a host key the box trusts, and to own every SSH channel type git and
  users open. The relay gets the same guarantee (the key stays out, each use is
  held to a host) while the box's SSH session stays end to end.
- **Sign at the server, not the pool.** Another hop on every authentication,
  and a dependency on the control plane being reachable the swap path already
  has a retry window for. The pool already holds swapped values in memory.
- **Bind the signature to the host by what the box's SSH says.** The box is
  what the relay doesn't trust. Only the pool's own observation of the key
  exchange on a connection it dialed by name says which host a session reached.

## Consequences

- An SSH remote works in a box for fetch and push once a person binds an
  `ssh-key` secret with a route to its host, and its host is on the box's allow
  list. Without a binding, SSH reaches the host and authentication fails with
  a pointer to the request (§8), not a DNS error.
- The proxy reads SSH's cleartext key exchange on SOCKS connections. Its
  DESIGN.md's "does not inspect tunneled payloads" becomes "reads only an SSH
  key exchange, and nothing after it".
- SOCKS connects now follow the pool's upstream egress, which changes them for
  every SOCKS client, not only SSH.
- A new secret type, a route block, a runtime-config identity list, a pool
  sign route and a sandbox-agent socket and personality. `cli/internal/sandboxcreate`,
  `sandbox-agent`, `proxy`, `pool-agent/proxyagent` and the server's secrets
  each change their DESIGN.md with the work.
