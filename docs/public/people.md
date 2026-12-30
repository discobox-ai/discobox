# Sharing a server with other people

A team can share one Discobox server. Each person signs in with the company's
identity provider and works in projects. A project's admins decide what each
person may do there.

This is optional. A server with no people issuer works as before.

There are two kinds of caller in this page. The operator runs the server and
reaches every project. A person signs in and reaches only the projects they
hold a role in.

## Before you start

You need:

- an identity provider that issues signed OpenID Connect tokens with an
  audience of your choosing. This page uses WorkOS;
- an HTTPS address for people, such as a reverse proxy in front of the
  server's HTTP listener. People cannot use the server's `discobox://`
  address, which admits only enrolled machines;
- an iroh endpoint for yourself. Once people can sign in, you reach the server
  only as an enrolled iroh peer.

Every server sharing one database must be on a release that supports people.

## Set up the server

Do these steps in order. Turning `authRequired` on before you enroll your own
machine locks you out.

1. In `server.yaml`, listen on iroh and on HTTP, then restart the server.

   ```yaml
   listen: [unix://, iroh://, "http://127.0.0.1:18080"]
   ```

2. Enroll the machine you administer from. Print its ID with
   `discobox admin peer id`, then on the server host run:

   ```sh
   discobox admin peer add PEER_ID --name admin-laptop
   ```

3. On your machine, register the server by the `discobox://` address its log
   prints, and check that you can reach it.

   ```sh
   discobox admin remote add 'discobox://SERVER_ADDRESS' --name team
   discobox --server team admin project ls
   ```

4. Set `authRequired: true` in `server.yaml` and restart the server.
5. Point your HTTPS address, such as `https://discobox.example.com`, at the
   HTTP listener.

## Set up WorkOS

1. In your WorkOS environment, register the server's HTTPS address,
   `https://discobox.example.com`, as a resource indicator. Use one that no
   other application uses. The server accepts only tokens whose audience is
   exactly this value.
2. Create a public application for signing in.
3. Find your AuthKit domain's issuer. It is the `issuer` field of
   `https://YOUR_DOMAIN.authkit.app/.well-known/oauth-authorization-server`.
4. Add the issuer to Discobox:

   ```sh
   discobox --server team admin oidc issuer add https://YOUR_DOMAIN.authkit.app \
     --audience https://discobox.example.com --kind people --label workos
   ```

The kind cannot be changed later, and neither can the issuer URL. A person's ID
is built from the issuer URL, so moving to another domain gives everyone a new
ID and no roles.

Anyone who can sign in to this WorkOS environment can use the server: create
projects, and run discoboxes on your default providers. Opening sign-up in
WorkOS opens the server. So does any application in the environment that can
get a token for the server's address. Use a separate WorkOS environment for
Discobox if you don't trust all of them.

## Choose the providers people get

A project's admin cannot add a provider, because a provider can use the
server's machine and your accounts. Mark the provider instances that each
project a person creates gets a copy of:

```sh
discobox --server team admin provider update PROVIDER --default-for-new-projects
```

None is marked until you mark it. The server warns you for some of them:

- With `docker` or `vz`, people's discoboxes run on the server's machine.
  Breaking out of a discobox reaches that machine.
- With `boxd` or `archil`, every project uses one account. Breaking out of a
  discobox can reach other projects' machines in that account.

A project gets a copy, so a change to the provider's credentials needs to be
made in each copy.

## Private addresses

People's settings and discoboxes reach only public addresses. This covers:

- the discoboxes on pools that run on the server's machine (`docker`, `vz`,
  `libkrun`, `wslc`, and Hyper-V), in a project where a person holds a role or
  on a provider copied to a person's project. Their image builds and Git
  sources are limited the same way;
- an OAuth secret's token URL, an explicit pool proxy, and a harness image's
  registry, when a person sets them.

A server with its own `HTTPS_PROXY` reaches token URLs and registries through
it. That proxy decides which names it connects to, and Discobox refuses only a
private address written as one. Limit what the proxy itself reaches.

To let them reach a private service, add its host to `providerEndpoints` in
`server.yaml` as `HOST` or `HOST:PORT`. The list also lets a provider send its
key there.

```yaml
providerEndpoints: [registry.internal.example.com, 10.0.0.5:9443]
```

A pool made before this feature upgrades its agent before it takes a new
discobox that has this limit.

A pool that sends its traffic through an upstream proxy leaves the connection
to that proxy. Discobox refuses a private address, and a name that resolves to
one on the pool. It cannot check a name that only the upstream proxy resolves,
or what that proxy resolves it to, so limit what the proxy itself reaches.

If such a pool's image builds need an upstream proxy on a private address, add
the proxy to `providerEndpoints`. Anyone who can use the pool can then ask that
proxy for any address it reaches, and it decides which ones it serves.

### Link-local and cloud metadata addresses

Every discobox is blocked from link-local addresses (`169.254.0.0/16` and
`fe80::/10`). It is also blocked from three cloud metadata addresses outside
those ranges: AWS's `fd00:ec2::254`, Google Cloud's `fd20:ce::254`, and
Alibaba Cloud's `100.100.100.200`. A cloud machine's metadata service is at
`169.254.169.254`.

The block applies on every pool, whoever made the discobox. Adding one of
these addresses to `providerEndpoints` does not lift the block.

Connections to a literal IP address in those ranges are blocked. Connections
to a hostname that resolves to one of those addresses are blocked too. The
block covers the discobox's own requests, its image builds, and the Git
sources its pool fetches.

Image builds and Git fetches don't go through the pool's proxy, so the pool
blocks them with nftables rules. Some pools can't load those rules:

- A pool with no `nft` command, or without permission to load rules, logs a
  warning. Its image builds and Git fetches then run without the block.
- A pool on cgroup v1 logs a warning that downloads the image builder makes
  itself are not blocked. One example is a URL that a Dockerfile downloads
  with `ADD`.

A pool limited to public addresses treats a missing `nft`, a failed rule load,
and cgroup v1 as errors. That pool builds and fetches nothing until the rules
load.

A pool behind an upstream proxy lets that proxy resolve hostnames. Discobox
blocks a link-local or metadata IP address written in a request. It can't see
where the upstream proxy resolves a hostname. Block link-local addresses in
the upstream proxy as well.

A discobox that is not limited to public addresses can still reach private
addresses outside these ranges.

## Sign in

The CLI has no sign-in command yet. Get a token from your identity provider,
put it in a file, and pass `--token-file`. The token must be requested for the
server's address: send `resource=https://discobox.example.com` with every
request to the provider, refreshes included.

This script signs in to WorkOS with a device code. It needs `curl` and `jq`.
The first token from a device code does not carry the server's audience, so the
script refreshes it once.

```sh
#!/bin/sh
set -eu
domain=https://YOUR_DOMAIN.authkit.app
client=YOUR_CLIENT_ID
resource=https://discobox.example.com

meta=$(curl -fsS "$domain/.well-known/oauth-authorization-server")
device=$(curl -fsS "$(echo "$meta" | jq -er .device_authorization_endpoint)" \
  -d client_id="$client" -d scope="openid offline_access" \
  --data-urlencode resource="$resource")
echo "Open $(echo "$device" | jq -er .verification_uri_complete)"

token_url=$(echo "$meta" | jq -er .token_endpoint)
until token=$(curl -fsS "$token_url" -d client_id="$client" \
    -d grant_type=urn:ietf:params:oauth:grant-type:device_code \
    -d device_code="$(echo "$device" | jq -er .device_code)" \
    --data-urlencode resource="$resource" 2>/dev/null); do
  sleep "$(echo "$device" | jq -r '.interval // 5')"
done
token=$(curl -fsS "$token_url" -d client_id="$client" \
  -d grant_type=refresh_token \
  -d refresh_token="$(echo "$token" | jq -er .refresh_token)" \
  --data-urlencode resource="$resource")

umask 077
mkdir -p "$HOME/.discobox"
echo "$token" | jq -er .access_token > "$HOME/.discobox/token"
echo "$token" | jq -er .refresh_token > "$HOME/.discobox/refresh-token"
```

Access tokens expire quickly. Refresh the token the same way, with the saved
refresh token, and rewrite the file. The CLI reads the file for every request.

A connection a person holds open, such as an attach, an event stream, or a tunnel, ends when the token it was opened with expires. Refresh the token and start it again.

Then point the CLI at the server:

```sh
export DISCOBOX_SERVER=https://discobox.example.com
export DISCOBOX_TOKEN_FILE=$HOME/.discobox/token
discobox admin whoami
```

`whoami` prints your user ID. A project's admin needs it to add you.

## Create a project

Anyone signed in can create a project and becomes its admin.

```sh
discobox admin project create my-team
export DISCOBOX_PROJECT=PROJECT_ID
discobox admin provider ls
discobox admin pool create main --provider PROVIDER
discobox admin pool set-default main
```

`discobox run` uses the project's default pool. Without one, pass `--pool`.

People name their project by ID or name. The `default` project belongs to the
operator, so set `DISCOBOX_PROJECT` or pass `--project`.

## Share a project

A `project_admin` adds people by their user ID, changes their role, or removes
them.

```sh
discobox admin project member set my-team USER_ID --role project_member
discobox admin project member ls my-team
discobox admin project member rm my-team USER_ID
```

A project always keeps at least one `project_admin`. The operator counts as
`project_admin` in every project.

## Choose a role

| Role | What it allows |
| --- | --- |
| `project_view` | Read the project. No secret values, discobox output, why a discobox failed, environment values, harness file contents, recorded traffic, or source. |
| `project_member` | Also create discoboxes, and do anything in their own: terminals, files, ports, and source. |
| `project_admin` | Also everything else: settings, pools, secrets, harnesses, members, and everyone's discoboxes. |

Only a `project_admin` gives a discobox more access: its secrets and bindings,
its Discobox API access, its egress rules, and its passthrough. A member asks,
and an admin approves. A member's discobox is never given a secret's raw value,
and cannot adopt or lead another person's discobox into one.

### Who to make a member

Make someone a `project_member` only if you trust them with the whole project.

- A pool's discoboxes usually share one virtual machine or host, and the
  boundary between them is weaker than the boundary around it.
- Discoboxes on one pool share the build cache and the agent memory kept for
  each source. Keep raw secret bindings on pools that only admins use.
- A secret bound to the project or a harness reaches every member's discobox
  with no approval. Its routes limit where it can be sent, not what it is used
  for.

Roles do not cover SSH. SSH access to discoboxes stays the operator's.

## Remove someone

Remove them from each project they belong to:

```sh
discobox admin project member rm my-team USER_ID
```

Their next request is refused, and their open terminals, event streams, and
port connections end within 15 seconds. Their discoboxes can no longer call
the Discobox API or be given secrets.

Their discoboxes keep running. An admin archives them:

```sh
discobox --project PROJECT_ID ls
discobox --project PROJECT_ID rm BOX
```

To stop someone from signing in at all, delete them in the identity provider.
Deactivating a WorkOS organization member does not stop them signing in.

## Upgrading and rolling back

Everyone who was already in a project becomes its `project_admin`.

Add a people issuer only after every server sharing the database is upgraded.
The server refuses otherwise. Before rolling back to a release without people
support, delete the people issuer, because an older server cannot apply these
rules:

```sh
discobox --server team admin oidc issuer ls
discobox --server team admin oidc issuer rm ISSUER_ID
```

Deleting it ends what people hold open and removes their ability to sign in.
Their roles stay in the database.

## Moving from Discobot

Discobot was a separate front end that signed in its own users and passed
their requests to Discobox. Discobox no longer accepts its requests. The server
answers 401 to every request that carries the `X-Discobot-Assertion` header.

Before you upgrade:

- If `authRequired` is on, make sure you can reach the server as an enrolled
  iroh peer. A Discobot key no longer counts as a way in. With `authRequired`
  on, no iroh endpoint in `listen`, and no trusted workload issuer, the server
  does not start.

  If your machine is not enrolled yet, `discobox admin peer add` cannot enroll
  it while `authRequired` is on. Run `discobox admin peer id` on your machine,
  and add the ID it prints on a line of its own to `authorized_ids` in the
  server's data directory. The data directory is `dataDir` in `server.yaml`.
  Then add `iroh://` to `listen` and restart the server. To remove the machine
  later, delete its line from the file. `discobox admin peer rm` does not.
- Remove `discobotPublicKey` from `server.yaml`. For one release the server
  ignores the key and logs a warning. The release after that does not start
  while the key is in the file.
- Remove the `DISCOBOX_DISCOBOT_PUBLIC_KEY` environment variable. The server
  no longer reads it, and does not warn about it.

Discobot's users lose access when the server is upgraded. If several servers
share a database, Discobot keeps working through each server that is not yet
upgraded. To give the users access again, set up an identity provider as this
page describes.

Each person has a new user ID once they sign in, and Discobox does not match it
to their Discobot ID. As the operator, add them to the projects they used.

Adding a person to a project limits that project's discoboxes to public
addresses if their pool runs on the server's machine. The limit also covers
discoboxes that are already running. If they use a private Git server or
registry, allow its host first, as in [Private addresses](#private-addresses).

```sh
discobox --server team admin project ls
discobox --server team admin project member set PROJECT_ID USER_ID --role project_admin
```

Projects, discoboxes, and history that Discobot's users created stay as they
are, under their old user IDs. No project role limits those discoboxes, and
they keep the secrets they were given. The SSH keys that Discobot's users added
still open the project's discoboxes for someone connecting through your
enrolled machine. Review both in each project, and remove what you no longer
want. Discobox does not record who added an SSH key, so go by its name and
fingerprint:

```sh
discobox --server team --project PROJECT_ID ls
discobox --server team --project PROJECT_ID rm BOX
discobox --server team --project PROJECT_ID admin ssh-key ls
discobox --server team --project PROJECT_ID admin ssh-key rm KEY_ID
```
