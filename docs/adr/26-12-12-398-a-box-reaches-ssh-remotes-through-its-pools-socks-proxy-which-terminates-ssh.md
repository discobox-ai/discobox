# 26-12-12-398 — A box reaches SSH remotes through its pool's SOCKS proxy, which terminates SSH

- **Status**: Accepted. Replaces
  [26-12-02-744](26-12-02-744-a-box-reaches-ssh-remotes-through-its-pools-socks-proxy-and-signs-through-a-relay.md),
  the signing relay, which the owner declined on 2026-12-10 before anything
  shipped against it and which is marked `Rejected`. Narrows
  [26-10-31-819](26-10-31-819-an-egress-policy-may-pass-a-hosts-connect-through-unread.md)
  §3 ("SOCKS was never read": a SOCKS connect's SSH is now terminated, §5)
  and
  [26-10-27-840](26-10-27-840-a-binding-may-hand-over-the-raw-value-held-in-memory-and-watched-for-at-the-proxy.md)
  §1 (a binding of an `ssh-key` secret that is not raw delivers no variable,
  §4), and
  [26-10-02-678](26-10-02-678-a-sandbox-reads-its-own-egress-audit-through-the-access-protocol.md)
  "Deferred" (the box now reads its SOCKS rows through the access protocol,
  §6; DNS queries stay deferred).
- **Date**: 2026-12-12
  Accepted by the owner by merging #2458, 2026-12-14.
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
- **What the relay could not hold** (review of #2158, 2026-12-09). The relay
  signed for a session whose key exchange the pool watched reach a route host.
  That proves only that some SSH server answered on a connection to that
  name: a TCP relay listening on a route host (`socat` from one port to
  another server's 22) is answered by the other server, and the pool signed
  user authentication for it. Holding a signature to a host needs a host key
  trusted for that host, which the box cannot be the judge of.
- **The owner's decision on host trust** (2026-12-10): "we want this to behave
  like the HTTP MITM proxy, so SSH MITM", with a discobox SSH trust key that
  the box trusts automatically, as it trusts the proxy's MITM CA, and that the
  box can trust alone for every SSH connection.
- **The owner's decision on forwards** (#2158, 2026-12-12): refuse a box's
  `-L`, `-R` and `-D` forwards at the pool, and audit each refusal, as agent
  forwarding is.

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
  the box's bridge, presenting the box's SOCKS credential (§5) on that
  connect over a Unix socket the bridge serves for it alone, then copies
  stdin and stdout to that connection. It is a
  personality like `discobox-power`, so no `nc` or `socat` variant matters and
  the image needs nothing new.
- Like the bridge, the personality connects directly to a destination in one
  of the box's own subnets (`nestedbridge.LocalSubnets`), such as a nested
  container, since the pool can't reach those networks. It also connects
  directly to `localhost` and to any loopback address, which
  `LocalSubnets` leaves out and the pool refuses as its own address, so
  `ssh -p 2222 localhost` to a nested container's published port works as it
  does today. HTTP keeps loopback off the pool through `NO_PROXY`, which
  `ssh` doesn't read.
- The same config names the pool's SSH CA (§5) in the box's system known-hosts
  file as `@cert-authority *`, so every session the pool terminates is
  trusted without a prompt. It names no identity for the pool: the box
  proves itself on the SOCKS connect, not in SSH (§5), so nothing in the
  config decides where a proof goes. A raw key of §7 is named only in a
  `Match host` block for its own route hosts, so everywhere else OpenSSH's
  own default keys stay as they are without this config: naming any
  `IdentityFile` would turn them off for that host. `Match host` rather
  than `Host`, because it matches the name an alias's `HostName` resolves
  to, which is the host the route names; a route widened to every host
  (`*`) names the key, and turns the defaults off, everywhere. The box holds no SSH
  agent. A user's own `~/.ssh/config` is read before the
  system file and wins where it sets something, as OpenSSH orders them.
- For a session the pool doesn't terminate (§7), the box's SSH checks the
  remote's host key itself, against the lines §3 carried and its own record,
  with `StrictHostKeyChecking accept-new`: a host it has no line for is
  recorded on first use, as the pool does (§5), since a box runs unattended
  and in batch mode (26-11-04-253) where OpenSSH's default would ask. A
  source alias whose host keys were carried is `StrictHostKeyChecking yes`.
- The pool proxy's SOCKS connects leave through the pool's upstream egress the
  way a passthrough `CONNECT` does (`Config.Outbound`, honoring its
  `NO_PROXY`), not by dialing directly, so a pool that can reach the
  internet only through an upstream proxy reaches an SSH remote through it
  too, where that proxy passes the connection through unread. An upstream
  that terminates what it carries does not: a pool nested in a box (a
  development pool run in a box) leaves through that box's pool, which
  takes a `CONNECT` to a host that isn't passthrough as TLS to terminate,
  so its SSH reaches no remote unless the outer box makes the host
  passthrough. The SOCKS server keeps the name the box
  asked for until the dial, so an upstream `CONNECT` names the host, not an
  address the pool resolved, and `NO_PROXY` and an upstream's name rules
  match it. If the upstream proxy refuses a connection to a port, the
  connect is refused and audited with the upstream's answer.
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
  to its system known-hosts file beside the pool's CA line. They are checked
  only on a session the pool doesn't terminate (§7): one the pool terminates
  shows the box the pool's certificate, and the pool checks the remote's own
  key (§5).
- **What the box takes of them.** The source spec is the client's, so the
  box writes only what can't widen its trust: each host-key line one plain
  known_hosts entry for named hosts, as `ssh-keygen -F` prints, with no
  `@cert-authority` or `@revoked` marker and no host pattern (`*`, `?`,
  `!`); and an alias, host name and user that are plain host tokens (no
  whitespace, newline or `%`), a port in range. Anything else is dropped.

A failed `ssh -G` or `ssh-keygen` (no OpenSSH on the client, Windows without
it) sends neither, and the box connects to the URL's host as written. Both are
public, so they ride the source spec in the clear.

### 4. The pool holds the key, and it never enters the box

- A new secret type, `ssh-key`, holds an OpenSSH private key. Its public key
  is derived and stored beside it, and is not secret.
- A binding of an `ssh-key` secret delivers no variable. It delivers an
  identity: the public key and the binding's handle (a sentinel as 26-10-27-880
  defines one, never swapped), pushed to the proxy beside the sentinel set.
  The pool's runtime-config document for the sandbox names the identity by
  its binding, with its route hosts, which the box reads only to say what it
  holds (§8). The handle never reaches the box: only the pool authenticates
  with it, and a box that held one could hand it to a reader that took it
  for a sentinel to swap (a server of an earlier release, below).
- The pool authenticates to the remote with the key itself (§5). It
  authorizes each use against the binding's routes and resolves the key
  through the same `SecretResolver` path a swap uses (the server checks the
  binding stands and applies to the sandbox, and the value is held in the
  pool's memory under the swap cache's rules). Nothing in the box, the
  runtime-config document, or any record on disk holds the private key.
- The pool, not the server: one round trip on a path every swap already
  depends on, and the pool already holds cleartext credentials in memory to
  swap them (`proxy/DESIGN.md`, Sentinel Secret Swapping; 26-10-27-840 §4).

### 5. The pool terminates SSH, as it terminates TLS

- **Which connections.** After a SOCKS connect is dialed, the proxy reads the
  first bytes either side sends. A connection whose client, or whose server
  while the client is still silent, opens with an SSH identification string
  (`SSH-`) is terminated. Anything else is spliced unread, as before. A
  connect to one of the client's passthrough hosts (26-10-31-819) is spliced
  unread whatever it carries, as its `CONNECT` is.
- **To the box, the pool is the server.** The pool has an SSH CA, an Ed25519
  key prepared and kept with its MITM and mTLS CAs. Its public key reaches the
  box in the runtime-config document beside the MITM CA, and the box's
  known-hosts file names it `@cert-authority *` (§2). For each terminated
  connection the pool presents a host certificate the CA signs, with the name
  the box dialed as its only principal and a validity of minutes.
- **The pool spends a key only for a connect the box proved, and only
  toward that connect's own host and port.** The mTLS client certificate
  names the sandbox, but everything that reaches the pool through the box's
  bridges holds it: a nested container, and a `docker build` step, whose
  traffic the build forwarder carries with the sandbox's client
  certificate. A key spent for anything with that identity would be spent
  for a third-party Dockerfile. So the pool gives each sandbox a SOCKS
  credential: a secret derived from the sandbox's ID under a key the pool
  keeps beside its CAs, which the runtime-config document delivers as it
  delivers the mTLS keypair. It is a file only the box's user reads, which
  no nested container or build step is given. `discobox-ssh-proxy`
  presents it on the SOCKS connect it opens (username and password, RFC
  1929), and the pool takes it only from a connection whose mTLS names the
  sandbox it was derived for, checked again against the very client the
  key would be spent for. A terminated session spends a key only when
  the very connect it rides presented that credential, and the pool
  authenticates only to the host and port that connect named, which it
  dialed itself. Inside SSH the box signs in with `none`; what it proves is
  the connect's.
- **The guarantee holds whatever the box's SSH config says.** A relay, a
  nested container the box dials directly or a remote that pipes the box's
  stream onward, reaches the pool only on a connect of its own, and can't
  present a credential it never sees: the personality sends it to the
  pool, over the bridge's Unix socket and inside the bridge's mTLS, never
  into the stream. So an alias whose `HostName` points into the box's subnets, a
  `ProxyJump`, a passthrough host, or a `ProxyCommand` that sends the
  stream elsewhere can each carry the box's SSH to a relay, and the relay's
  own connect still proves nothing. A connect that proves nothing is
  terminated as any other and refused there, before the pool speaks SSH to
  the remote or spends a key, and audited (§6). Before that refusal the
  remote has only the TCP connection the connect opened, which any connect
  to an allowed host already opens. What holds the credential is the box's
  user, the principal a binding is for; a command that user runs with it
  is theirs to choose, as any use of a key they hold is.
- **The credential never crosses the box's loopback.** The egress bridge
  serves the personality a Unix socket in a directory only the box's user
  may enter, beside its loopback port, and the personality sends the
  credential there alone. A nested container started with the host's
  network (26-10-01-425) shares the box's loopback, and with Docker's
  default `CAP_NET_RAW` can capture what crosses it; a fixed credential
  captured there would prove its connects for as long as the box lives.
  It can't reach a socket in the box's file system unless the box's user
  hands it the directory, which is that user choosing, as above. Without
  the socket (before the bridge serves it) the personality connects to
  the loopback port and presents nothing: SSH still reaches the pool, and
  no key is spent.
- **To the remote, the pool is the client.** On a connect the box proved,
  the pool runs the key exchange with the remote over the
  connection it dialed, and checks the remote's host key (below). It then
  authenticates as the user the box named, offering each of the sandbox's
  identities whose routes grant SSH to the dialed host and port (§6), each
  authorized and resolved as in §4, in an order the pool fixes per sandbox.
  The first the remote accepts ends it, and the box's authentication
  succeeds. A remote that accepts `none` succeeds with no key spent. When the
  remote accepts none of them, or the sandbox holds none for the host and
  port, the box's authentication fails, with an SSH banner saying why (§8).
  A remote that accepts a key it then refuses the work for (GitHub takes any
  registered key and checks the repository after) fails the session with the
  key it took: choosing among several keys for one host is open (below).
- **The remote's host key is checked by the pool.** The pool keeps a
  known-hosts record of its own, by host and port, in its proxy's state on
  its disk beside the audit database: the first key a remote shows is
  recorded, and a later different one is refused, the connection closed and
  audited. The remote is asked only for the key types recorded for it, or
  certificates of them, so it can't answer with another type to be recorded
  afresh, and a host certificate is recorded by the key it certifies. Names
  are recorded as the policy reads them, lowercase without a trailing dot.
  This is OpenSSH's `accept-new`, held once per pool rather than by each
  box: the proxy's state is a project's pool's, so the sandboxes of that pool
  share the record, another project's first use never fixes the key one of
  this project's identities is spent against, and each of a project's pools
  keeps a record of its own. A sandbox's identity is spent only on a remote
  whose key the pool has recorded for the dialed name and port.
- **The box's sessions are relayed after authentication, and nothing else.**
  A session channel the box opens is opened on the remote, and its data,
  extended data, EOF and close are carried across, with the requests each
  side makes that the pool names: the box's exec, shell, subsystem, pty,
  environment, window change, signal, break and end of writes; the remote's
  exit status and signal, end of writes, keepalive and flow control. Of the
  box's global requests only those that keep the connection are carried
  (`keepalive@openssh.com`, `no-more-sessions@openssh.com`), and of the
  remote's only `keepalive@openssh.com`. The pool names
  what it carries rather than what it refuses, so everything else is refused,
  each of the box's refusals audited (§6):
  every other channel the box opens, and every channel the remote opens;
  agent forwarding (the box has no agent the remote should reach through the
  pool); forwards in either direction (`ssh -L`, `-D`, `-w`, `-R`, `-X`, and
  the `ProxyJump` hop that rides on one), each refusal audited (§6), since a
  forward would carry the box's traffic past the pool's egress policy to
  whatever the remote reaches, or the remote's into the box; and the
  remote's host-key update (`hostkeys-00@openssh.com`), which names keys the
  box can't prove against the session it holds.

So a key bound to `github.com` (at port 22, the default of §6) is spent only
for the box's own SSH, on a session the pool itself dialed to `github.com:22`
whose host key it has recorded for that name and port, and its signature is
over the pool's own session with that remote, useless to replay on any other
server. What holds is what the record holds: the server that first answered
the pool at `github.com:22`. A listener the box sets up on another port of a
route host (`socat TCP-LISTEN:2222,fork TCP:other:22`) is recorded under
that port, and no route opens it unless a person named it (§6). What doesn't
hold: a first-use record trusts whatever answered first, as OpenSSH's
`accept-new` does, so a host whose first answer at a port was not its own
(an attacker on the pool's path, or one already in control of the name) is
recorded as it answered. Pinning a host's key before first use is deferred
(Alternatives).

A session the pool authenticated with a key opens no forwarding channel:
forwards are refused (above). That is the guarantee, and it is narrower than
keeping the box's traffic inside the egress policy. A command the remote runs
for the box reaches what the remote reaches (`ssh host nc db 5432`, or a
`ProxyCommand` that runs `ssh jump nc %h %p`), as the box's own shell there
would; exec is relayed, since it is what `git` over SSH is. And a client that
withholds its identification string until the server's (the server's word is
enough, §5) is terminated, but one that sends other bytes first is spliced
unread, as any non-SSH SOCKS connection is: it authenticates with what the box
holds, never with a pool key, and its host key is the box's to check.

### 6. Routes and audit

- A route gains an `ssh` block (`secretroute.Route.SSH`), as `body` and
  `websocket` blocks are: a route with one grants SSH user authentication
  with the key on its `Hosts`, at the ports it names (`ssh=auth:22,443`),
  port 22 when it names none, and nothing over HTTP; a route without one
  grants none. A route open on every port of a host would let a listener on
  any other port of it be recorded on first use (§5) and spend the key on
  whatever it relays to, so a route names its ports, and a delegation's
  route is contained by its parent's only on ports the parent opens. An
  `ssh-key` binding's routes are written, requested and approved through the
  credential request flow as any binding's are (`discobox-access request`,
  with the host the box needs).
- A terminated connection's SOCKS rows say what happened on it, each a new
  row sharing the connection's ID: the remote's host-key fingerprint and
  whether it was recorded new, matched or refused; each identity offered, with
  the binding and secret, accepted or refused and why, as a spend in the
  pool's trail; and each exec or subsystem request a session makes, with its
  command (`git-upload-pack 'OWNER/REPO.git'`); and each refused agent or
  port forward, with the host and port, or socket path, a port forward named;
  and each other request of the box's the pool refused, with its type; and a
  session whose connect presented no SOCKS credential (§5), refused.
  The sandbox reads its own rows through the access protocol, as it does its
  HTTP rows (26-10-02-678). That is new to the protocol (0031): it gains a
  read of the box's SOCKS rows beside the HTTP one, which 26-10-02-678
  deferred until an agent was seen failing on one; an agent refused an SSH
  key fails on exactly such a row. The protocol also gains a request to use
  an `ssh-key` secret as an SSH identity, which names no variable, since the
  key is spent at the pool and never delivered (§4).

### 7. What the pool can't terminate needs a key in the box

A session the pool doesn't terminate authenticates with what the box holds,
which is a raw binding of the key (26-10-27-840) that a person grants as
today. Its file under `/run/discobox/raw-secrets/` is named in the box's SSH
config as an `IdentityFile` when the binding says it is an SSH key, in a
`Match host` block (§2) for the route hosts the pool gives the box for it,
which are its passthrough hosts (§8); where else it works, the person names
it (`ssh -i`, or a `Host` block of their own). That is:

- a session to a passthrough host (§5), spliced unread;
- a hop behind `ProxyJump` (`-J`), whose jump host must be a passthrough
  host: `-J` rides a forwarded channel, which the pool refuses on a session
  it terminates (§5), so the jump host's session is spliced unread and the
  second session runs end to end inside it. A hop through a `ProxyCommand`
  that runs a command on the jump host is a session like any other (§5);
- SSH to a host in the box's own subnets (§2), which never reaches the pool;
- a key the pool can't use itself, such as one protected by a passphrase,
  which a person binds raw and whose host is a passthrough host.

What this costs, and what it doesn't do:

- **Passthrough is per host, not per protocol.** A passthrough entry covers
  the host on every port, and a sentinel bound to a passthrough host is never
  swapped (26-10-31-819 §§1, 7). Making a host passthrough so that a raw SSH
  key works there also ends every HTTPS credential swap for it: a
  passphrase-protected key for `github.com` made usable this way leaves `gh`
  and HTTPS git on `github.com` without their tokens. A person who wants both
  binds a key the pool can use instead. An SSH-only splice (a passthrough
  scoped to the `ssh` ports) would remove the cost and is left for a later
  decision.
- **A raw key is never offered to a host the pool terminates.** The box's SSH
  offers it, but the session ends at the pool, which spends only the keys it
  holds (§5). A raw key bound for a host that isn't passthrough is unused,
  and §8 says so.

Hardware-backed keys (`sk-` types) can't be served either way and stay out of
scope.

### 8. What the box says when SSH can't authenticate

The runtime-config document names each identity's route hosts beside its
public key (hosts aren't secret). When `discobox-ssh-proxy` opens a
destination it sends to the pool that no identity's routes cover, it writes
one line to stderr,
which ssh shows, saying the box holds no SSH key for that host and naming
`discobox-access request` as the way to ask for one. A raw key's routes are
named only on the sandbox's passthrough hosts, the one place through the
pool it reaches a remote (§7), so a raw key routed there raises no line. A
destination the personality dials directly (§2) gets no line: the pool
holds nothing for it, and whatever key works there is the box's own. When
the box holds raw keys and none reaches the host, the line adds that a raw
key works only for a passthrough host it is routed to. When the pool can't
authenticate to the remote, its banner to the box says the same, or why the
key it offered was refused, and the reason is in the box's own audit rows
(§6). A box no longer sees a DNS error for an SSH remote.

## Open for implementation

- How the CLI's `ssh -G` behaves for a `Match exec` or other config that runs a
  command, and whether to skip `ssh -G` when the config has one.
- Rotating a sandbox's SOCKS credential. It is derived from the sandbox's
  ID, so it lasts as long as the sandbox and the pool's key do, and works
  only beside that sandbox's mTLS identity.
- The console's and `discobox-access`'s wording when a person grants an
  `ssh-key` request.
- Password and keyboard-interactive authentication to the remote are not
  relayed: a remote that wants them, and no key, refuses the box.
- Choosing among several keys for one host and port. The pool offers them in
  its own order, and the first the remote accepts is used, which is wrong for
  a host that accepts any registered key and checks the work afterwards
  (GitHub with two deploy keys). The likely shape: the box names the binding
  (a `Host` alias whose user or a dedicated option selects it), or the pool
  offers the key whose public half the box's SSH named. A remote's
  `MaxAuthTries` (6 in OpenSSH) also caps how many it is offered.
- How an operator removes a pool's recorded host key for a remote whose key
  changed: today by editing the record on the pool's disk, which takes
  effect on the next connect. A managed pool's operator has no shell there,
  so an API or CLI surface is wanted before such pools hold SSH keys.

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
  code, but the private key sits in the box, and a session the box
  authenticates itself can't be terminated, so the binding's routes come down
  to the SOCKS allow list. It stays as §7's fallback.
- **Forward the client's ssh-agent while attached.** A box works unattended,
  and a forwarded agent offers every key the client holds, for any host.
- **A signing relay**
  ([26-12-02-744](26-12-02-744-a-box-reaches-ssh-remotes-through-its-pools-socks-proxy-and-signs-through-a-relay.md),
  which the owner declined and this replaces): the box's SSH session
  stays end to end, and an agent socket in the box relays each sign request
  to the pool, which signs only user authentication bound to a session whose
  key exchange it watched reach a route host. A TCP relay on a route host
  defeats it: the session it carries is another server's, and the pool signs
  for it (Context). Pinning host keys per route would close that, but then
  the pool checks host keys anyway, and terminating holds the key to a host
  with less: no agent, no session binding, no observation of the key
  exchange, and no dependence on the box's OpenSSH sending one.
- **Terminate only the sessions the pool holds a key for, and splice the
  rest.** The box would trust the CA for some hosts and the remote's own key
  for others, and an SSH session with no key would go unaudited. The owner
  asked for SSH to behave as HTTP does, where every `CONNECT` is MITM'd but a
  passthrough host's.
- **The box authenticates to the pool with `none`** (this design as first
  written): the mTLS identity alone. Everything behind the box's bridges
  holds that identity, build steps and nested containers included, so a
  Dockerfile from anywhere could have spent the box's keys. A per-binding
  key in the box would prove the same thing as the one SOCKS credential,
  with more keys to deliver.
- **Key the host-key record by host across its ports**, rather than limit
  routes to named ports. A host's ports are often different servers
  (`ssh.github.com:443` and `github.com:22` are one, a host's 22 and 2222
  are often not), and a record that refused a second port's key would
  refuse such hosts outright.
- **Check the remote's host key against the lines the client carried (§3)**,
  not a record of the pool's own. Stronger on a first connection, but they
  are per sandbox and reach only the box today, and the pool's proxy would
  need them per client; and only the origin's host has them. Deferred, with
  seeding the record from keys a host publishes (GitHub's API serves its
  SSH keys): revisit if a pool's first-use record is found too weak, or when
  a person needs to pin a host's SSH key before a box first reaches it.
- **Require a person to pin each SSH host first**, as a private-CA HTTPS host
  is pinned (ADR 0149). SSH has no roots to verify against, so every SSH host
  would need a pin before a box's first fetch.
- **Relay the box's own authentication** (its keys through an agent forwarded
  to the pool, or its password) to the remote. That puts a key or a secret
  back in the box, which §4 keeps out.
- **Relay forwards as opened** (this design as first written, on #2158,
  2026-12-10). A box's
  `ssh -L`, `-D` or `ProxyJump` would reach whatever a remote it holds a key
  for can reach, past the pool's egress policy, and `-R` would bring the
  remote's traffic into the box, none of it in the trail. Checking each
  forward's destination against the egress allow list instead would leave
  `-R`, `-w` and a forward's own traffic unread. The cost of refusing:
  `ProxyJump` works only through a jump host that is a passthrough host
  (§7).
- **Authenticate at the server, not the pool.** Another hop on every
  authentication, and a dependency on the control plane being reachable the swap path already
  has a retry window for. The pool already holds swapped values in memory.
- **Prove the box inside SSH, with a user certificate the pool issues it,
  and scope where the box's SSH offers it in the box's SSH config** (this
  design as revised on #2458). The proof travels in the SSH stream, so
  whatever receives the stream can relay it to the pool on a connect of
  its own, and the config is the only thing keeping it from such a server.
  Three rounds each found a path the config missed: a server dialed
  directly, a hop behind `ProxyJump`, an alias whose `HostName` the
  `Match` didn't see, and a passthrough host piping to a helper in the
  box. It also needed an OpenSSH token with a version floor (`%j`) and a
  hand-kept list of default keys. A proof on the connect leaves the config
  nothing to get right.
- **Sign a challenge on the connect (a private SOCKS method), bound to the
  host and port**, rather than present a fixed credential. The connect
  already names the host and port the pool dials. A signature's freshness
  would close the one path a fixed credential has, a reader of the
  loopback, which a nested container on the host's network can be (§5);
  a Unix socket only the box's user reaches closes it too, without a SOCKS
  client and a SOCKS method of the box's own, where RFC 1929 is in the
  client and server it already uses.
- **Send the credential to the bridge's loopback port**, as every other
  connect is. A nested container on the host's network shares that
  loopback and can capture a fixed credential there (§5).
- **Have the bridge check the peer of its loopback port** (its process's
  credentials and mount namespace) instead of a socket. Linux gives a TCP
  peer's process only by walking `/proc` for the socket's inode, racy and
  root's alone; a Unix socket's directory says who may connect with the
  file system's own permissions.
- **Have the pool refuse a proof that came through a nested bridge.** The
  pool can't tell: the bridges carry a nested container's and a build
  step's connections with the sandbox's own mTLS identity, the same as the
  box's (§5). Marking them would change every bridge, and a remote that
  pipes the box's stream to a helper in the box would still pass.

## Consequences

- An SSH remote works in a box for fetch and push once a person binds an
  `ssh-key` secret with an `ssh` route to its host, and its host is on the
  box's allow list. Without a binding, SSH reaches the host and
  authentication fails with a pointer to the request (§8), not a DNS error.
- The proxy terminates SSH on SOCKS connections, as it terminates TLS on
  `CONNECT`s. Its DESIGN.md's "does not inspect tunneled payloads" becomes
  "terminates SSH and splices the rest unread".
- A raw SSH key (§7) works only for a passthrough host or a destination in
  the box's own subnets, and making a host passthrough also ends its HTTPS
  credential swaps. A raw key bound for a
  terminated host is never used, and the box's SSH says so (§8).
- The pool keeps a known-hosts record on its disk. A remote that changes its
  host key is refused from that pool until the record's line is removed
  (Open for implementation).
- What keeps a key from being spent for a relay is the pool's, not the
  box's SSH config (§5): a box whose user rewrites that config, or runs an
  OpenSSH of any release, changes what its SSH reaches but not when the
  pool spends a key. The config's only part is pointing SSH at the
  personality.
- A raw key (§7) is named only for its own route hosts, the passthrough
  hosts it reaches, in a `Match host` block. Using one to a host in the
  box's own subnets, which the pool never sees, takes naming its file
  (`ssh -i`) or a `Host` block of the user's own. A route widened to every
  host names the key for every host, and OpenSSH's default keys are then
  offered nowhere.
- The pool keeps one more key beside its CAs, `socks-credential.key`, which
  every sandbox's SOCKS credential is derived under; like the SSH CA it is
  never reissued, so a credential a box holds stays valid across a pool's
  restarts.
- The box's egress bridge serves a Unix socket for the personality as well
  as its loopback port. A nested container the box's user gives that
  socket's directory, or the credential's file, can prove its connects as
  the box does.
- A pool nested in a box, as a development pool is, reaches an SSH remote
  only when the outer box makes that host passthrough (§2).
- SOCKS connects now follow the pool's upstream egress, which changes them for
  every SOCKS client, not only SSH. On a pool behind an upstream proxy that
  allows `CONNECT` only to some ports (443, as Squid does by default), a
  SOCKS connect to another port (22, 5432) that dialed directly before is
  refused now, with the upstream's answer audited; a host the upstream's
  `NO_PROXY` names is still dialed directly.
- A binding of an `ssh-key` secret and its sandbox assignments carry an
  `ssh_identity` flag where a variable's binding carries its name: an
  identity delivers no variable (§4), so it is keyed by its secret, not by a
  variable.
- Mixed releases, what each side does:
  - A server sends a pool SSH identities and `ssh` routes only when the pool
    says it takes them; an older pool is sent neither, and its boxes' SSH
    has no key of the pool's.
  - A pool sends a box the SSH part of its document (identities, the CA, the
    box's SOCKS credential) only when the box's agent says it takes it; an older
    agent's box has no `ProxyCommand` and reaches no SSH, as before. A box
    of this release on an older pool sends SSH through SOCKS, which that
    pool splices unread: the box checks the remote's key itself (§2) and
    authenticates with what it holds.
  - A pool of this release terminates every SSH session carried over SOCKS.
    Before this release nothing in a box sent SSH over SOCKS unless a person
    wrote a `ProxyCommand` for it by hand; such a session from an older box
    now meets a certificate it doesn't trust, and fails.
  - A server of an earlier release, started on a database of this one (a
    rollback, or beside this one in a rolling upgrade), doesn't know an
    `ssh` route: its route decoder refuses an attribute it doesn't know, so
    a read that loads a binding carrying one fails whole. It can't list
    that project's secrets or work out its sandboxes' grants, so their
    credentials stop reaching their pools from that server, HTTP ones
    included. An older CLI refuses such a route the same way. Nothing it
    does spends the key: an identity's handle never leaves the pool (§4).
    So `ssh` routes and `ssh-key` secrets are made only once every server
    runs this release, and deleted before a rollback. Nothing enforces
    that: a server keeps no record of its peers' releases. Revisit when one
    does.
- A new secret type, a route block, a runtime-config identity list and SSH CA,
  a pool SSH CA and known-hosts record, and a sandbox-agent personality.
  `cli/internal/sandboxcreate`, `sandbox-agent`, `proxy`, `pool-agent` and the
  server's secrets each change their DESIGN.md with the work.
