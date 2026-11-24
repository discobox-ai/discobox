# sandboxuser

The identity a sandbox process runs as: the type, the precedence between the
layers that describe it, and the vocabulary for saying which parts of it a
caller needs.

Decision records: [ADR 0025](../../docs/adr/0025-the-sandbox-user-is-one-contract-resolved-inside-the-sandbox.md)
(the rules), [ADR 0033](../../docs/adr/0033-user-resolution-is-one-layered-resolver-with-declared-gaps.md)
(where they live), [ADR 0141](../../docs/adr/0141-a-sandbox-account-is-created-with-an-id-the-guest-gives-accounts.md)
(the ids a sandbox account may be created with), [ADR 26-11-12-060](../../docs/adr/26-11-12-060-a-macos-sandbox-account-takes-uids-from-501.md)
(macOS's), [ADR 0145 §5](../../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)
(where there are no POSIX ids, a sandbox has one account).

## Why it is in the root module

Completing an identity means reading the image's own `/etc/passwd` and
`/etc/group`. Only code inside the sandbox can do that, so completion lives in
[`sandbox-agent/runuser`](../../sandbox-agent/runuser/DESIGN.md) and this package is
the half that is safe everywhere else.

The split is load-bearing, not tidy. `pool-agent` imports this module and
*cannot* import `sandbox-agent`, so "the host must not resolve" is enforced by
the build graph rather than by a rule someone has to remember.

```mermaid
graph TD
    SU["sandboxuser<br/>(root module)<br/>type · precedence · Fields"]
    SC["sandboxconfig<br/>(root module)<br/>manifest User = alias"]
    RU["sandbox-agent/runuser<br/>completion vs /etc"]
    PA["pool-agent<br/>Merge only"]
    EX["sandbox-agent/boot · execs<br/>(terminal via execs)"]
    SU --> SC
    SU --> RU
    SU --> PA
    RU --> EX
    PA -. "cannot import" .-> RU
```

## The API

| Name | What it is |
| --- | --- |
| `User` | The identity. Ids are `*int64`; `GroupName` is the primary group by name, exclusive with `GID`. |
| `Layers{Image, Manifest, Request}` | The descriptions, most general to most specific: the image's own account, `sandbox.json`, one exec/terminal call. |
| `Merge(Layers) User` | Precedence only, per facet. No lookups. |
| `Named` · `NamesIdentity` · `NamesPrimaryGroup` · `NamesGroups` | Whether a layer says anything, overall or per facet. |
| `Fields` · `Credential` · `Complete` | Which fields a caller requires. `Credential` is uid+gid+groups (enough to `setuid`); `Complete` adds name and home. |
| `UnresolvedError` · `Unresolved` | A required field that could not be determined, naming it. Built by `runuser`. |
| `(*User).Validate` | Rejects the one in-layer contradiction: both `GID` and `GroupName`. Checked at every edge a user crosses: sandbox create (inside `ValidateAccount`), the pool agent's create request, `runuser.Resolve` and boot. |
| `(*User).ValidateAccount(goos)` · `AccountIDsFor` · `AccountIDs` | The stricter check for a sandbox's own user, which sandbox create applies for the sandbox's platform (its pool's; an undeclared one is Linux). Where the guest gives its accounts ids (`AccountIDsFor`), naming an account needs its uid, the uid is 0 or in the guest's range, and the gid is in that range or the guest's one other group: Linux 1000–60000 and root's 0 ([ADR 0141](../../docs/adr/0141-a-sandbox-account-is-created-with-an-id-the-guest-gives-accounts.md)), macOS 501–60000 and `staff`'s 20 ([ADR 26-11-12-060](../../docs/adr/26-11-12-060-a-macos-sandbox-account-takes-uids-from-501.md)). Refused, never clamped; the client picks a usable id for the sandbox's guest. A home must name a directory below the root by `sandboxpath.Paths.Rooted`, the reading the pool gives it. If the pool omitted the supplied home, the sandbox would resolve the account home itself. Off Linux the one-account rule holds as well (`ValidateOneAccount`), less the ids on macOS; Windows has none. `DefaultGID` is the group the guest would give a new account: its own on Linux, `staff` on macOS. Exec users are checked only by `Validate`, and off Linux by `ValidateOneAccount` as they resolve. |
| `DefaultAccount(goos)` | The account sandbox create records when the create names none, or names an empty one ([ADR 26-11-19-859](../../docs/adr/26-11-19-859-sandbox-create-supplies-an-account-and-a-handle.md)): on Linux `discobox`, uid and gid 1000 (the guest's first ordinary ids), home `/home/discobox`, so a sandbox runs as root only when asked to; none (`ok` false) on macOS and Windows, whose template provides the one account. |
| `HasPOSIXIDs(goos)` · `(*User).ValidateOneAccount(goos, account)` · `OneAccountError` · `SameAccount` | Whether a platform runs processes by uid and gid (Linux only), and the rule where it does not: the sandbox has one account, so a layer may name that account by name — in any case, as `SameAccount` compares — and nothing else: no other user, uid, primary group, group set or home directory, not even the account's own home, which is the account's to have. `account` is empty where it is unknown (the control plane). The refusal names the field and the platform; it is never ignored. |
| `(*User).Clone` · `ID` | Deep copy that trims strings; pointer to a known id. |

## The three facets

An identity is three independent choices, each taken whole from the most
specific layer that names it:

| Facet | Fields | Crosses an identity change? |
| --- | --- | --- |
| Who to run as | `Name`, `UID`, `HomeDirectory` | — |
| Primary group | `GID` or `GroupName` | **No** |
| Supplementary groups | `AdditionalGroups` | Yes |

Choosing each facet whole is what makes a partial request expressible: "the
usual user, but in group `docker`" and "the usual user, plus these groups" each
say something about one facet and nothing about the others.

The primary group does not outlive the identity above it — inheriting a gid
across a change of user would run user A's process in user B's default group.
Supplementary groups do, deliberately: they describe what the *sandbox* may
reach rather than who it is, so naming a user must not silently strip them.

## Single-account platforms

Switching between accounts by uid, gid and group is Linux's: `HasPOSIXIDs` is
true there alone. A macOS or Windows sandbox has one account, which its
template provisions and its manifest names, and runs every process as it
([ADR 0145 §5](../../docs/adr/0145-a-sandbox-declares-its-platform-and-a-non-linux-one-is-a-vm-template.md)).
The type does not fork: a layer there may name that account and nothing else
(`ValidateOneAccount`), and inside the sandbox
[`runuser`](../../sandbox-agent/runuser/DESIGN.md) applies that per build.

The one exception is sandbox create on macOS: that account has POSIX ids
([ADR 26-10-09-106 §5](../../docs/adr/26-10-09-106-disco-vm-is-a-pool-runtime-and-the-server-runs-its-machines.md)),
so `ValidateAccount` takes them, judged by macOS's range, and still refuses a
group set, a group by name and a home. A Windows account has no ids, so its
create names the account alone. How a create's ids meet the account the
darwin base VM already has is not settled yet (ADR 26-11-12-060, Deferred).

## Rules

- **One predicate.** `Named` (and the per-facet `NamesIdentity` /
  `NamesPrimaryGroup` / `NamesGroups`) is the only test for "did this layer say
  anything". Adding a field to `User` means teaching that function, not five
  call sites.
- **Absent is nil for an id.** Never `0` (which is root), never `-1`. `-1`
  appears only as an argument to `chown(2)`, whose own vocabulary it is. A
  string field is absent when empty after trimming, so whitespace never reads
  as present.
- **An empty group list is not a choice.** Groups are all-or-nothing, so "none
  named" inherits and only a non-empty list replaces.
- **Merge cannot guess**, because it cannot look anything up. That is the point
  of it being a separate function from `runuser.Resolve`.
