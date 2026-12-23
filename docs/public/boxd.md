# Running boxes on boxd

[boxd](https://boxd.sh) runs Linux microVMs in the cloud. A `boxd` provider
lets a Discobox server run its pools and boxes there, from any host. The
server needs no public URL, because it opens a channel to each pool's machine.

This page sets one up. It also says what the provider's API key can reach
and who holds it. A provider takes a member key or an org key, and the two
differ in who can reach the machines.
For providers and pools in general, see
[Concepts](concepts.md#providers-and-pools).

## What runs where

- **The server** holds the provider's API key. It uses it to check the
  account, to make, repair and delete each pool's own machine, and, when a
  pool is deleted, to delete every machine and snapshot the pool made.
- **Each pool** runs its pool agent, proxy and builder on one boxd machine of
  its own. It makes a machine for each box, and one more while it builds a
  snapshot that later boxes start from.
- **Each box** runs on a machine of its own. The machine is isolated. Its only
  route out is the pool's proxy, which applies the box's egress policy and
  swaps its secrets' sentinels.

## Prepare a boxd account

Give each Discobox project that has a boxd provider a boxd org of its own,
used for nothing else. The key and the pool machines can reach other machines
in the org (see [What the key can reach](#what-the-key-can-reach)), so
anything else there is in reach of every pool too. That includes another
project's pools: their proxies hold the real values of their boxes' secrets.
Two projects sharing one org share one trust boundary.

Choose the kind of key before you create a pool, because a pool keeps the kind
it was made with:

- A **member key** acts as one member of the org. Its machines are private to
  that member.
- An **org key** (`--kind org`) acts for no person. Every machine it makes is
  shared with the org, so **every member of the boxd org can open a shell on
  every box and on every pool machine**. On a pool machine a member can read
  the org key from the proxy's memory, and the real values of the boxes'
  secrets. Use an org key only if you trust every member of the org with that.
  A committed VM (a snapshot) is visible to the org too, and keeps what was on
  the machine's disk.

The account carries pools only if:

- **the org holds no host-bound secret that reaches the machines.** boxd lets
  a machine reach the hosts such a secret is bound to, whatever the machine's
  egress fence says, so a box could reach them too. With a member key, that is
  a secret of scope `all` or `private`, or one in the key owner's personal
  scope, and the server's check finds them. With an org key, that is a secret
  of scope `all` or `shared`. boxd does not let an org key list secrets, so
  **the server cannot check this for an org key. Check it yourself.**
- **the org's machine limit has room.** Each pool runs one machine for itself,
  one per box, and one while it builds a snapshot. boxd counts stopped
  machines too. A new org without a payment method may have a limit of 2.
  That fits a pool and one box, with no room to build a snapshot, so every
  box provisions from scratch. Add a payment method, or ask boxd for a quota
  of at least 4.

Create an API key, which starts with `bxd_`, with `boxd auth keys create`. For
a member key, run it as the org member Discobox acts as. For an org key, add
`--kind org`. Discobox needs an API key: a pool on an org key given as a
token, rather than an API key, is blocked. Save it to a file only you can
read. The CLI
reads a secret only from a file or from stdin, never from the command line.

## Create the provider

```sh
discobox admin provider create --help=boxd
discobox admin provider create --type boxd --name boxd --driver-region fra \
  --secret driver.apiKey=@boxd-key
discobox admin provider check boxd
```

`--help=boxd` lists the fields of the server you are connected to:

| Field | Flag | What it is |
| --- | --- | --- |
| `driver.apiKey` | `--secret driver.apiKey=@FILE` | The boxd API key. Required. |
| `driver.region` | `--driver-region` | The region the provider's machines and snapshots are in, such as `fra` or `nyc`. Required. The server asks boxd for the region's endpoint. The org must have the region enabled. |
| `driver.addr`, `driver.tokenUrl` | `--driver-addr`, `--driver-token-url` | Advanced: the boxd cluster's endpoints, where the key is sent. Leave them empty for boxd's own. `driver.addr` is the cluster's home endpoint: the region's endpoint is the one it lists for `driver.region`. |
| `base` | `--base` | Advanced: the boxd image a machine is made from; empty is boxd's default. It must have `nft`. Name only an image your account controls: it runs as root on every pool machine. |
| `controlPlaneUrl` | `--control-plane-url` | Where pool machines reach the server. Leave it empty and the server opens a channel to each pool machine instead. |

The pool policy fields (`--help=boxd` lists them) apply as on any provider.
Every `driver` field is fixed while the provider has pools: delete the pools
to change one.

Creating a provider checks only its config. `discobox admin provider check`
asks boxd, with the key, whether the account can carry the provider's pools.
It is the same check the server makes before it makes a pool's machine,
described below. [Concepts](concepts.md#vm-providers-boxd-archil-and-hcs)
explains its answers.

The endpoint fields, `driver.addr` and `driver.tokenUrl`, name where the key is
sent, so the server checks them. Each must be a public host over https, or a
public `HOST:PORT`. A write that sets or changes one must carry `driver.apiKey`
in the same request. So the server sends a key only to an endpoint chosen by
someone who had that key. To allow a private endpoint, such as your own boxd
cluster, the server's operator lists it in `providerEndpoints`
(`DISCOBOX_PROVIDER_ENDPOINTS`).

### Or name it in server.yaml

A server that is set up without anyone running commands can name the
provider in its configuration file instead:

```yaml
projects:
  default:
    providers:
      boxd:
        type: boxd
        config:
          driver:
            region: fra
        secrets:
          driver.apiKey:
            valueFrom: {file: /run/secrets/boxd-api-key}
```

The server reads the key from the file when it starts, and seals it in the
provider's row. `valueFrom: {env: DISCOBOX_PROVIDER_SECRET_BOXD}` reads it
from a variable instead. The variable's name must start with
`DISCOBOX_PROVIDER_SECRET_`. The file never holds the key itself.

Each start makes the provider match its entry. A start with an unchanged
file changes nothing. If a provider named `boxd` already exists, the server
takes it over and keeps its pools and boxes. If that provider has pools,
the entry must state its config as it is. Otherwise the server leaves the
provider alone, and warns which fields differ.

After that, `discobox admin provider update` and `rm` refuse to change the
provider. To change it, or to rotate its key, edit the entry or the key's
file, and restart the server. `discobox admin provider get boxd` shows
`MANAGED BY config`. If the server could not apply the entry, it also shows
why, under `CONFIG CONFLICT`. If you remove the entry, the server deletes the
provider when it has no pools. A provider that has pools is kept, with its
key, and you change it with the CLI again.

You still create the pool after the server starts, as below.

## Create a pool and run a box

```sh
discobox admin pool create boxd --provider boxd
discobox admin pool get boxd
discobox run --pool boxd
```

The pool is ready when `admin pool get` shows it `active`. The first box of a
kind, meaning its harness and setup, provisions from scratch and takes longest.
Behind it, the pool builds a snapshot of that kind on a machine of its own.
Boxes of that kind made after the snapshot is ready start from it. Make the
pool the project's default with `discobox admin pool set-default boxd`.

A box on a boxd pool that sleeps with `discobox-power sleep`, or is paused with
`discobox admin box pause`, is frozen whole. boxd suspends its machine, keeping
its memory and every process. When the box next starts, it carries on where it
was. boxd may bill a suspended machine's memory until it is resumed or stopped.

Before it makes a pool's machine, the server checks the account through boxd's
API. It checks that boxd accepts the key and that the org has the provider's
region enabled. With a member key it also checks that no host-bound secret is
in the org or the key owner's personal scope. The pool fails with the reason if boxd refuses, and waits if
boxd does not answer. A running pool's account is checked again every ten
minutes, which reads the org's machine limit: the pool's `runtime` condition
shows it as `maxMachines`, counting every machine billed to the org, stopped
ones and other members' included. A check that fails then is logged, and the
pool keeps running.

## What the key can reach

The server keeps the key in its database, as it stores secrets (encrypted when
the server has encryption configured). The API, the CLI and the console never
return it. What the pool's machine holds depends on the kind of key.

| Where | Holds | Which reaches |
| --- | --- | --- |
| The server | the API key | with a member key, everything the key's owner can do in the org. With an org key, every machine shared with the org |
| A pool's machine, member key | no key and no stand-in. It authenticates as itself, with the token boxd mints for the machine's owner (the key's owner) | every machine the owner has in the org, other pools' included: list, create, snapshot, run commands in, delete. The org's environment variable values (not secret values). Not API keys, and not its own machine's egress allowlist |
| A pool's machine, org key | a stand-in for the key. The pool's proxy puts the key in its place when the pool agent exchanges it for a token, and does not record the token | with the token, every machine shared with the org, other pools' included. The key is never on the machine's disk |
| A box's machine | no key, and no way to get a token: boxd gives an isolated machine none. Its secrets are sentinels | only what its egress policy allows, through the pool's proxy |

What bounds it:

- **The key** never reaches a box or a build. With a member key it never
  leaves the server. With an org key the pool's proxy also holds it in memory.
- **A member key's pool machine token** lives fifteen minutes, and only the
  pool agent reaches the endpoint that mints it. Deleting the pool machine
  ends its credential: its last token dies within fifteen minutes.
- **The endpoint that mints a machine's token** is blocked for the proxy, the
  builder and every box's traffic, by a rule set on the pool machine. A pool
  machine that cannot load the rule runs no pool.
- **A box** runs code you have not reviewed, on a machine of its own. It
  holds sentinels, never the values, and leaves only through the pool's
  proxy.

What it does not bound:

- **Root on a pool's machine**, such as a build that escapes onto it, has the
  reach above: it could delete or run commands in those machines, and make
  machines of its own. With an org key it can also use or read the key.
  boxd offers nothing narrower for a pool machine. This is why the org should
  be the project's alone.
- **Who may write a provider**, which today is any member of the provider's
  project, can use the key through it, and do more. They cannot read the key
  back, and cannot send it to an endpoint of their own without supplying it.
  But they can set `base`, which is not fixed while the provider has pools, to
  an image they choose. That image runs as root on the pool's machine, so it
  gets the reach above. Copying a project with its providers copies the key,
  sealed, into the new project, whose members then have the same use of it.

## Rotate or remove the key

To rotate the key, create a new one of the same kind in the same org (and, for
a member key, for the same member), then:

```sh
discobox admin provider update boxd --secret driver.apiKey=@new-boxd-key
```

The server takes the new key on its next call to boxd, with no restart. For a
provider named in `server.yaml`, replace the key in its file or variable and
restart the server instead. Pools keep running. A pool on an org key picks up
the new key within a few minutes. Then revoke the old key in boxd.

A key of the other kind blocks the provider's pools. Discobox creates, moves
and removes nothing in a blocked pool, and the pool shows an error that says
to restore a key of the kind it was made with. To change kinds, delete the
pools while the provider still has a key of their kind, change the key, and
create new pools.

A key of the same kind from another org, or from another member, does not
block the pools, but it cannot see their machines. The server makes new
machines, and the old ones keep running in the old account, where Discobox can
no longer delete them. Before you change to such a key, delete the pools.

A server older than the release that added org keys moves a pool on an org key
back to the machine's own token, which cannot run the pool. The pool makes no
boxes until a newer server runs again.

If you think the key leaked, or a pool machine was taken over:

1. Revoke the key in boxd, and set a new one as above. A token already
   exchanged for the old key may keep working for up to an hour.
2. Delete the pools whose machines may be taken over, which deletes their
   machines.
3. In boxd, delete every machine in the org that Discobox did not make, and,
   if the key leaked, every API key you did not create. Either credential
   could have made a machine that keeps minting tokens, or a key.
4. With an org key, also delete the taken-over pools' snapshots, which keep
   what was on the disks.

To remove everything, in order:

```sh
discobox admin box purge BOX...       # every box of the pool, with its machine
discobox admin pool unset-default     # if the pool is the project's default
discobox admin pool rm boxd           # its machine, snapshots and box machines
discobox admin pool ls                # until the pool is gone
discobox admin provider rm boxd
```

A pool with boxes, or the project's default pool, cannot be deleted. `pool
rm` returns before the pool is gone. The server then deletes the pool's
machines and snapshots with the provider's key, and a provider cannot be
deleted while it still has the pool. Delete the key in boxd only after the
provider is gone.

## Upgrading a provider without a region

A boxd provider made before the region was required has no region, and it
stops working. `admin provider check` answers `refused`, `region is required`,
and its pools stay `pending`. The region cannot be added while the provider
has pools, and its pools cannot be deleted either. Deleting a pool removes its
machines through boxd, which this provider cannot reach, so the delete keeps
retrying. Disabling the provider does not change that, since a disabled
provider's pools are deleted the same way. Create a new provider with
`--driver-region`, as above, and new pools on it.

## Upgrading a `vm` provider

On upgrade, a `vm` provider on boxd becomes a `boxd` provider with the same ID,
pools and key. If the server's environment set `BOXD_GRPC_ADDR` or
`BOXD_TOKEN_URL`, those values move into the provider's `driver` fields. It has
no region, so it is then a provider without a region, as described above. See
[Concepts](concepts.md#vm-providers-boxd-archil-and-hcs) for `vm` providers on
other drivers.

If the provider had `deliverProviderKey` on, its pool machines held the key
itself. They lose it at their next reconcile and authenticate as themselves
instead. A copy taken before then still works, so rotate the key, as above.

## Behind an egress proxy

A server behind an egress proxy reaches boxd through it, by name. See
[Concepts](concepts.md#vm-providers-boxd-archil-and-hcs).
