---
name: verify-recipes
description: This repository's recipes for verifying a change at runtime inside a discobox — a CLI or console (TUI) change against the running `task dev` loop (opening the console in an isolated tmux, signalling it, forcing a real out-of-memory kill), the nested-Docker runc wrapper (runcca / the sandbox agent's `runc` personality) via docker run and kind, the pool proxy (`proxy/`) by driving traffic from a box of the dev pool, a pool behind a TLS-terminating edge (`wss` tunnels), the sandbox's DNS stub and nested-Docker name resolution, the runtime-config intake the pool delivers to its sandboxes, a pool route such as the asset API called as the dev pool (minting its assertion), a box's fetches from `assets.discobox.internal` (the pool's bundle cache), feature provisioning (bundle trees, provision.json, placeholders) in a dev box, a Docker pool's box (provisioning, enrollment, an in-place re-apply) and the server's release manifest export, a pool build (`docker build` in a box through the shared builder, its registry at `registry.discobox.internal`, a build through a tunnel), the files API (a box's `.../files/*` routes, curled through the dev server, and the CLI's uses of it), a harness launcher (`harness/<id>/launch.sh`) run with its real CLI against a stand-in model server, what a box's program reports over OSC 7501 (driving a primary terminal headless, real Claude Code in a dev box, a fake OSC-aware outer terminal for the console), the sandbox event stream (`discobox events` and its SSE route: resume, reset, a forced prune), `discobox notify` and the console's bell (a stand-in API and session D-Bus, no box needed), the pool VM guest itself booted under QEMU with vhost-vsock (its units, `discobox-vsock-guest`, its Docker over VSOCK), and a change to a skill (`.agents/skills`, or one from the discobox-ai/skills skills source) via a headless agent in an isolated HOME. The generic `verify` skill (from the discobox-ai/skills skills source) reads it first and records what it learns here; Claude Code's built-in `/verify` does not know this name. Use when verifying a change to the discobox console, its terminal guard, anything reached from bare `./build/discobox`, a harness's launcher, the runc wrapper, the pool proxy, the DNS stub, the runtime-config intake, a pool route, a pool's box or its bundle, or a skill.
---

# Verifying the console

Read `.agents/skills/verify-recipes/driving-task-dev.md` first: the dev loop is
already running, and every CLI call needs `--server http://127.0.0.1:8080`.
Confirm `build/discobox` is newer than your last edit before driving it.

## Open the console

`discobox console` opens the console without creating a box and reaches
`runConsole` (and the terminal guard it starts). Bare `discobox` prints help.

```bash
tmux -L verify new-session -d -s v -x 150 -y 40 -c "$PWD" \
  "env -u DISCOBOX_SERVER PS1='\$ ' bash --norc --noprofile"
tmux -L verify send-keys -t v './build/discobox --server http://127.0.0.1:8080 console; echo "exit=$?"' Enter
tmux -L verify capture-pane -p -t v
```

The console is `pgrep -f '^./build/discobox --server'`; its guard is
`pgrep -f 'admin console-guard'` (`pgrep -f` also matches your own tool shell,
so filter it out). The leader followed by `q` quits it normally.

## Gotchas

- `sudo` works without a password in the box.
- A real kernel OOM kill: `sudo mkdir /sys/fs/cgroup/<name>`, move the pane's
  shell (`tmux list-panes -F '#{pane_pid}'`) into its `cgroup.procs`, open the
  console, then set `memory.swap.max` to 0 and lower `memory.max` to a few MB.
  Without the swap limit the kernel swaps instead of killing. `rmdir` the
  cgroup after the tmux server is gone.
- bpftrace is not installed: `nix build --no-link --print-out-paths
  nixpkgs#bpftrace`. Inside a box, `args->pid` on a tracepoint is the host's
  pid, not the box's.
- `sudo pkill -f <pattern>` kills your own tool shell when the pattern is in
  its command line; kill by pid instead.
- Kill the tmux server (`tmux -L verify kill-server`) when done.
- The console's heap: run it as `GODEBUG=gctrace=1 ./build/discobox ... 2>$S/gc.log`
  and read the live heap (`A->B->C MB`, C) from the last lines; RSS keeps
  freed pages. For a before/after, build the baseline from `git archive HEAD
  | tar -x -C $S/base` and run both consoles attached to one box at once.
- A copy (drag with SGR mouse sequences sent by `send-keys -l $'\e[<0;X;YM'`,
  `32;` to drag, a lowercase `m` to release) goes out as OSC 52: the box has no
  clipboard tool, so `tmux -L verify set -g set-clipboard on` first and read it
  with `show-buffer`. The wheel is `$'\e[<64;X;YM'` (up) / `65` (down).
- A paste (an image path dragged on, imagepaste.go) is a bracketed paste sent
  raw: `tmux -L verify send-keys -t v -l $'\e[200~/path/shot.png\e[201~'`.
  Open the box's workspace with `attach <sbx_id>` (it takes the ID, not the
  name), and read what landed with `sha256sum /tmp/discobox-paste/*` typed
  into the box's shell. The box has no wl-paste/xclip, so a Ctrl-V there only
  shows the fallback; a real image needs a real PNG signature (`clipimage`
  sniffs the bytes).
- On a box that has just booted, `new -H shell` can answer "harness config
  not found" until the image watcher has built that harness; the server seeds
  it on its next restart. Build a binary to run into `/tmp`, not `/dev/shm`
  (mounted noexec).
- A change in a module outside the checkout (a `replace` to `../../<fork>`)
  is not rebuilt by the loop: build the console yourself with `go build -o
  $S/discobox ./cli/cmd/discobox`, and expect the image watcher to fail on
  that path until the replace names a pushed version.

# Verifying `admin ssh-config --write` and `admin uninstall` (the user's ssh_config)

Both edit `~/.ssh/config`, so give each run a home of its own under the
scratchpad. An install is a state directory: two `XDG_STATE_HOME`s sharing one
`HOME` are two installs.

```bash
H=$S/home; mkdir -p $H/.ssh
env -u DISCOBOX_SERVER HOME=$H XDG_CONFIG_HOME=$HOME/.config XDG_STATE_HOME=$S/stA \
  $S/discobox --server http://127.0.0.1:8080 admin ssh-config --write
```

- Keep `XDG_CONFIG_HOME` at the real one: that is where the dev server's
  credentials are. Each fresh state directory enrolls a new key in the dev
  project. Remove them after with `admin ssh-keys ls` / `admin ssh-keys rm <id>`.
- Hold the ssh_config lock from outside with `flock $H/.ssh/.discobox-ssh-config.lock sleep N &`
  (`flock(1)` takes the same `flock(2)` the CLI does).
- `admin uninstall` stops every local server it can reach, so run it under
  `env -i PATH=$PATH HOME=$U USERPROFILE=$U` with every `XDG_*_HOME`,
  `XDG_RUNTIME_DIR` and `TMPDIR` under `$U`, `DISCOBOX_SERVER_ADDRESS=`, and
  `--server unix://$U/none.sock`. It reads its yes from stdin after printing
  the plan, so `{ sleep 1; <edit>; echo y; } | ... admin uninstall` acts
  between the plan and the answer.

# Verifying that the server moves what harness save-back saved (ADR 26-12-18-506)

"The move" is the server job that turns what harness save-back saved into
each harness config's file overrides and bound secrets. No dev server holds
save-back's data any more, so you test the move against a database that an
older release wrote.

`go tool task release:validate-harness-migration CANDIDATE=<tag>` tests the
move end to end. It saves files and logins on v0.19.5, then upgrades the
server. It checks that each config keeps the saved files as file overrides
and the saved logins as bindings. It also checks that a plain reset keeps
them (`test/harness-migration/README.md`). This task needs a published tag.

To test a change before a tag is cut, run `go test
./server/internal/resources/harnessconfigs -run TestTheMove`. The test runs
the move against a store. It also runs an older server beside a new one.

# Verifying a harness launcher with its real CLI (`harness/<id>/launch.sh`)

No box and no account needed: run the launcher itself in an isolated tmux,
with the real CLI on PATH (`npm install --prefix $S/clis <pkg>`), each
pointed at a stand-in OpenAI-compatible model server
(`.agents/skills/add-harness/probing-a-cli.md`, A fake model, has each CLI's
setting). The server's request log shows which prompts reached the model;
the pane shows what the user sees.

- Give each run a fresh `HOME` and work directory, and type it as the runtime
  does: `sh launch.sh --resume fix the failing tests`. Stub only image paths:
  a `sudo` shim that execs its command, the Codex trust line's
  `sudo -n flock …` made `true`, `opencode-credentials sync` made `true`, and
  the opencode launch plugin pointed at `harness/opencode/launch-plugin`.
- Before and after: `git show HEAD:harness/<id>/launch.sh` is the baseline.
- omp needs `PI_CONFIG_FILES=harness/omp/discobox.yml` or its setup wizard
  stalls the launch. Copilot needs `COPILOT_OFFLINE=true
  COPILOT_PROVIDER_BASE_URL=… COPILOT_MODEL=…` and an empty `GH_TOKEN`.
- omp keeps a per-terminal breadcrumb (`~/.omp/agent/terminal-sessions/`),
  and `--continue` honours a fresh, never-written session recorded there
  over every older one: clear it between runs, or `--continue` opens empty.
- Codex starts an app-server daemon per `CODEX_HOME`; one left behind after
  its home is deleted fails the next start ("app server did not become
  ready"). Kill it (by pid) before reusing the path.
- A CLI's own extra requests (title generation, a follow-up) also carry the
  prompt: count the turns on screen, not the requests.

# Verifying what a box's program reports (OSC 7501, terminal queries)

No attach needed: drive a `d run -d -H shell --no-source` box's primary with
`d send <id> "<cmd>" && d send-key <id> Enter` and read it
with `d capture <id> --trim`; the shim's record is
`d admin box get <id> -o json | jq '.runtime.agentStatus.sessions[]'` (`ls`
lags it by the 15s poll). `d cp` scripts into `/tmp`.

- A report from a shell builtin or a script that exits is dropped at once: the
  shim drops a group's live records when it leaves the foreground, and an
  interactive shell makes every command its own job. Hold the foreground —
  `bash -c 'printf "\e]7501;state=blocked\e\\\\"; sleep 3600'` — and quote by
  writing a script file instead of nesting quotes through `send`.
- A query's answer: in the box, `stty raw -echo; printf '\e]7501;?\e\\\e[c';
  read -r -t 3 -d c r; stty sane; printf '%q\n' "$r"` shows what came back and
  in what order. Attached from tmux, the DA1 part is tmux's (`?1;2;4`).
- Real Claude Code: `d cp` this box's `claude` binary
  (`/usr/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe`),
  `~/.claude/.credentials.json` (a sentinel the outer proxy swaps) and
  `~/.claude.json` in, accept the trust dialog (`Down Enter`), and run with
  `--permission-mode default` to get a permission prompt. Leave it with
  `/exit` Enter: two `C-c` sent a second apart did not exit it, and the next
  `send` became a prompt it acted on. `d wait <id> --until done --until idle --until error --until
  blocked` returns on its turn's end or its prompt.
- The console speaks OSC 7501 only to a terminal that answers its probe, and
  tmux does not. Run it under a Python `pty.fork()` stand-in that answers
  `\e]7501;?` (and DA1), logs every `\e]7501;` the console writes, and plays
  timed keys (`\x1b[A` focuses the list, `\r` opens a box, `\x01q` quits)
  and `os.system` calls (`d send`) to change the box mid-run.

# Verifying the sandbox event stream (`discobox events`, ADR 26-10-29-316)

Follow it two ways at once: `curl -sN http://127.0.0.1:8080/api/projects/default/events > $S/raw.sse &`
for the frames, and `d events` in a `tmux -L verify` pane for the CLI. Then
drive a `d run -d -H shell --no-source` box through `stop`, `start`, `rm`
and `admin box purge` (it takes `</dev/null`, no `--yes`).

- A program state: `d cp` a script that holds the foreground (the OSC 7501
  section above). Pairs are joined by `:`, not `;` —
  `printf "\033]7501;state=%s:kind=%s:app=x\033\\" "$1" "$2"; sleep 3600` —
  and a `;` report is dropped whole, silently.
- Resume and reset: `curl -sN -H 'Last-Event-ID: N'`. To force a prune, age
  the events in the dev database and wait for the sweep's scan (≤60s):
  `sqlite3 .tmp/discobox/discobox.db "update sandbox_events set at = replace(at, '<today>', '<3 days ago>')"`,
  then watch `select * from sandbox_event_log` for `pruned_through`.
- An edit rebuilds and restarts the server under a running `d events`: it
  should reconnect and print nothing twice.

# Verifying `discobox notify` and the console's bell (ADR 26-12-02-939)

Both need a box that files a request. With the dev loop up: `d run -d -H
shell --no-source -p x`, `d rename` it (so the notification's name is shown
to be the listed one, not the handle), then `d exec <box> --
discobox-access request -name N -env-var V -hosts H -justification '...'`
for each request; `d rm` and `admin box purge` deny them afterwards. For
the paths one box cannot reach (a refusal on several boxes, a server
restart, a reset), drive the real binaries against a stand-in API instead:
a small Python `ThreadingHTTPServer`
that answers `/api/projects`, `/api/projects/<p>`, `.../sandboxes` (and
`.../sandboxes/<id>` for the listed name), `.../approval-requests`,
`.../secret-rejections` from a JSON file, and `.../events` by tailing a file
of SSE blocks you append to. Strip a leading `/api` in the stand-in: the CLI
sends the other paths without it, and its event stream with it.

- **The desktop:** `dbus-daemon --session --address=unix:path=/tmp/vbus.sock
  --fork --print-pid`, then a 20-line godbus program that exports
  `Notify(s u s s s as a{sv} i)` on `/org/freedesktop/Notifications`, owns
  the name and prints each call: that is the notification as sent. Kill it
  to see the bell fallback. Kill the daemon by its pid afterwards.
- **Run it isolated:** `XDG_CONFIG_HOME`/`XDG_STATE_HOME` of your own, or it
  follows every server in your `servers.json` and takes your real
  `notify.lock`. `--server http://127.0.0.1:<port> --project <p> notify`.
- **The bell** is not in a `tmux capture-pane`: send stderr to a file and
  count `\a`. For the console, run it under `script -q -f -c '...' FILE`
  and count `\a` bytes; a ring is a lone BEL between frames, not an OSC
  terminator. The console rings nothing until its first listing, inbox and
  refusals reads land, and polls every few seconds: wait ~10s per step.

# Verifying the runc wrapper (runcca, the agent's `runc` personality)

The installed wrapper is `/opt/discobox/bin/runc`; dockerd and containerd call
it for every container. It is the sandbox agent's `runc` personality: a
symlink to the agent, which dispatches on `argv[0]`
(`sandbox-agent/cmd/discobox-sandbox-agent/runc.go`). Point the link at a
build, drive `docker run`, then put the original back.

```bash
S=<scratchpad>
(cd sandbox-agent && CGO_ENABLED=0 go build -o $S/discobox-sandbox-agent ./cmd/discobox-sandbox-agent)
cp -P /opt/discobox/bin/runc $S/runc.orig   # the link, or an older image's file
sudo ln -sf $S/discobox-sandbox-agent /opt/discobox/bin/runc
docker run --rm -e HTTP_PROXY busybox:1.36 sh -c 'env | grep -i proxy | sort'
sudo cp -P --remove-destination $S/runc.orig /opt/discobox/bin/runc   # always restore
```

An image from before the fold ships a standalone wrapper file there, and its
agent has no `runc` personality: restore what was there, never a fixed link.

- Run the same commands against the original wrapper first, as a baseline.
- Inputs: `/etc/discobox/proxy/bridge.json` (root-only, loopback forwarder)
  and `/run/discobox/proxy/nested-forwarder.json` (bridge forwarder). To get
  the "forwarder unpublished" state, `sudo mv` the second one aside and restore it.
- `--network host` and `--network container:X` exercise the namespace cases.
- End to end with kind: `GOBIN=$S/bin go install sigs.k8s.io/kind@v0.30.0`,
  `kind create cluster --name <n> --wait 0`, then
  `docker exec <n>-control-plane crictl pull docker.io/library/alpine:3.20`.
  kind forwards the caller's proxy env into the node, so its containerd's env
  (`/proc/$(pidof containerd)/environ`) shows what the wrapper left there.
  Delete the cluster afterwards.

# Verifying the sandbox's DNS stub (`sandbox-agent/dnsstub`, nested DNS)

Wait for the image watcher to export the platform bundle (its log's `built
platform as …/build/assets/discobox-platform/<hex>.tar`, and the server's
platform moving) and the box to be pinned to it (`d admin box get <id> -o json
| jq .config.platformBundleDigest`), then `d run -d -H shell --no-source -p
x`; the agent a box runs is its platform pin's, delivered at every start. In the box (`d exec <id> -- ...`): `sudo
iptables -S INPUT` shows the stub's rule, and `docker run --rm busybox:1.36
ping -c1 -W2 example.com` on the default bridge, a user network, one with
`-o com.docker.network.bridge.name=X`, and `--network host` shows nested
resolution (busybox `nslookup` prints no addresses for single-label names;
`ping`'s first line does). What resolved: `d admin audit dns --discobox <id>
--since 15m`.

- The box has no `nslookup`: `docker cp` `/bin/busybox` out of a `docker
  create busybox:1.36` and run `busybox nslookup`.
- A neighbor on the dev pool's sandbox network (`docker run --network
  discobox-sbnet-<pool> --cap-add NET_ADMIN`, routing `169.254.53.53` via the
  box's `eth0`) never reaches the stub here: the host Docker's internal-network
  rule (`ip daddr != <subnet> iifname br-… drop`) drops it first, even with the
  stub's rule deleted. To exercise the stub's rule itself, in the box: `ip
  netns add probe`, a veth whose box end is named `eth9` (dropped) or `nst0`
  (answered), route `169.254.53.53` through it, and `ip netns exec probe
  busybox nslookup example.com 169.254.53.53`; the rule's counter (`iptables
  -L INPUT -v -n`) moves only for `eth9`.
- `sudo systemctl restart discobox-proxy-bridge.service` re-runs the stub's
  claim; the rule must stay single.

## Machine resolver takeover without a provider key

Exercise `proxy-bridge --dns` in a dedicated privileged container of the sandbox
base image, with the built sandbox-agent mounted in and a `bridge.json` naming a
fixture pool over mTLS. Put that pool on a Docker network under a provider-host
alias so `127.0.0.11` resolves it. Inside only this fixture container, unmount
Docker's `/etc/resolv.conf` bind and replace it with a regular file naming
`127.0.0.11`; Docker's normal bind mount cannot be replaced by rename and tests
the provider-wins path instead. Set `dnsSystemResolver: true` in the egress
bridge config. Confirm `getent` uses the stub's answers, the provider host itself
gets SERVFAIL through the stub, and proxy requests still connect to the pool.

Restart the bridge while the file still names the stub, rename a provider file
over it, and repeat enough rewrites to hit the three-writes-per-minute limit.
After yielding, another provider nameserver change must update
`/var/lib/discobox/provider-resolver.json` without changing `resolv.conf`.
With the flag disabled, restart and confirm the original file or symlink is
restored. Preserve bridge logs before deleting the fixture containers and network.
This proves the bridge behavior; the real provider's rewrite source and whether
takeover holds belong to the separate live provider session.

# Verifying the pool proxy (`proxy/`)

The dev pool's container runs it as `discobox-pool-agent proxy`, built from
this checkout by the image watcher. Confirm the running binary has the change
(`docker exec <pool> grep -c '<new string>' /usr/local/bin/discobox-pool-agent`)
and that the process started after the build (no `ps` in the image: walk
`/proc/*/cmdline`, `stat -c %y /proc/<pid>`).

- Drive it from a `-H shell` box: its `HTTPS_PROXY` is the box's bridge to the
  pool proxy, and `SSL_CERT_FILE` trusts the MITM CA. `d cp` a static binary in
  for anything the image lacks (python3, perl, curl are there).
- An origin on this box at `172.17.0.1:<port>` may not be reachable: on a
  dev pool whose proxy `NO_PROXY` is only `127.0.0.1,localhost,::1,discobox-pool-proxy`
  (check `/proc/<proxy pid>/environ` in the pool container) it leaves through the
  outer discobox's proxy and answers `502 ... connect: connection refused`, and
  adding it to `/etc/discobox/proxy.env` does not help (seen 2026-11-17, #1282).
  The pool's own loopback is refused by design. Everything else leaves through the
  outer discobox's proxy — older code, HTTP/1.1-only MITM — so a public endpoint
  cannot show what the dev pool proxy sends upstream, but the audit row does
  (`swapped_secret_ids`, blocked reason; `python3` + `sqlite3` on the pool's
  `.../pools/<pool>/audit.db`). `api.anthropic.com` answers `401` to any fake
  `x-api-key`, which drives the refused-credential retry: `d run -d -H shell
  --no-source -s ANTHROPIC_API_KEY=sk-ant-api03-fake@api.anthropic.com -p x`.
- The pool's control-plane credential (the resolve token, a `401` from the
  control plane): write a copy of the pool's `resolve-context.json` (in the
  pool container, under `/var/lib/discobox/proxy/projects/<p>/pools/<pool>/`)
  with a forged `token`, `mv` it into place, drive a request, and put the
  agent's file back. The resolver reads the file on every ask. The agent
  rewrites it 20 minutes (wall clock) after its own last mint, whatever is in
  the file, so a forged one stands only until then: note the file's mtime
  before you forge it and finish inside that window. Snapshot the agent's file
  again for each run; an older copy may hold a token past its 30 minutes.
- To reach an origin of your own anyway, run it as a container on this box's
  Docker (`docker create busybox`, `docker cp` a static binary in, start it;
  its IP is `172.17.0.x`) and add that IP to the proxy's `NO_PROXY`. Editing
  `proxy.env` is not enough: write `NO_PROXY=` and `no_proxy=` to another file
  in the pool container, name it with `EnvironmentFile=` in a drop-in under
  `/etc/systemd/system/discobox-proxy@.service.d/`, then `systemctl
  daemon-reload` and `systemctl restart discobox-proxy@a` (or `@b`, whichever
  runs). Afterwards remove your two files only; `sockets.conf` in that
  directory is the pool's own.
- The proxy's heap: `DISCOBOX_SERVER=http://127.0.0.1:8080 go tool task
  dev:pool-pprof PROCESS=proxy PROFILE=heap` (without the variable, a box's shell
  asks the outer discobox and gets a `403`). The pool needs profiling on. The dev loop's default pool has it; turn it on
  for another with `d admin pool update <pool> --profiling`.
- A self-signed TLS origin is refused (`502`, audited `blocked / policy`) until
  trusted: `discobox-access trust HOST:PORT --justification "..."` in the box, then
  `d trust request approve <treq>`.
- What the proxy saw: `d admin audit http --discobox <id> --since 10m`;
  bodies with `--discobox <id> --body http_N --part request|response`
  (`--body` alone errors). `--host 172.17.0.1` matched nothing.
- A swapped credential needs a binding and a sentinel in the box: `d secret
  create`, then `d secret bind <secret> <box> --as ENV`, or a request from the
  box approved from outside (below); a command started after the binding
  carries it in its variable. Nothing judges it; its secret's routes
  (`d secret update --route ROUTE`, one per flag: `[METHODS ]HOSTS[PATHS][
  graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][ ssh=auth[:PORTS]][ git=fetch,push]`, a host exact, `*.h` beneath
  it, `*` any host; `d secret create --help` explains it) and the
  binding's (`--route`) are what refuse it — every list must allow a request.
- A harness credential's 401 (the refused-credential band, a harness secret's
  `rejectionScope`) needs a box of a harness that declares secrets, holding
  one. Bind a fake `d secret create` token with `d secret bind <secret>
  --harness <slug> --as <ENV>`, then `d run -d -H <slug> --no-source -p x`. A `-s ENV=value` secret is
  bound to the box at create with the route `*` (ADR 26-10-27-939), and
  `-s ENV=value@HOST` with that host's (the create's output says which); an
  unswapped sentinel also gets a 401, so check the audit row's secret
  column. Sentinels are in
  the box's `/run/discobox/secrets/secrets.json` (root). What was recorded:
  `curl 127.0.0.1:8080/api/projects/<project>/secret-rejections`.
- The control plane's judgment of a refusal (renewal, cooldown, generation)
  without an upstream: `d secret create --type oauth --token-url
  http://127.0.0.1:<port>/token ...` against a local token endpoint that logs
  each refresh, bind it to any box, read the sentinel from the loop's
  `.tmp/discobox/discobox.db` (`sandbox_secrets.sentinel`), and POST
  `{"sandboxId","sentinel","host","outcome":"rejected"[,"valueGeneration"]}`
  to `/api/pool-agent/<pool>/sandbox-secret-rejections` as the dev pool (minted
  with the `secret:resolve` scope, [below](#verifying-a-pool-route-as-the-dev-pool-the-asset-api-any-pool-agentpoolid)).
  The token endpoint's log says what was renewed; `secret_rejections` in the
  same database what was recorded. A generation is the secret's ID, a dot,
  and base36 of `secrets.value_updated_at` in Unix microseconds.
- A variable rebound to another secret (`admin binding create --replaces`,
  `secret request approve --replaces`, or the console choosing another saved
  secret): read the box's variable before and after with `admin exec create
  <box> -- sh -c 'echo $VAR'` (same sentinel), and drive a request to a route
  both secrets share before and after; `admin audit http --discobox <id>`
  names the secret swapped in each (SECRETS column), so the old one's cached
  value is seen dropped. `admin binding events --secret <either>` shows the
  one `rebound` event.
- A harness bundle's manifest reaches the server only when the image watcher
  has rebuilt it (`.tmp/discobox-dev-images.json` names a new tag). If it never
  does, a build in the chain is failing and retried every 15s: read the
  `docker build` command from `/proc/<pid>/cmdline` and run it under a
  throwaway tag to see the error.
- A secret's routes (ADR 26-10-02-924): `d secret create --token X --route
  172.17.0.1/ALLOWED/**`, `d secret bind <secret>
  --harness shell --as ENV` (a binding's own `--route` narrows further), then
  `d run -d -H shell --no-source -p x`. `d secret bound <box>` shows every
  route list a variable is held to. A plain-HTTP origin on `0.0.0.0` echoing the
  `Authorization` header shows swaps; `curl --path-as-is` keeps `..` and
  `%2F` as sent. The pool's per-sentinel routes are in
  `/var/lib/discobox/proxy/projects/<project>/pools/<pool>/secrets.json` in
  the pool container. A route change shows as a `sandboxSentinels` job in `d
  admin job ls`. `docker pause` of the pool makes deliveries hang rather than
  fail, and the dev loop restarts a pool left paused (~25s).
- A box's proxy record (its `clients`, `routes`, `egress` and `gateways`
  entries in that `secrets.json`): give it an egress level with `d admin box
  update <id> --egress-deny-by-default --egress-allow HOST`. To lose the record
  as the orphan reaper does, rewrite the file without the box's keys (`jq
  del(...)` on this box, then `docker exec -i <pool> sh -c 'cat > F.tmp && mv
  F.tmp F'`). The reaper spares a material record
  (`…/pools/<pool>/sandboxes/<id>`) younger than 15 minutes; `touch -d` it
  older, then `docker rm -f` the box's container, to see a reap ~5s later.
- Clean up: `d rm <id>`, `d secret rm <name>`, stop origins by pid.
- No dev pool up (the sandbox base image will not build), or the dev
  harness and platform bundles missing (an isolated server then fails on
  `has no harness to run`) → embed the real `proxy` package instead. Write a
  scratchpad module (`replace` the repo and goproxy's fork as the root `go.mod`
  does, copy `go.sum`, `GOWORK=off`) whose `main` calls
  `proxy.PrepareCertificates` and `proxy.NewServer` on `proxy.DefaultConfig()`,
  then either:
  - `bridge.New` for a plain `http://127.0.0.1:<port>` to point `HTTPS_PROXY`
    at; trust the MITM CA with `--cacert` (curl) or `PERL_LWP_SSL_CA_FILE`
    (LWP, extrepo). An origin on loopback is dialed directly (trust its CA
    through the process's `SSL_CERT_FILE`); anything else chains through the
    outer proxy, which the proxy picks up from the environment. To drive it
    with `gh` or another Go client, put the origin on this box's own IP
    (`hostname -I`, listed in the allowlist), not loopback: Go never proxies
    a loopback URL, and this box's `no_proxy` covers 127.0.0.1 for curl
    (`NO_PROXY= no_proxy=`). The box's IP is in the outer `NO_PROXY`, so the
    proxy dials it directly; this is how an untrusted origin's 502 is
    reached, which a dev pool box cannot show (the outer proxy refuses the
    certificate first, and its own 502 comes back as an exchange).
  - or serve `ControlHandler()` on a port and drive it over mTLS with
    `curl --noproxy '' --proxy https://127.0.0.1:<port> --proxy-cert/--proxy-key/--proxy-cacert`
    (the box's `NO_PROXY` covers 127.0.0.1) — the route for audit, cache, or
    spool behavior.

  For a cacheable blob, the origin must send `Docker-Content-Digest` or an OCI
  media type, or the content-aware arm refuses it. Either route leaves the
  pool-agent, server, and CLI relays unexercised.

# Verifying a pool behind an edge (`pkg/wstunnel`, `wss` pool URLs)

No provider sets `DISCOBOX_POOL_TUNNEL_URL` (ADR 26-10-23-719), so switch the
dev pool's proxy unit by hand and run a stand-in edge inside a `-H shell` box:

- Pool: append `DISCOBOX_POOL_TUNNEL_URL=wss://edge.test` to
  `/etc/discobox/proxy.env` (keep a copy), then `docker exec <pool> sh -c
  'kill -9 <pid>'` (no `kill` binary; find the pid by walking `/proc/*/cmdline`
  for `discobox-pool-agent proxy `). The unit restarts (`Restart=on-failure`)
  and logs `pool tunnels serving addr=[::]:17090`. Restore the copy and kill
  again. Listening ports: read `/proc/<proxy pid>/net/tcp{,6}`, not the
  container's own `/proc/net`.
- Edge: a ~30-line Go `httputil.ReverseProxy` with a self-signed `localhost`
  cert, run in the box with the proxy env unset, to
  `http://discobox-pool-proxy:17090`; log each request's path and `Upgrade` to
  count tunnels. The box's `/tmp` is a tmpfs `docker cp` cannot write: pipe
  files into `/var/tmp` (`docker exec -i <c> sh -c 'cat > /var/tmp/f' < f`).
- Bridge: a copy of `/etc/discobox/proxy/bridge.json` with `wss://localhost:8443/tunnel/{proxy,credentials,dns}`,
  its own `listenAddress` and a loopback `dnsListenAddress`, run as
  `SSL_CERT_FILE=<system bundle + edge cert> /opt/discobox/current/features/core/discobox-sandbox-agent proxy-bridge --config <copy> --dns`.
  `curl --proxy` it; the pool's `admin audit http|dns` shows the box's ID.
- Credentials: the agent's relay reads the real `bridge.json`, and its intake
  rewrites that file when the agent restarts, while its system roots load only
  at start: append the edge cert to the bundle, restart
  `discobox-sandbox-agent.service`, then edit `credentialsUrl`.

# Verifying a skill change (`.agents/skills`, discobox-ai/skills)

The surface is an agent loading the skill. Install it the way
`sandbox-agent/terminal/skills.go` does — the image's skills (this repository
has no `.discobox/skills` to follow them) into both `.claude/skills` and
`.agents/skills` of an isolated `HOME` — and run a headless agent in a throwaway repo built to reach
the changed instruction. A changed `.agents/skills/<name>` is a project skill:
the harness reads it from the repo it runs in, so copy it into the throwaway
repo's `.agents/skills/` and link `.claude/skills -> ../.agents/skills` there,
as this repository does: Claude Code reads only a repo's `.claude/skills`
(a run with the skill in `.agents/skills` alone did not list it). The shared
SDLC skills (`commit`, `develop`, `test-fix`, `orchestrate-issues`, ...) are
not here: they come from the discobox-ai/skills skills source and are changed
in that repository. Verify one the same way, copying its directory from that
checkout (in a discobox, the skills source's checkout its skills are linked
from).

```bash
S=<scratchpad>; H=$S/home; mkdir -p $H/.claude
cp ~/.claude/.credentials.json ~/.claude/settings.json $H/.claude/; cp ~/.claude.json $H/
for d in .claude/skills .agents/skills; do mkdir -p $H/$d
  cp -r /usr/local/share/discobox/skills/. $H/$d/; done
# in a throwaway git repo holding the scenario:
env -u CLAUDECODE -u CLAUDE_CODE_ENTRYPOINT -u CLAUDE_CODE_SESSION_ID -u CLAUDE_PID \
  -u CLAUDE_CODE_MESSAGING_SOCKET -u CLAUDE_CODE_MESSAGING_TOKEN -u CLAUDE_CODE_CHILD_SESSION \
  -u CLAUDE_CODE_SESSION_ATTENDED -u CLAUDE_CODE_EXECPATH -u CLAUDE_EFFORT \
  HOME=$H claude -p '/<skill>' --model sonnet --dangerously-skip-permissions \
  --output-format stream-json --verbose > $S/run.jsonl
```

- The box's credential file is a sentinel the proxy swaps, so copies of it
  authenticate; the unset `CLAUDE_CODE_*` variables keep the run from
  attaching to your session.
- Prove which copy loaded by grepping `run.jsonl` for a phrase only the new
  text has. A personal `~/.claude/skills/<name>` outranks Claude Code's
  built-in of the same name.
- Read what it did from the `tool_use` entries
  (`jq 'select(.type=="assistant") | .message.content[]'`) and the repo's
  `git status`, not only its final report.
- Baseline against the original (the built-in, or the skill at `HEAD`) on an
  identical copy of the repo before calling a behavior a regression.
- `discobox-monitor` keeps instances and its queue under `$HOME/.discobox`,
  so the isolated `HOME` has its own. Seed a scenario with `HOME=$H
  discobox-monitor enable …`. Nothing runs a seeded instance, because the
  agent reconciles only the real home, so `status` says `starting`. Write
  `{"state":"running",…}` to `$H/.discobox/monitors/state/<name>/status.json`
  for it to say `running`. Grade the choice of watch from the `tool_use`
  entries (`Monitor` vs a background `Bash`, `pop --follow` vs a `tail`/`sleep`
  loop). Prove delivery separately, in your own session, against the real home.
- A narrow rule (one tag step, one section) needs no full run: prompt
  `Read .claude/skills/<name>/SKILL.md and do ONLY <step> for <state>`, with
  the state seeded in `$H/.discobox/meta.json`, and read the file afterwards.
- `orchestrate-issues/orchestrate.sh` (in discobox-ai/skills) runs against the dev server with a
  `discobox` link to `./build/discobox` first on `PATH`, any `GH_TOKEN` and a
  stub `gh` there too for its GitHub reads, and `ORCH_DIR` in the scratchpad
  holding a `workers.tsv` row for a box made with `./build/discobox run -d
  -H shell <dir>` (the dev project has no default harness). `rm` only
  archives it; `discobox admin box purge <id>` removes it.

# Verifying `discobox-access` in a dev box (request, wait, list)

Every command goes to the dev loop through `d()` from
`.agents/skills/verify-recipes/driving-task-dev.md`
(`d() { ./build/discobox --server http://127.0.0.1:8080 "$@"; }`): a bare
`discobox` reaches the outer discobox API, where a fake secret and a forever
binding do not belong.

A `d run -d -H shell --no-source -p x` box talks to the dev pool agent and
server, but its in-image `discobox-access` can lag the checkout: `grep -c
'<new string>' $(command -v discobox-access)` in the box. If it does, build
`CGO_ENABLED=0 go build ./access/cmd/discobox-access` and `d cp` it to
`<box>:/tmp/`.

- A `-H shell` box whose provisioning failed (`/run/discobox/provision.json`
  `"state": "failed"`, as on 10-27: `read features of
  …/discobox-harness-shell: … no such file or directory`) has no
  `discobox-access`, no `discobox`, and no SFTP, so `d cp` fails with
  `subsystem request failed`. Stream a static build in through an exec's
  stdin: `base64 -w0 BIN | d admin exec create -i <box> -- sh -c 'base64 -d >
  /tmp/BIN && chmod +x /tmp/BIN'`. Build the CLI with `CGO_ENABLED=0 go build
  ./cli/cmd/discobox`: `build/discobox` links a Nix interpreter the box lacks.
- Approving needs a secret: `d secret create --name N --route H --token fake
  --max-binding-ttl forever` (the default cap is 1h, so a longer `--for` is
  refused without it), then `d secret request approve <sreq> --secret N
  [--for 2w|forever]`; it makes a binding on the asking box.
- A granted request binds the credential's variable in the box: a command
  started after the binding has it (`echo ${N:+set}`), one already running
  does not until it runs `eval "$(discobox-access env)"`.
- Clean up: `d rm <id>`, `d admin box purge <id>`, `d secret rm N`.

## The pool's control plane unreachable (an `unavailable` answer)

- The box's relay takes only an mTLS pool URL (`credentialsUrl` must be
  https, vsock, unix or wss), so a plain-HTTP stand-in for the pool is
  refused; break the real pool instead.
- The pool's proxy dials the control plane's unix socket from
  `DISCOBOX_CONTROL_PLANE_URL` whatever `resolve-context.json` says, and keeps
  that connection alive: editing the file, or hiding the socket under a
  running proxy, changes nothing.
- For a Docker pool on the local socket: in the pool container, `mount
  --bind <empty dir>` over the directory of the socket that
  `DISCOBOX_CONTROL_PLANE_URL` in `/etc/discobox/proxy.env` names (it follows
  the server's `XDG_RUNTIME_DIR`), then `kill -9` the `discobox-pool-agent
  proxy` pid (walk `/proc/*/cmdline`); the unit restarts it unable to dial.
  `discobox-access list --json` in the box then answers `unavailable` with
  the pool's `dial unix …` sentence. `umount` it afterwards; the proxy dials
  afresh on its next call.

## A request from a box, and its approval forms

- A pool provisioned from the released pool bundle
  (`ghcr.io/discobox-ai/discobox-pool-agent-bundle:latest`, an isolated
  server's default) drops any protocol field newer than the release. Use the
  isolated server below with the dev loop's `DISCOBOX_POOL_AGENT_BUNDLE`,
  `DISCOBOX_AGENT_BUNDLE` and `DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE` from `.env`.
- With no `shell` harness bundle, `go tool task build:harness-stub-bundle`,
  then `admin harness create --bundle discobox-harness-stub:local`;
  `new -d -H stub`. A bundle only the host's daemon holds is not one the
  asset API can serve a pool (it reads the dev manifest's layouts, or a
  registry), so point the server at a dev manifest whose `bundles` list the
  stub's exported layout.
- File one from inside the box with `discobox-access request` (the box's
  `discobox-access` is the platform bundle's, so a rebuilt platform bundle
  carries a change to it, at the box's next start). To send the server a body
  the CLI would refuse, post the agentcreds `RequestBody` with `curl --data
  @/tmp/req.json $DISCOBOX_CREDENTIALS_URL/v1/credentials/requests` after
  `d cp req.json <box>:/tmp/`.
- A shell function `d` does not reach `timeout`; zsh does not split `$D`
  either. Put the CLI and its `--server` in a two-line script.

# Verifying a server/API change against an isolated server

The `task dev` loop's server is the user's; run a second one from your own
build rather than reconfiguring it. `discobox-server` takes no flags and
starts for real, so isolate everything first.

```bash
S=<scratchpad>; SOCK=$(mktemp -d /tmp/v.XXXX)   # sockets: short path, see below
(cd server && go build -o $S/discobox-server ./cmd/discobox-server)
env -i HOME=$HOME PATH=$PATH DISCOBOX_ENV_FILE=$S/empty.env \
  DISCOBOX_DATA_DIR=$S/data DISCOBOX_STATE_DIR=$S/state \
  DISCOBOX_CONFIG_DIR=$S/config DISCOBOX_CACHE_DIR=$S/cache \
  DISCOBOX_SERVER_LISTEN=unix://$SOCK/s.sock,http://127.0.0.1:18471 \
  $S/discobox-server > $S/server.log 2>&1 &
until curl -s 127.0.0.1:18471/api/projects | grep -q '"id"'; do sleep 1; done
```

- Name a `unix://` socket of your own in `DISCOBOX_SERVER_LISTEN`: otherwise
  the default socket is added, which the dev loop may hold. Unix socket paths
  over ~100 bytes fail with `bind: invalid argument`, so a scratchpad path is
  too long; use `/tmp`.
- It needs a reachable Docker API (`initialize app` fails otherwise) and
  creates a real pool per project: `discobox-vm-pool_<id>` containers,
  `discobox-pool-pool_<id>-docker` and anonymous volumes, and
  `discobox-sbnet-pool_<id>` networks. Remove only those named for *this*
  server's pool IDs, read from its own API (`GET /api/projects/<id>/pools`)
  before stopping it. Never select by the `discobox-vm-pool_` prefix or by
  what is new since a snapshot: the dev loop recreates its own pool
  containers at any time, and on 10-08 a snapshot diff removed its default
  pool's container.
- `$!` of a backgrounded shell function is the subshell, not the server.
  Stop the server by its own pid (`pgrep -f $S/discobox-server`) *before*
  removing its pools, or it recreates them.
- The server's config file is found by XDG (`~/.config/discobox`), not
  `DISCOBOX_CONFIG_DIR`; none there means defaults plus your env. Name one of
  your own with `DISCOBOX_CONFIG_FILE=<file>` in its env; a file that fails
  to load exits 1 before anything is created.
- With no `encryption.provider` (`DISCOBOX_ENCRYPTION_PROVIDER`) and no
  `DISCOBOX_ENCRYPTION_KEY`, secret values are stored unsealed.
- Its pool is provisioned from the released pool bundle
  (`ghcr.io/discobox-ai/discobox-pool-agent-bundle:latest`), not your
  checkout's, so anything the pool agent gained since the last release is
  absent. Add the dev loop's `DISCOBOX_POOL_AGENT_BUNDLE` and
  `DISCOBOX_AGENT_BUNDLE` from `.env` to the env above.
  For every dev image and bundle at once — sandbox base, pool, platform and
  harnesses, the in-box `discobox` CLI included — make `DISCOBOX_ENV_FILE` a
  copy of the `DISCOBOX_DOCKER_*`, `DISCOBOX_PLATFORM_BUNDLE`,
  `DISCOBOX_HARNESS_*` and `DISCOBOX_DEV_DOCKER_IMAGE_*` lines of the
  checkout's `.env`.

- No `task dev` loop in the box, so no exported bundle at all: give it a
  published release's instead. Put `DISCOBOX_PLATFORM_BUNDLE=ghcr.io/discobox-ai/discobox-platform:<tag>`
  and `DISCOBOX_HARNESS_SHELL_BUNDLE`, `DISCOBOX_HARNESS_CLAUDE_CODE_BUNDLE` and
  `DISCOBOX_HARNESS_CODEX_BUNDLE` (`ghcr.io/discobox-ai/discobox-harness-<slug>:<tag>`)
  in its `DISCOBOX_ENV_FILE`, with `<tag>` the newest release tag
  (`git describe --tags --abbrev=0 --match 'v[0-9]*' origin/main`;
  a bare describe can return a `vm/vN` guest tag). Pass `HTTPS_PROXY`,
  `HTTP_PROXY` and `NO_PROXY` through the `env -i`. A `DISCOBOX_CONFIG_FILE`
  must exist, even empty. It is up in under a minute and enough to drive any
  pool or project route.
- To exercise a stored-row migration, write the old value with `sqlite3
  $S/data/discobox.db` while the server is stopped and read it back right after
  start: built-in harnesses are re-seeded and pools re-reported within seconds,
  which overwrites what you planted on them.
- It exits at start (`project … has no harness to run`) until it can read at
  least one harness bundle: a layout the image watcher exported, which it
  finds through the dev loop's `DISCOBOX_HARNESS_*`, `DISCOBOX_PLATFORM_BUNDLE`
  and `DISCOBOX_DEV_DOCKER_IMAGE_*` lines in its `DISCOBOX_ENV_FILE` (above).
  A `:local` bundle only the daemon holds seeds, but no pool can be served
  it; on a fresh box wait for the watcher's first export. It also exits that way, every harness failing on
  `platform bundle: inspect bundle "discobox-platform:local"`, when the image
  watcher process predates the tree it watches (a `go run` does not rebuild
  itself) and so has never built the platform bundle. The dev loop's own server
  exits the same way then (`wnb-run-failed.txt`). Restarting the watcher
  half alone fixes both: inspect the watcher, its ancestors and their process
  groups with `ps -o pid,ppid,pgid,args`. The watcher can share a process group
  with the entire `task dev` loop; do not kill that group. Terminate only the
  compiled `discobox-docker-image-watch` leaf process, wait for its
  `discobox-dev-lock docker-image-watch` wrapper to exit and release the lock,
  then run its Taskfile command (`dev:docker-image-watch`) in a dedicated
  background session from the repo root. The current `dev` dependencies do
  not enable Task's `failfast`, so the server dependency remains running when
  the old watcher exits; recheck that before using this procedure if the
  Taskfile changes. The new watcher rebuilds, writes `.env`, and the
  server restarts onto it. Without restarting the
  user's loop: start from a copy of its database instead
  (`sqlite3 .tmp/discobox/discobox.db ".backup $S/data/discobox.db"`, then
  `DATABASE_DSN=sqlite3://$S/data/discobox.db`), whose harnesses are already
  seeded. Delete from `pools`, `sandbox_provider_instances`,
  and `reconcile_dirty`, clear the projects'
  `default_pool_id`: the copy then never touches Docker, and never collides
  with the loop's pools, which share its IDs.
- A pool of a VM kind (`vm/boxd`) with no boxd reachable, for what create or
  import decides by a pool's kind: on that DB copy, `admin provider create
  --type boxd --config '{"driver":{"apiKey":"x","region":"fra"}}'` and `admin pool create`,
  stop the server, then `sqlite3 … "UPDATE pools SET image_kind='vm/boxd',
  platform='linux/amd64', state='active'"`. Create and import are judged
  against that row; the box then fails on boxd being unreachable, which is
  the environment, not the change. For a before/after, build `main`'s server
  from `git archive <base> | tar -x -C $S/main-src` (no worktree) and start
  it on its own copy of the same database.
- A pool route on that server, with no real pool: see the no-Docker case
  under [Verifying a pool route as the dev pool](#verifying-a-pool-route-as-the-dev-pool-the-asset-api-any-pool-agentpoolid).
- To race new intent against a pool's first reconcile (supersede paths):
  `admin pool create`, then `admin pool rm` ~3s later — `EnsurePool` of a
  Docker pool takes ~10s, so the delete lands mid-run. Watch `admin job ls -o
  json` (`.jobs[]`, by `resourceId`) for `attempts`/`error` and the log for
  `reconcile failed`. List outputs are wrapped (`.pools[]`, `.providers[]`).

- The CLI's `run` against it enrolls an SSH key and adds
  `Include ~/.local/state/discobox/cli/ssh/<project>/config` to `~/.ssh/config`;
  remove that line and directory when you clean up.
- To lose a create mid-request (the pool agent replaced under it): start
  `new -d --no-source -H shell` in the background, poll the new box's
  `runtime.provisionProgress.phase` every 0.1s, and `docker restart -t 0` (or
  `stop`, then `start` later) *your* pool's `discobox-vm-pool_<id>` on
  `preparing_volumes` or `waiting_for_agent`. A fixed delay misses: a create
  takes a second or two once the sandbox base image is on the pool. The server logs
  `pool agent went away during a sandbox create` to stderr, so to
  `$S/server.log` as started above. Sandbox containers
  are siblings on the host's Docker, so one already booted survives the restart.

## Against a release's published images and bundles

The dev loop's boxes apply the bundles its watcher exported. To drive a
release's published bundles instead, build the checkout's server with the
release's pins — the `-X` flags
of `SERVER_LDFLAGS` in `Taskfile.yml`, `REGISTRY=ghcr.io/discobox-ai`,
`PIN_TAG=<a published tag>` — and start it as above, adding `HTTPS_PROXY`,
`HTTP_PROXY` and `NO_PROXY` from your own env to the `env -i`: the server
resolves bundles itself and otherwise cannot reach ghcr.

- A box from a bundle has its harness only once provisioned: wait with
  `admin exec create <id> -- discobox-provision wait <harness>`
  (it fails until the platform's core lands; retry).
- If a nested box's `apt-get` hangs on `Connection failed [IP: 127.0.0.1
  17008]`, check the bridge and the pool's upstream proxy separately. Compare
  proxy variable names in the pool's `/proc/1/environ`, its agent's environment,
  and `/etc/discobox/proxy.env`. If PID 1 has the settings but the agent does
  not, check the agent unit's `PassEnvironment`: switching Docker pools from
  an agent entrypoint to systemd lost this inheritance. If PID 1 also lacks
  them, investigate the outer runc injection and bridge instead. CONNECT and
  TLS success alone do not prove the pool can reach an upstream origin.

## The CLI's autolaunch, as a systemd user unit

A box has no user manager, so the autolaunch falls back to executing the
server directly, which inherits the whole environment and hides anything the
unit path would drop. Bring one up first (all of it is under `/run`, gone with
the box):

```bash
sudo mkdir -p /run/systemd/system/user@$UID.service.d /run/user/$UID
sudo chown $UID: /run/user/$UID && sudo chmod 700 /run/user/$UID
printf '[Service]\nEnvironment=XDG_RUNTIME_DIR=/run/user/%s\n' $UID |
  sudo tee /run/systemd/system/user@$UID.service.d/verify.conf
sudo systemctl daemon-reload && sudo systemctl start user@$UID.service
export XDG_RUNTIME_DIR=/run/user/$UID; unset DBUS_SESSION_BUS_ADDRESS
mkdir -p $XDG_RUNTIME_DIR/systemd/user
printf '[Socket]\nListenStream=%%t/bus\n' > $XDG_RUNTIME_DIR/systemd/user/dbus.socket
printf '[Service]\nExecStart=/usr/bin/dbus-daemon --session --address=systemd: --nofork --nopidfile\n' \
  > $XDG_RUNTIME_DIR/systemd/user/dbus.service
systemctl --user daemon-reload && systemctl --user start dbus.socket
systemd-run --user --quiet --collect --wait --pipe -- /bin/pwd   # prints $HOME when it works
```

Then, with no server of yours running and a fresh `SOCK` and fresh directories
(a server already on that socket answers, and nothing is launched), from
`env -i` with only `HOME`, `PATH`, `XDG_RUNTIME_DIR`, the `DISCOBOX_*_DIR`s
and `DISCOBOX_ENV_FILE` of the isolated server above, plus
`DISCOBOX_SERVER_BINARY=<your build>` and whatever the launch is meant to
carry (`DISCOBOX_CONFIG_FILE=<file>`, an `XDG_*_HOME`):
`discobox --server unix://$SOCK/s.sock --auto-start-server=true ls`. The
server's output is `$DISCOBOX_STATE_DIR/*.log`; `systemctl --user list-units
'discobox*'` shows the unit.

- To see what configuration reached the server without it creating a pool,
  name a config file in `DISCOBOX_CONFIG_FILE` holding `databaseDsn: postgres://127.0.0.1:1/none`: it
  logs `configuration: read <path>` and then exits on the database.
- One that does start created a real pool: clean it up as above, after
  `admin server shutdown`, then `sudo systemctl stop user@$UID.service`.

## A lead discobox's calls (the sandbox role)

`new -d -H shell` a lead, and turn its discobox API on from outside — it is the
sandbox's `discoboxApi` setting, a person's to set (`PATCH
/api/projects/<p>/sandboxes/<id>` with `{"discoboxApi": true}`, or
`discobox admin box update <lead> --discobox-api`). Then run `discobox …` inside the lead: the pool's gate
forwards it, and the server answers in the sandbox role. Without the setting
every call is a `403` saying this discobox may not call the discobox API.

- The role reaches only the discoboxes the lead created: have it `discobox
  run` a worker, then act on that one. Another discobox in the project is a
  `403`.
- A lead answers only the requests of discoboxes it created (`403 … only the
  requests of discoboxes it created`), and only under a delegate binding of
  the same secret on the lead (`d secret bind <secret> <lead> --delegate`);
  the worker's binding is made with the delegation as its parent, held to its
  routes too, and lapses no later than it. `d secret unbind <secret> <lead>`
  takes the workers' bindings with it. Full-precision expiries are in the
  isolated server's `data/discobox.db` (`secret_bindings.expires_at`); the API
  prints whole seconds, and `d admin binding events` the history.

# Verifying stored-secret encryption (`internal/encryption`, `store.PrepareEncryption`)

Provider setup, the startup rewrap and the re-seal all run in `NewApp`, before
the harness check, so the isolated server above shows them in its log even
when it then exits with `has no harness to run` (no network, no bundles).

- Older-format rows: build the release before in `git archive <rev> | tar -x
  -C $S/old`, and put a `cmd/seed/main.go` there that writes rows with that
  tree's own store and sealer; `go run` it against `sqlite3://$S/data/discobox.db`.
- Look at the result with `sqlite3`: `substr(col,1,12)` is `envelope:v1:`,
  `discobox:v1:`, or plaintext; `encryption_keys` shows each scope's
  provider and `provider_key_id`. Read a value back with
  `discobox-secret-dump <id>` under the same configuration.
- A KMS-like provider is OpenBao transit: `bao` is in the envelope repo's
  flake (`cd ../envelope && nix develop -c bao server -dev
  -dev-root-token-id=root -dev-listen-address=127.0.0.1:18200`), then
  `bao secrets enable transit` and `bao write -f transit/keys/discobox`.
  Stop it by pid: `pkill -f` with the pattern in your own command line kills
  your shell.

# Verifying the iroh transport (`pkg/endpoint`: admission, peer certificates)

The isolated server above exits with `project … has no harness to run` when
no harness bundle is built (no dev loop has exported them) and ghcr
is unreachable. The transport does not need it: a probe `main` placed inside
the tree (`<copy>/probe/main.go`, so it builds in the root module) drives
`endpoint.NewIrohEndpoint` as a server (`Listen` + an `http.Server`,
`Authorize` admitting one ID) and as a client the way
`cli/internal/cli/peer_identity.go` configures it, with `DisableRelay`,
`DisableDiscovery`, `BindAddrs` 127.0.0.1:0 and `Locate` returning the
server's `DirectAddrs()`. Restarting the server endpoint with the same key and
pointing `Locate` at its new addresses forces the client's redial. For a
before/after, build it in `git archive HEAD | tar -x -C $S/old` and in a copy
of the working tree. Shorten a time constant in the copies (never in the
checkout) to reach an expiry in seconds.

The real CLI and console over iroh, against the dev loop's boxes: the loop's
server listens on `http://127.0.0.1:8080` only (`DISCOBOX_SERVER_LISTEN` in its
environment wins over the Taskfile's `iroh://`), so front it instead of
restarting it. A probe `main` in the copy binds `NewIrohEndpoint`
(`DisableDiscovery`, `DisableRelay`, `BindAddrs` 127.0.0.1:0, an `Authorize`
that admits everyone and logs each call), serves `Listen()` with an
`httputil.NewSingleHostReverseProxy` to 127.0.0.1:8080 (upgrades, so attaches,
pass through), and prints `IrohURLWithAddrs(id, DirectAddrs())`. Then
`env -u DISCOBOX_SERVER <cli> --server '<that URL>' attach <sbx>` in an
isolated tmux. Each logged `Authorize` is one QUIC connection the client
opened. Notes:

- An outage is `sudo iptables -I INPUT 1 -p udp --dport <probe port> -j DROP`
  (and `-D` to end it). Not SIGSTOP on the probe: its endpoint takes minutes
  to answer again after a resume, which looks like a client that never
  reconnects.
- `--iroh-log` on a client from before #1275 fails every request after the
  first (`could not set log level`), so compare old and new by the probe's
  count, not by the client's log. iroh's own tracing also lands in the
  console's pane, not on the redirected stderr.
- A process started by `discobox exec` dies with the exec: start a box-side
  helper with `setsid -f`, and check it with a second exec.
- `pgrep -f <cli path>` also matches your own tool shell, and a `kill` of
  that kills the shell (exit 144): use `pgrep -x`.

# Verifying a pool route as the dev pool (the asset API, any `/api/pool-agent/{poolId}/…`)

A pool route answers only the pool's own signed assertion, so `curl` it with
one minted from the dev pool's key. The key is in the pool container; copy it
into your scratch dir and sign with `poolauth.CreateToken` from a file outside
the repo, run with the pool-agent module (`cd pool-agent && go run $S/mint/main.go
$S/agent.key <projectId> <poolId>`). An assertion lives a minute: mint one per
call.

```bash
P=$(docker ps --format '{{.Names}}' | sed -n 's/^discobox-vm-//p' | head -1)
docker exec discobox-vm-$P find /var/lib/discobox/identity -name agent.key   # .../<projectId>/<poolId>/agent.key
```

- No pool at all — the isolated server on a copy of the loop's database,
  above: with that server stopped, insert a `pools` row whose `public_key`
  is `poolauth.EncodePublicKey` of a key you generate (`provider_instance_id`
  naming nothing, so nothing provisions it) and a `sandboxes` row on it
  (`created_by_user_id` is required), and mint with that key as above.
  To resolve a sentinel there (`resolve-sandbox-secret`, an OAuth renewal):
  create the secret and a sandbox binding through the API (a `ttlSeconds`
  within the secret's limit), then insert the `sandbox_secrets` row yourself,
  since no pool delivers it: `id` (any; plain SQL skips the hook that mints
  one), `project_id`, `sandbox_id` (the `sandboxes` row above), `binding_id`,
  `secret_id`, `env_name`, `sentinel`. Mint with `Scopes: secret:resolve`. A local `http://` token URL
  is accepted, so a stand-in token endpoint can play 429, 5xx or a refusal.
- The asset store is `.tmp/discobox/cache/assets/blobs/sha256/`. A blob removed
  or damaged there (`dd conv=notrunc`) is what exercises refetch and the
  digest check on the way out; a damaged one must never come back whole —
  `curl` reports a cut-off or empty reply, never a 200 of the full length.
- Linux dev bundles are in no Docker daemon: the watcher exports each to
  `build/assets/<name>/<hex>.tar`, an OCI image layout named by the manifest
  digest its index lists, and `.tmp/discobox-dev-images.json`'s `bundles`
  records its `:dev-*` reference, digest and layout (`jq -r '.bundles[] |
  "\(.reference) \(.layout)"'`). That digest is what the harness config pins
  (`d admin harness list -o json | jq '..|.bundleDigest?'`); a layout's blobs
  are `tar -tf <layout> | grep blobs/`. The daemon holds no bundle and no
  harness image: `docker image ls --format '{{.Repository}}' | grep -E
  '^discobox-(platform|harness-[a-z-]+|sandbox-agent)'` prints nothing but
  what a watcher from before layouts, or before bundles, left behind, which
  nothing reclaims (`docker image rm` them).
- A bundle edit (a harness's `launch.sh`) shows in the watcher's log as
  `built harness-<name> as …/build/assets/discobox-harness-<name>/<hex>.tar`,
  then in the server's as `updated built-in harness config bundle` with the
  new `bundleDigest`; `ls build/assets/<name>` keeps the published layout and
  the one before it. A box applies it at its next start once it is re-pinned.

# Verifying build-mode bundles (a host with no Docker: macOS, Windows)

On an isolated server (above), hand it a dev manifest whose `images` are the
dev loop's built ones (copy-mode, by ID) and whose `bundles` are build
descriptions, so its pool's daemon builds them and the server saves them:

```bash
PM=$(jq -c . sandbox-agent/image.json); HM=$(jq -c . harness/shell/image.json)
jq --arg pm "$PM" --arg hm "$HM" --arg root "$PWD" '{version:1, images:.images, bundles:[
 {reference:"discobox-platform:verify-bm1", build:{dockerfile:"sandbox-agent/Dockerfile", context:$root, target:"platform", args:{IMAGE_LAYER_METADATA:$pm}}},
 {reference:"discobox-harness-shell:verify-bm1", build:{dockerfile:"Dockerfile", context:($root+"/harness/shell"), target:"bundle", args:{HARNESS_METADATA:$hm}}}]}' \
  .tmp/discobox-dev-images.json > $S/bm.json
# server env: DISCOBOX_DEV_DOCKER_IMAGE_SYNC=true DISCOBOX_DEV_DOCKER_IMAGE_MANIFEST=$S/bm.json
# DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE, DISCOBOX_AGENT_BUNDLE and DISCOBOX_POOL_AGENT_BUNDLE from .env,
# DISCOBOX_PLATFORM_BUNDLE=discobox-platform:verify-bm1
# DISCOBOX_HARNESS_SHELL_BUNDLE=discobox-harness-shell:verify-bm1
```

- Before the pool builds them, `shell`'s `bundleDigest` is its reference and
  `new -H shell` answers 503 "has not been built yet". The server log then
  shows `building development Docker image` / `saved a development bundle`
  (the platform ~12s on a warm cache) and `updated built-in harness config
  bundle` with the real digest; the layouts are in
  `<cache>/development-bundles/`, and the daemon keeps no `verify-bm1` image.
- A restart builds nothing: the saved layouts are read back by reference.
- The other built-ins fail to seed (`:local`, no registry): expected.

# Verifying `assets.discobox.internal` (the pool's bundle cache)

A pool-agent change reaches the dev pool only once the watcher records the new
`discobox-pool-agent-bundle:dev-*` in `.env` and the server applies it in the
pool's running box (`readlink /opt/discobox/bundles/by-name/*` in it moves to
the new digest); check that before driving anything.

```bash
d run -d -H shell --no-source -p true        # a box pinned to platform + shell bundle
docker exec <pool> cat /var/lib/discobox/projects/*/pools/*/sandboxes/<sbx>/delivery.json
d exec <sbx> -- curl -sS -D- https://assets.discobox.internal/discobox-platform
```

- Pins on the server: `curl 127.0.0.1:8080/api/projects/<p>/sandboxes/<sbx>`
  (`config.bundleDigest`, `config.platformBundleDigest`, `runtime.upgrade`).
- The pool's store is `/var/lib/discobox/cache/projects/*/pools/*/build/assets/
  blobs/sha256/` in the pool container; `rm` or `dd conv=notrunc` a blob there
  to exercise refetch and the digest check (a damaged one is cut short, never
  whole). The socket is `/var/lib/discobox/proxy/projects/*/pools/*/assets.sock`.
- A dev shell bundle has no layers; the dev platform bundle is one manifest
  (the watcher exports no index), so walk its layers for blobs. Clean up with `d rm` then `d admin box purge`.

## A delivered box's store and what it fetched

- In the box: `/opt/discobox/bundles/{pins.json,state.json,layers,trees}`,
  `readlink /opt/discobox/current`; on the pool side
  `.../sandboxes/<sbx>/agent-placed.json` in the pool container.
- What it fetched since its last start: `d admin audit http --discobox <sbx>
  --since "$(docker inspect -f '{{.State.StartedAt}}' <ctr> | cut -c1-19)Z"
  --limit 5000 | grep assets.discobox.internal` (table output: `--host` with
  `-o json` answered 503 here). A restart fetches nothing; a moved platform
  fetches its manifests and the layers that differ.
- Move the platform with a comment in one `sandbox-agent/features/*` file and
  wait for `.env`'s `DISCOBOX_PLATFORM_BUNDLE` to move; a stopped box is
  re-pinned, a running one is not until upgraded. Compare builds with
  `docker image inspect <tag> --format '{{range .RootFS.Layers}}{{println .}}{{end}}'`.
- `d rm $B` is refused by the tool's removal check (a variable target);
  type the literal id.

# Verifying a sandbox-agent route the pool drives (runtime-config, sources)

The pool delivers a runtime-config document at every boot (next section), but
to drive one of these routes with a document of your own, call the in-box agent
directly: `d run -H shell -d --include-dirty <dir>` a box (from a dirty checkout if the change
reads `sandbox.json`'s source spec), then `curl` it on
`127.0.0.1:3003/api/projects/<project>/sandboxes/<sbx>/...` from `d exec`.

- **Token.** The agent trusts the server's pool-agent issuer key
  (`server_state` row `worker_agent_request_issuer`; unsealed in dev, so
  `json_extract(value,'$.encryptedPrivateKey')` base64-decodes to the key
  text). Sign a PASETO v4.public with audience `sandbox-agent`, claims
  `project_id`/`pool_id`/`sandbox_id`/`scopes` (as
  `server/internal/auth/poolagent.CreateTokenForAudience`) from a scratch
  module; pipe the key in and the token into the box on stdin, never argv.
  The row exists only once the server has created a pool.
- **Your document races the pool's.** The pool's status poll converges on its
  own record, so a revision you send is overtaken at the next poll (it moves
  past whatever the sandbox holds). Read what you need before that, or take
  the pool's identity key instead (next section) so you deliver as it would.
- **An origin.** Serve a bare repository from this box with a small
  `git http-backend` CGI wrapper on `0.0.0.0:<port>`; the box reaches it as
  `http://172.17.0.1:<port>` through its proxy.
- `systemctl restart discobox-sandbox-agent` in the box ends the `d exec`
  it was run from (shells are the agent's execs): background it and reconnect.
- **The auth middleware, from outside.** The agent also listens on the
  container's own address: `curl http://<ip>:3003/execs` from this box (`ip`
  from `docker inspect` of `discobox-sandbox-<pool>-<sbx>`) with no token, or
  a garbage `Bearer`, must answer `401`.
- **SSH direct-tcpip.** `d run` writes the ssh config, so `ssh -W
  127.0.0.1:<port> <box-id>` forwards through the server's sshd and the
  agent's `/tcp/attach`; a closed port shows the rejection reason the client
  prints (`channel 0: open failed: connect failed: ...`).

# Verifying the runtime-config intake (pool → sandbox delivery)

Drive it from `-H shell` boxes of the dev pool (see the console section for
`d`). The dev pool's sandbox containers run on this box's own Docker daemon, so
`docker exec <discobox-sandbox-...>` reaches them directly.

- What arrived: `/etc/discobox/sandbox.json` (bootstrap: `provider.publicKeys`,
  `provider.pool`, no idle timeout), `/var/lib/discobox/runtime-config.json`
  (kept document and revision), `/run/discobox/secrets/secrets.json`,
  `/etc/discobox/proxy/*`, `/etc/discobox/ready`. The pool's record is
  `/var/lib/discobox/projects/*/pools/*/sandboxes/<id>/runtime-config.json`
  inside `discobox-vm-pool_<id>` (no `jq` there; `cat` it).
- Ordering: compare journal timestamps (`journalctl -o short-precise`) of the
  bridge `Started` lines and the first `discobox-exec-*` unit. A file's mtime is
  when it was staged, not when it was renamed into place, so `ready`'s mtime
  predates the units it waits for.
- The applied revision, which only the running box's own status has:
  `curl -s --unix-socket <server socket> http://d/api/projects/<project>/sandboxes/<id>/agent/status | jq .runtimeConfigRevision`.
- Secrets reaching a running box: `d secret create`, then
  `d secret bind <secret> --harness <shell-config> --as ENV` (or `--project-wide`,
  or a box); every box the binding covers gets it, running ones by a pushed
  sentinel, and rebinding to a secret of another shape re-mints the sentinel
  and pushes it.
- The pool's idle timeout cannot be changed on the dev pool in place:
  `d admin provider update --sandbox-idle-timeout` records it but did not
  recreate the pool container within 10 minutes. To see the sandbox apply a
  document, sign a delivery token with the dev pool's own key
  (`/var/lib/discobox/identity/*/*/agent.key` in the pool container, base64
  Ed25519; audience `sandbox-agent`, claims project/pool/sandbox, scopes
  `["runtime-config"]`) from a throwaway `go run` in the pool-agent module, and
  `curl` the route from inside the box. Restore the provider config afterwards.
- `d rm` archives; `d admin box purge <id>` (no `--yes`) removes.
- Certificate renewal: re-sign the box's client certificate in the pool so it
  is inside the 30-day window — `openssl` is in the pool container; sign with
  `/var/lib/discobox/proxy/projects/*/pools/*/certs/mtls-ca.{crt,key}` into
  `certs/clients/<sbx>/client.{crt,key}` with `-days 10` and
  `extendedKeyUsage=clientAuth`. The next poll (≤15s) reissues and delivers a
  new revision; compare the bridges' `systemctl show -p MainPID,NRestarts` and
  `openssl x509 -serial` of `/etc/discobox/proxy/client.crt` before and after.
- `docker cp` into a box's `/tmp` lands under its tmpfs and is invisible
  inside; pipe a file in instead (`docker exec -i <c> sh -c 'cat > /tmp/f' < f`).
- The image watcher recreates the dev pool's container whenever the sandbox
  base image rebuilds, and a pool bundle rebuild restarts the agent in place;
  either resets every bridge connection, and a long
  transfer that breaks then is the rebuild (`docker inspect -f
  '{{.State.StartedAt}}'` on the pool container), not the change.
- **Every source is delivered by the client, into the pool's Git cache** (ADR
  26-10-10-545), wherever the server runs and wherever the repository is
  (`/tmp` included). A box sees new commits only after a push — `d push`, or
  an attached client's — as `discobox/<branch>`. Check with
  `d admin box get <id> -o json | jq '.config.source | {delivery, cacheKey}'`:
  `cache`, and a key of `remote/<host>/<path>` for a checkout with a remote,
  `directory/…` for one without. A CLI run with another `HOME` has another
  host ID, which changes only a `directory/…` key; pass `DISCOBOX_HOST_ID` to
  keep it. The caches are bare repositories under the dev pool's
  `…/pools/<pool>/git-cache/`, one namespace per box source
  (`git for-each-ref refs/namespaces/`).
- Sources: the pool's own record of a box's delivery is the `delivered` flags
  in its `runtime-config.json`; flipping them to `false` on a stopped box and
  starting it drives the start-time settle (`settleConverged`), which reopens
  `/etc/discobox/ready` within a poll. Run `d` as a function, not a variable:
  zsh does not split `$D` into a command.

Gotcha: a wait loop of `until ! pgrep -f "docker build"` never ends — its own
shell's command line matches the pattern. Wait on the watcher's outputs
(`.env` image tags, the harness list) instead.

# Verifying a remote-URL source's clone (`run <url>`)

- **A slow origin of your own.** Serve a bare clone of this repository with
  `git http-backend` behind a handler that writes 16 KiB per 40 ms (~400 KiB/s);
  disco2 then takes about a minute to clone, past `ProvisionProgressFresh`.
  `d run ... http://172.17.0.1:<port>/disco2.git` makes it a remote-URL source.
- **The CLI's `ls-remote` uses the box's proxy**, which cannot reach this
  box's docker bridge: run the CLI with `NO_PROXY=172.17.0.1,$NO_PROXY` (and
  `no_proxy`), or it fails `502 ... connection refused`. The sandbox's own
  clone goes through the dev pool proxy, which dials 172.17.0.1 directly.
- **What the pool recorded:** poll `d admin box get <id> -o json | jq -c
  '.runtime | {state, provisionProgressAt, provisionProgress}'` every 2s.
- **What the user sees:** `run` without `-d` in tmux opens directly on the
  create progress and then the workspace, including on a fresh project.
- **The pool's own pull never reaches a forge here.** The pool agent runs
  git with `gitbackend.BaseEnv` (PATH and git's own settings, no
  `HTTPS_PROXY`), and a dev box reaches the internet only through its proxy,
  so every pool pull or refresh answers `unreachable` and the client fetches
  instead, a public GitHub remote included. To drive the pool path, set the
  one cache's own proxy and unset it after:
  `docker exec discobox-vm-pool_<id> git --git-dir=/var/lib/discobox/projects/<proj>/pools/<id>/git-cache/<hash>.git config http.proxy http://172.17.0.1:17008`
  (the proxy is the pool agent's `HTTPS_PROXY`, in `/proc/<pid>/environ`; the
  cache with `refs/cache/heads/*` of that remote is the one).
- **A refresh (`discobox push` of a remote source, ADR 26-11-24-142):** move
  the origin (commit, add a branch, `branch -D` one), push, then
  `d exec <box> -- git -C /workspace/<repo> fetch discobox '+refs/remotes/origin/*:refs/remotes/origin/*'`.
  To see the pool move refs with no forge change, edit the box's namespace in
  the cache (`refs/namespaces/<sbx>-primary/refs/remotes/origin/*`) first.
- **A clone cut short:** stop the origin by exact name (`pgrep -x`); a
  `pkill -f` naming it matches your own tool shell. The clone's error is in
  the box's `journalctl -u discobox-sandbox-agent` (`materialize source`).

# Verifying on a libkrun pool in a dev box

The box has `/dev/kvm`; the runtime the provider dlopens is the flake's:

```bash
nix build .#libkrun-runtime -o ~/.cache/libkrun-runtime   # builds libkrun, minutes
R=~/.cache/libkrun-runtime
d admin provider create --type libkrun --name krun --libkrun-path $R/lib/libkrun.so \
  --passt-path $R/bin/passt --vcpus 4 --memory-mi-b 8192 --data-disk-gi-b 60 --cache-disk-gi-b 30
d admin pool create krunpool --provider <prov_id>
```

- The VM boots the published guest, then the dev loop copies every watcher
  image into its Docker (`synchronizing development Docker images` in the
  server log): minutes, and the pool reads `pending` until it is done.
- The published guest may predate `vm-image`'s move to the containerd image
  store. On the classic store a copied image loses the index digest its
  sandbox is pinned to, and the box fails with `the sandbox is pinned to image
  … but … now resolves to …`. Boot a guest built from the checkout instead:
  `go tool task build:vm-guest` stages it where the provider prefers it, then
  delete and recreate the pool. (`d admin pool build-guest` builds on the
  pool's own Docker, which cannot reach a registry from inside a discobox.)
- What a machine pool's agent does at start, before its first call out (the
  state trees `PreparePoolTrees` makes, the proxy environment, the CA), runs
  with no boxd: `CGO_ENABLED=0 go build` `./cmd/discobox-pool-agent` (from
  `pool-agent/`), and run it as root in a throwaway container of the sandbox
  base image (`docker run --rm --user 0 -v $S:/v:ro --entrypoint /bin/sh
  discobox-sandbox-base:dev-… /v/run.sh`). The script installs a `0600`
  bootstrap file and runs the binary with `DISCOBOX_POOL_BOOTSTRAP_FILE`. A
  machine bootstrap needs `runtime: machine`, a `driver`, a `machinePool`
  and `ingressUrl`/`poolUrl`; `machinePool` and the URLs are file-only,
  while `runtime` and `driver` may also come from `DISCOBOX_POOL_RUNTIME` and
  `DISCOBOX_POOL_DRIVER`, which override the file.
  The agent stops at `pool identity key … is not there`, since nothing
  enrolled one, after everything before it has run: `stat` the trees then.

- `d admin pool rm` of a failed libkrun pool can leave it listed, and the
  provider then refuses deletion (`provider instance has pools`).
- A libkrun pool in a dev box has no way out: its pool proxy dials upstream
  directly through passt, and the discobox refuses direct connections (only
  its own proxy env gets out), so every download a box of it makes answers
  502 `upstream failed: … connect: connection refused`, and features that
  download (go, rust, nix, brew…) fail. What the guest itself is shows without
  egress: a box is privileged, so `sudo mount -o ro /dev/vda /mnt` in one
  reads the booted guest's root (`/etc/os-release`, `/usr/lib/modules`), and
  `uname -r` is the kernel libkrun booted.

# Verifying the pool VM guest itself under QEMU (`vm-image`, `discobox-vsock-guest`)

The guest's own units and VSOCK services, on real virtio-vsock, with no pool,
server or libkrun: boot the checkout's amd64 guest under QEMU with
vhost-vsock (the box has `/dev/kvm` and `/dev/vhost-vsock`, group `kvm`). The
box's kernel has no loopback VSOCK transport, so a guest is the only peer.

```bash
S=<scratch dir>
go tool task build:vm-guest GUEST_DIR=$S/guest GUEST_PLATFORM=linux/amd64   # minutes cold, seconds cached
# The amd64 root has no kernel (the assembler empties /boot); Ubuntu's is in the rootfs stage:
docker build -q --platform linux/amd64 --target rootfs -t discobox-verify-rootfs:x -f vm-image/Dockerfile .
C=$(docker create --platform linux/amd64 discobox-verify-rootfs:x /bin/true)
docker cp -L $C:/boot/vmlinuz $S/guest/vmlinuz; docker rm $C; docker rmi discobox-verify-rootfs:x
nix build nixpkgs#qemu_kvm -o $S/qemu
cd $S/guest && truncate -s 20G data.raw && truncate -s 5G cache.raw
$S/qemu/bin/qemu-system-x86_64 -machine q35,accel=kvm -cpu host -smp 4 -m 4096 -display none -no-reboot \
  -kernel vmlinuz -initrd initrd.img -append 'console=ttyS0 root=/dev/vda ro rootfstype=ext4 panic=5 <params>' \
  -drive file=root.ext4,if=virtio,format=raw,readonly=on -drive file=data.raw,if=virtio,format=raw \
  -drive file=cache.raw,if=virtio,format=raw -device vhost-vsock-pci,guest-cid=42 \
  -nic user,model=virtio-net-pci -serial file:console.log -pidfile qemu.pid &
```

- dockerd is up in about 5 s (`console.log`). The guest's 3004 is its Docker
  socket at CID 42: a small Go bridge (a Unix listener whose connections it
  splices to `vsock.DialContextCID(42, 3004)`, plus `vsock.FrameDialed` when
  the guest is framed) lets the real `docker -H unix://<bridge>` CLI drive the
  guest. Keep the bridge's socket path short (`/dev/shm`): a scratchpad path
  is over the Unix limit.
- The guest has no registry access from a box: `docker save <img> | docker
  load` through the bridge seeds it. `docker cp c:/f -` is the fast way to
  stream a large output out (hundreds of MB/s); non-TTY attach output
  (`docker run … | wc`) is slow everywhere, the box's own daemon included, so
  it measures nothing about the transport.
- The guest journal: `docker run --rm --privileged --pid=host busybox
  nsenter -t 1 -m -u -i -n -p -- journalctl -u <unit>`. `POST /shutdown` on
  3003 powers the guest off in order, and QEMU exits.
- Linux's vhost-vsock honours VSOCK credit, so this cannot reproduce a
  Virtualization.framework stall; that needs a Mac.

# Verifying a machine's wiring (`discobox-wire.service` on a machine)

A machine is wired by the same unit, with the drop-in its pool places
(`pkg/agentlayer/units/discobox-wire-machine.conf`, ADR 26-11-02-023). No pool
or dev box is needed: boot the sandbox base image as a box (`/sbin/init`; the
image's own command is `bash`), make the machine's state, place the agent, the
unit, its `sysinit.target.requires` link, the drop-in and a bootstrap, and
`docker restart` it. That restart is the first placement's.

```bash
docker run -d --name mwire --privileged --cgroupns=private --tmpfs /run \
  --tmpfs /run/lock discobox-sandbox-base:dev-<tag> /sbin/init
# boxd's state, and an account a pre-ADR machine already has
docker exec mwire sh -c 'mkdir -p /var/lib/discobox/state && echo boxd > /var/lib/discobox/engine-id && useradd -m -u 1000 dev'
# docker cp: the agent (CGO_ENABLED=0 go build ./cmd/discobox-sandbox-agent) to
# /opt/discobox/current/features/core/, the unit, the drop-in to
# /etc/systemd/system/discobox-wire.service.d/, and /etc/discobox/sandbox.json
# with `user` (name, uid, gid; never gid and groupName both) and top-level `volumes`
docker restart mwire
docker exec mwire sh -c 'systemctl show discobox-wire -p Result; findmnt --mountpoint /var/lib/discobox; cat /.discobox/data/.layouts/*'
```

- A failure powers it off: the container exits with nothing in `docker logs`
  unless it was run with `-t`. `docker commit` the stopped box and run the
  image with `-t` to read why.
- `findmnt` says `overlay` for every bind here: the source is on the
  container's own root, Docker's overlay. The layout record (`bind`) is
  the answer. To see the disk under a mount, `mount --bind / /mnt/r` and
  list `/mnt/r/<path>`.

# Verifying the sandbox agent with nothing to wire (an unwired box's start)

No disco-vm driver runs here; a box's image booted with no config volume and
no machine drop-in is the start of a box Wire did not run on (an agent layer
placed by a pool that places no drop-in): `discobox-wire.service` is skipped,
and the agent provisions, and mounts the machine's volumes, from its own
start. The sandbox base image has no agent or
units of its own — its pool places both before each start — so boot a stopped
dev box's container committed (`docker commit <its container> vwire:test`,
as for the wiring recipe below), which carries what its pool placed.

```bash
docker run -d --name vmlike --privileged --cgroupns=private --tmpfs /run \
  --tmpfs /run/lock vwire:test
# a real bootstrap: any dev box's, with another sandboxId
d exec <box> -- sudo cat /etc/discobox/sandbox.json | jq '.sandboxId="sbx_vmlike"' > $S/s.json
docker exec -i vmlike sh -c 'cat > /etc/discobox/.s.tmp && mv /etc/discobox/.s.tmp /etc/discobox/sandbox.json' < $S/s.json
docker exec vmlike journalctl -u discobox-sandbox-agent -o short-precise
```

- Place the file by a rename, as a backend must; a `cat >` straight to the
  path can be read half-written.
- Without systemd at all (launchd/SCM stand-in): `--entrypoint
  /opt/discobox/current/features/core/discobox-sandbox-agent ... --config /etc/discobox/sandbox.json`;
  it logs `waiting for a file to appear` and exits 0 on SIGTERM.
- `docker restart` is the guest's reboot; `systemctl kill -s KILL` the crash.

# Verifying feature provisioning (`sandbox-agent/provision`, provision.json)

A box provisions the pins in `/opt/discobox/bundles/pins.json` on every boot,
through `/opt/discobox/bundles/by-name/<pin.name>` (for example
`discobox-platform` and `discobox-harness-shell`). A directory invented beside
`by-name`, such as `bundles/harness`, is not a pinned tree and is never read. A dev box is delivered its platform (ADR 26-10-16-423 §7): its
container is `discobox-sandbox-base:dev-*` with `/sbin/init` as PID 1, the
pool places the agent layer, units and `pins.json`, and the agent fetches
the rest into its store, then provisions from scratch — core blocks (ready in
~30s), the rest installs in the background through the pool proxy (`nix`
takes minutes: it installs into a private namespace, then seeds the pool's
`/nix` on first use; check with `d exec $B -- bash -lc 'nix eval --expr
"1 + 2"'`). To try a
feature of your own, drop a tree in and restart:

```bash
# scratch repo whose settings turn features off; -o json shows config.features
git init $S/app && mkdir $S/app/.discobox && echo '{"features":{"brew":false}}' > $S/app/.discobox/settings.json
d run -H shell -d $S/app -o json           # commit something first
# add features/<name>/provision.yaml + scripts inside a pinned tree, e.g.
# /opt/discobox/bundles/by-name/discobox-harness-shell/features/<name>/
# tar paths are absolute-root-relative; place them as root
d exec <box> -- sh -c 'sudo tar -xz -C /' < $S/tree.tgz
d stop <box>; d start <box>                # a real boot: wiring in discobox-wire, the rest in the agent
d exec <box> -- cat /run/discobox/provision.json
```

- A slow `run` step (`sleep 90`) shows readiness first: `ready: true` with the
  feature `provisioning`, and its `commands:` as placeholders in
  `/usr/local/lib/discobox/placeholders`; `d exec <box> -- sh -lc '<cmd>'`
  waits, then runs the real one.
- Edit a script in the box to re-run its step (its digest changes); the rest
  report `how: snapshot`.
- The status report is `d ls -o json | jq '.sandboxes[] | .runtime.agentStatus.provision'`;
  the console shows it in place of the name under the cursor (cursor on the
  row).
- A failing blocking step (core's) fails `d attach --raw <box>` with the
  readiness error naming the log; a failing background one fails only its
  placeholder (exit 127).
- Purge with `d admin box purge <box>` (`d rm` only archives).
- A change to a feature (`sandbox-agent/features/*`, `harness/*/provision.yaml`)
  is proved by the image it builds, not only the box: build `main`'s image
  from `git archive HEAD | tar -x -C $S/base` and this tree's, run one script
  in each (`docker run --rm --entrypoint sh -v $S/inv:/inv:ro <image>
  /inv/inventory.sh`) listing `dpkg-query -W`, the commands on PATH, the
  links and file hashes under `/etc/systemd/system`, `/etc/profile.d`,
  `/etc/xdg` and `/usr/local/share/discobox`, and each tool's `--version`, and
  diff the two. It catches what feature order changes: a package's conffile
  written before the package, `ldconfig` from a later install undoing a link,
  apt resolving an alternative another feature used to satisfy.
- `new -d -H <id> --no-source` reaches a login harness's CLI, signed out, in
  a box of its bundle without credentials.
- To run a harness's own steps (its `install-cli.sh`, `check-cli.sh`) on a
  boxd-like box, link `/usr/local/bin/{node,npm,<cli>}` into a `/home/boxd` at
  0750 in such a box and stop/start it: the steps' checks see the drift at the
  next boot.

# Verifying a feature's Ubuntu path

The sandbox base image is Ubuntu resolute, so a feature's `ubuntu:` packages
and its `when: {distro: [ubuntu]}` steps run in every box of a Docker pool. To
see them apply on a base you just rebuilt:

```bash
go tool task build:sandbox-base-image BASE_IMAGE=discobox-sandbox-base:check > $S/base.log 2>&1
# start the isolated server above with
# DISCOBOX_DOCKER_SANDBOX_BASE_IMAGE=discobox-sandbox-base:check, then
e new -d --no-source -H shell -p x
e admin exec create <id> -- discobox-provision wait <f>
d exec <id> -- sudo cat /var/log/discobox/provision/<f>.log   # result=applied per step
```

Remove `discobox-sandbox-base:check`, and the isolated server's pool,
afterwards.

# Verifying a container's boot (`discobox-wire.service`)

A dev box shows the wiring: `d exec <box> -- systemctl show discobox-wire -p
ActiveState`, `sudo journalctl -b -u discobox-wire` (`wired sandbox volumes
count=N`), and `findmnt` for the declared paths. `d stop`/`d start` is a new
boot that re-wires; a normal stop exits the container 130.

A failed wiring, without a pool: the sandbox base image carries no agent or
`discobox-wire.service` — its pool places both before each start — so take an
image that does, a stopped dev box's container committed
(`docker commit <its container> vwire:test`). Give it a config volume whose
bootstrap the wiring rejects, and the container exits 1 with the error in the
tail of `docker logs`.

```bash
mkdir -p $S/vfail-config   # not $S/config: the isolated-server recipe uses that
echo '{"sandboxId":"sbx_vfail","user":{"uid":1000,"gid":2000,"groupName":"docker","name":"dev"}}' > $S/vfail-config/sandbox.json
docker run -d --name vfail --privileged --cgroupns=private -t \
  -v $S/vfail-config:/.discobox/config vwire:test
docker inspect vfail --format '{{.State.ExitCode}}'; docker logs vfail | tail -20
```

- A *working* wiring needs no pool either: give the same container a bootstrap
  with a `user` (`name`, `uid`, `gid`, `homeDirectory`) and top-level
  `volumes`, plus `-v $S/data:/.discobox/data -v $S/cache:/.discobox/cache`.
  `docker exec` then shows `findmnt --mountpoint <path>` (one per call) and
  the layout records in `/.discobox/data/.layouts`; `docker stop`/`start` is
  the next boot. Edit `$S/data` with `sudo` (root-owned) between boots. For
  `main`'s behavior on the same tree, build its agent from `git archive HEAD`
  and bind it over `/opt/discobox/current/features/core/discobox-sandbox-agent:ro`.
- A box's export is `d admin box export <box> <file>` (stop it first); the
  export container overrides the entrypoint. Without a pool: the same image
  with `--entrypoint /opt/discobox/current/features/core/discobox-sandbox-agent ... export data`,
  config and data mounted read-only, and `DISCOBOX_USER_{NAME,UID,GID,HOME}`
  set; stdout is the tar.

# Verifying the exec lifecycle (sandbox-agent/execs: shims, runtime files)

Every `d exec <box> -- <cmd>` is one of the agent's shim-backed execs, so a
burst of them drives `execs.Manager`, the shim and the watcher end to end; its
exit status comes back as the client's (`d exec $id -- sh -c 'exit 7'; echo $?`).

- The runtime files are in `/run/discobox/agent-terminals` (the box's
  `sandbox.json` `agentRuntime.runtimeDir`), not the package default
  `/run/discobox/execs`. It is 0700 root: run the whole script under
  `sudo sh -c '...'`, or the glob expands as the box user and matches nothing.
- The box has `jq` but no `inotifywait` or `stat`; `ls -i` shows whether a
  write replaced the file (new inode) or rewrote it in place.
- A probe you run with `d exec` is itself the newest exec; pick the file by
  its `command`, not by `ls -t`.
- The dev server restarts whenever the image watcher finishes an image, which
  drops every `d exec` in flight. Run an in-box loop detached (`nohup sh
  script > /root/log &`) and read its log afterwards.

# Verifying sleep and wake (autostop, discobox-power, the power reconcile)

Drive it from a `-H shell` box of the dev pool (ADR 26-10-16-337). As the box's
user: `docker exec -u <user> -e HOME=/home/<user> <discobox-sandbox-...>
discobox-power sleep --wake-in 2m --note x`, then watch the row:
`sqlite3 -readonly .tmp/discobox/discobox.db "select runtime_state,
wake_at, wake_epoch from sandboxes where id='<sbx>'"` every 10s.

- Handed over first: `jq .autostop` of the running box's own status
  (`GET /api/projects/<project>/sandboxes/<id>/agent/status`) shows
  `controlPlanePower: true` *and* an `idle` field once the pool has
  delivered `agent.controlPlanePower` (a second runtime-config revision); the
  box has `/run/discobox/control-plane-power`.
- Expected: `stopped` with `wake_at` set within ~20s (a status poll, a push,
  a reconcile), `running` with
  `wake_at` cleared a few seconds after it; in the box, `sandbox woken` in
  `journalctl -u discobox-sandbox-agent`, the wake under
  `~/.discobox/wake/.done/`, and `DISCOBOX_WAKE` in the primary shell's
  `/proc/<pid>/environ`.
- **Wait for the image watcher to settle first.** A sandbox image rebuilt while
  the box sleeps makes the pool replace its container on the wake's start
  ("replacing sandbox container ... a spec change" in the pool's log); a
  replacement right after boot reboots past the primary the wake was handed to,
  and the next boot finds nothing due — a known limitation, not only a
  dev-loop one (ADR 26-10-16-337, Consequences).
- Cancelling: while it sleeps, `discobox stop <id>` clears `wake_at` and moves
  `wake_epoch`; nothing starts it at the wake time.
- Idle is the same path with `reason=idle`, but the dev pool's 30-minute
  timeout cannot be shortened in place (see the runtime-config section).

## Sleep grace and OSC 7501 deferral (ADR 26-11-04-746)

Use a fresh shell box after the agent bundle rebuild. Run a foreground bash
job in its primary via `admin terminal input`: emit
`printf '\033]7501;state=working:app=sleep-probe\033\\'`, start a
background loop that appends `date -u +%s.%N` once per second, record the request
clock in a file, then `touch /run/discobox/sleep/agent`. Keep the foreground job
alive with `wait`. Report `idle` after 40 seconds for the transition case;
keep `working` for more than two minutes for the ceiling case.

Observe **Docker's actual pause event**, not only the control-plane row:
`docker exec <dev-pool> docker events --since <request-epoch> --until <end-epoch>
--filter container=<sandbox-container> --format '{{json .}}'`. `timeNano` is the
pause time. Polling the container's `.State.Status` does not auto-start it.
After thaw, read the request and tick files with `d exec` as the run user;
`docker cp` may not see the primary's mount namespace. The tick gap demonstrates
real process suspension. Do not claim the last sampled status proves what the
shim held at confirmation; correlate it with the primary's own emitted reports.

For actual **local shutdown**, in a disposable dev box only, block its inbound
agent port with `iptables`, set `document.agent.controlPlanePower` to false in
`/var/lib/discobox/runtime-config.json`, and restart the sandbox-agent service
through Docker. This prevents the pool from immediately handing power back.
Drive the same primary job and observe Docker `die`, plus agent journal lines
confirming sleep and invoking local power-off. Remove the rule if the box is
kept; archive the test box when finished. This is a real shutdown, without a
stubbed PowerOff callback. Its 30-second local evaluation cadence can make
power-off later than the 15-second grace or two-minute ceiling.

## Without a box (an archil box: no containers)

The idle policy and the credentials relay run outside a sandbox. In a scratch
copy of the working tree (never the checkout), a `sandbox-agent/cmd/<probe>`
main can serve a fake pool over mTLS on a unix socket (the certificate setup of
`TestRelayDialsUnixURLWithMTLS`), put `credentials.New(bridge.json, waits)`
behind `credentials.Serve` on a loopback port, and build `autostop.New` with
those `Waits`, a 3s `IdleTimeout` and temp dirs, printing `Evaluate` each
second. Drive it with the real client: `DISCOBOX_CREDENTIALS_URL=http://127.0.0.1:<port>
discobox-access request ... --wait`, built with `CGO_ENABLED=0 go build
./access/cmd/discobox-access`. Start the client a few seconds after the probe,
or it races the listener (`connection refused`).

The CLI's rendering of a power-down: a stub API (`python3 -I`) answering
`GET /api/projects/default/sandboxes` with `{"sandboxes":[…]}` and `/healthz`;
`./build/discobox --server http://127.0.0.1:<port> ls`. Each sandbox needs the
schema's required `id`, `projectId`, `createdByUserId`, `displayName`,
`config.name`, `createdAt`, `updatedAt` and `runtime`, whose own required
fields are `desiredState` (`present`), `state` (`ready`), `generation` and
`observedGeneration`. The power-down is `runtime.powerDown` (`{"reason":
"blocked","at":…}`), and the CLI says it only beside a `displayState` of
`stopping`, `stopped` or `suspended`; set `runtimeState` to match.

# Verifying the files API (`sandbox-agent/files`, `.../files/*`)

Drive it through the dev loop's server with curl, as the default user
(ScopeAll), on a box made after the image watcher has exported the platform
and harness bundles (`.env`'s `DISCOBOX_PLATFORM_BUNDLE` and
`DISCOBOX_HARNESS_SHELL_BUNDLE` name layouts under `build/assets/`), so the
box is pinned to an agent carrying the change.

```bash
B=http://127.0.0.1:8080/api/projects/default/sandboxes/<sbx_id>/agent/files
curl -s "$B/stat?path=~"
printf hi | curl -s -X PUT -H 'Content-Type: application/octet-stream' \
  --data-binary @- "$B/content?path=notes/a.md&parents=true"
curl -s "$B/content?path=/etc/shadow" -w ' [%{http_code}]\n'   # 403: runs as the user
d exec <sbx_id> -- sh -c 'ls -ln ~/notes/a.md' </dev/null   # owned by the user, not root
```

- `exec <id> -- <command…>` runs one (`shell` is its old, hidden spelling), and
  needs `</dev/null` from a tool shell.
- The CLI's callers: a user tool script (`$XDG_CONFIG_HOME/discobox/tools/<n>.sh`,
  `tools <n> <id>`), a tool's `files:` (a `.yaml` tool with the
  default under `tools/<id>/`), and a pasted image (console recipe above).


# Verifying a sandbox agent's TLS (`disableAgentEndpointTls`, `agent-tls`)

The dev pool was made before the setting, so the migration left it on plain
HTTP (`d admin pool get <id>` shows `AGENT TLS off`); a pool made with `d admin
pool create <name> --provider <the Default pool's provider>` serves TLS.
Start a box in it with `d run -d -H shell --no-source --pool <name>`.

- What the box was told: `jq .agentRuntime.tls /etc/discobox/sandbox.json` in
  the box's container, its keypair in `/etc/discobox/agent-tls/` (key 0600),
  and the pool's record `…/sandboxes/<sbx>/agent-tls.json` inside
  `discobox-vm-<pool>`. The pool's own word is
  `/etc/discobox/pool-agent/bootstrap.json` there.
- The agent from its pool (this box is not on the pool's sandbox network; the
  pool container is, and has curl): `curl --cacert
  /var/lib/discobox/proxy/projects/*/pools/<pool>/certs/mtls-ca.crt --resolve
  <sbx-id-with-hyphens>.sandbox.discobox.internal:3003:<ip>
  https://<that name>:3003/healthz`; plain HTTP to a TLS agent answers 400, and
  another sandbox's name fails with curl exit 60.
- The pool reaching it end to end: `d send <id> 'echo X' && d send-key <id>
  Enter`, then `d capture <id> --trim`.
- A flip: `d admin pool update <name> --disable-agent-endpoint-tls`; the
  pool's container keeps its ID and start time, its bootstrap gains the
  field, and `systemctl show -p ActiveEnterTimestamp discobox-pool-agent` moves.
  A box already made keeps how it was made until it is replaced.

# Verifying a Docker pool's box (`dockerworker/poolbox.go`, the pool bundle)

The dev pool is the box (ADR 26-10-24-953): its container
`discobox-vm-<poolId>` runs the sandbox base image, and the engine places the
agent, runs `provision identity`, enrolls the key, and runs `provision apply`.

- A change to the image watcher itself (`internal/cmd/discobox-docker-image-watch`,
  a new bundle in it) is not picked up by the running loop: it is a `go run`
  from the box's boot. Kill the `discobox-docker-image-watch` process (not the
  dev-lock or `go` above it, and not the server's half), then run `go tool task
  dev:docker-image-watch` in the background; the server keeps running and
  restarts onto the `.env` it writes.
- A fresh pool: `d admin pool create <name> --provider <the Default pool's
  provider>`, then poll `d admin pool ls` to `active` (about 50s). The box's
  key is `/var/lib/discobox/identity/<project>/<pool>/agent.key` in the
  container; `docker exec <c> /opt/discobox/current/features/core/discobox-sandbox-agent
  provision identity --key <it>` prints its public half, which must equal
  `sqlite3 .tmp/discobox/discobox.db "select public_key from pools where id='<pool>'"`.
- A failed apply lands whole in the pool's `errorMessage`
  (`d admin pool ls` cuts it); `d admin pool get <id> -o json | jq -r
  .errorMessage` reads it, though jq has rejected that output while the
  message held multi-line provision logs.
- An in-place re-apply: edit a pool bundle feature, wait for the watcher's
  `built pool-agent-bundle` and the new `DISCOBOX_POOL_AGENT_BUNDLE` in `.env`;
  the container's ID and `StartedAt` stay, and `readlink
  /opt/discobox/bundles/by-name/*` moves to the new digest.
- Identity survives `docker restart` and `docker rm -f` of the container (the
  identity directory is a host bind mount): the recreated box re-enrolls the
  same key. Delete a test pool with `d admin pool rm <id>`.
- The release manifest: `./build/discobox-server manifest` refuses in a dev
  build (its `:latest` defaults); render the release link with `RELEASE_TAG=v9.9.9
  go tool task release:binary TARGET_OS=linux TARGET_ARCH=amd64
  REGISTRY=ghcr.io/example RELEASE_REPO=example/discobox --dry` and run its
  `go run -ldflags=... ./server/cmd/discobox-server manifest`. Never run
  `discobox-server` with any other argument to "try" a flag: it starts a server.

# Verifying a pool build (the shared builder and its registry)

`docker build` in a `-H shell` box goes to the pool's buildkitd through the
mediator, and the result comes back from `registry.discobox.internal` (ADR
26-10-29-160). The dev loop re-applies the pool bundle in place on a change to
`pool-agent/`; wait until `docker exec <pool> grep -q '<new string>'
/etc/discobox/buildkitd.toml` (or the unit's binary) and the units'
`ActiveEnterTimestamp` is after it.

- A fresh box has dockerd socket-activated: `systemctl is-active docker`
  reads `inactive` until the first `docker` call; just build.
- `d exec <box> -- sh -c 'docker build -t x . && docker run --rm x'`; the
  pull shows as `registry.discobox.internal` rows in `d admin audit http
  --discobox <box>`. A build failing on `HEAD http://127.0.0.1:5000/...: 400`
  is buildkitd talking plaintext to the TLS registry: its toml lost
  `http = false`.
- Probes worth running from the box: `curl -x $HTTP_PROXY --noproxy ''
  http://127.0.0.1:5000/v2/` (403 from the proxy), `https://registry.discobox.internal/v2/_catalog`
  and another sandbox's path (403 from the front), `FROM
  127.0.0.1:5000/<other>/x` (denied by policy), `docker buildx build
  --builder discobox-pool --cache-to type=registry,ref=127.0.0.1:5000/<other>/c`
  (PermissionDenied).
- A name that resolves to loopback (`localtest.me`) leaves the dev pool
  through its upstream proxy (the outer discobox, `172.17.0.1:17008`) and
  reaches the *outer* pool, whose registry is older code: a `200 {}` there is
  not the dev pool's.
- Through a tunnel: the edge recipe above, plus a copy of
  `bridge-buildkit.json` with `wss://localhost:8443/tunnel/buildkit` and its
  own `listenAddress` run as a second `proxy-bridge`, `docker buildx create
  --name tun --driver remote tcp://<that address>`, then `docker buildx build
  --builder tun --push -t registry.discobox.internal/<box id>/t:1 .`.
- `d admin box purge <box>` removes `<pool build>/registry/docker/registry/v2/repositories/<box id>`.

# Verifying a pool reached over a control-plane channel (ADR 26-10-30-875)

The dev loop's own Docker pool is a channel pool when it has no
`controlPlaneUrl` (check `controlPlaneChannel` in the pool container's
`/etc/discobox/pool-agent/bootstrap.json`). A `vm` provider on a remote driver
(boxd) is one too, and needs a boxd key: see
[Verifying a machine pool](#verifying-a-machine-pool-machinesandboxruntime-a-disco-vm-drivers-provider-type).
The channel is also driven end to end in tests:
`server/providers/poolruntime/channel_test.go` and `channel_redial_test.go`
(the server's side, a dropped channel's redial grace included),
`pool-agent/cpchannel/cpchannel_test.go` (the agent's) and
`server/providers/discovm/pooledge_test.go`.

- Stall the dev pool's channel: `docker pause` the pool container stalls the
  server's end, and `kill -STOP` of `./build/discobox-server` stalls the
  agent's. Under 30 seconds the channel survives; over 45 it drops. The server
  logs to `.tmp/discobox/state/server.log` and dumps into
  `.tmp/discobox/state/channel-stalls`; the agent logs to
  `journalctl -u 'discobox-pool-agent@*'` in the container.
- The pool agent bundle rebuilds a few minutes after an edit. Confirm the new
  agent is running before reading its side.
- Evidence on a real channel pool: the server logs `pool control-plane
  channel open`; the agent's `journalctl -u 'discobox-pool-agent@*'` logs
  `waiting for the control plane to open its channel` then `control-plane
  channel open`, and `/etc/discobox/pool-agent/bootstrap.json` has
  `controlPlaneChannel: true` and the socket URL. `curl --unix-socket
  /run/discobox/control-plane.sock http://cp/api/projects` on the pool machine is
  a 401 (`...reaches only that pool's routes`), `/healthz` a 200.
- Restart the server: the agent logs `control-plane channel closed`, then
  `open` again within seconds, the same pid.

# Verifying the pool's gate and request progress without a box

For a change to what a box's API call meets on its way (`proxyagent.Gate`,
`pkg/requestprogress`), when a real box can't be made (an archil box: no
containers). Seam probe in scratch copies, before and after: `git archive
HEAD | tar -x -C $S/before`, and the working tree into `$S/after` (`git
ls-files -co --exclude-standard -z | tar --null -T - -cf - | tar -x -C
$S/after`). In each copy, never the checkout:

- Shorten `requestprogress`'s `heartbeat` (to 300ms, say), and add a
  `probe_export.go` to `pool-agent/proxyagent` exporting a function that
  does `WriteResolveContext(layout.ContainerAt(dir), …, cpURL, token)`,
  `newSecretResolver`, sets `gateClient.Timeout` (1s), and calls `Gate` with
  a `POST https://api.discobox.internal/api/projects/default/sandboxes/<id>/repair`.
- A `pool-agent/cmd/probe` main serves the control plane as
  `httptest.NewServer(requestprogress.Middleware(h))`, where `h` reports a
  phase, sleeps past the window, and answers. Before #1848 it fails at the
  window with `Client.Timeout exceeded while awaiting headers`; after, it is
  answered. Also run it with `h` silent: it must still be cut.
- The real CLI against a fake control plane with the same middleware (a main
  in the copy's `internal/cmd`): `admin box repair` first lists
  `GET /api/projects/default/sandboxes` (`{"sandboxes":[…]}`, each with `id`,
  `projectId`, `createdByUserId`, `displayName`, `config.name`, `runtime`
  `desiredState`/`state` (`ready`)/`generation`/`observedGeneration`,
  `createdAt`, `updatedAt`), then posts the repair. `curl -sv -X POST` on it
  shows each `102`.

# Verifying an archil pool's server side without Archil (a fake API)

No Archil key needed: the archil driver takes `driver.baseUrl`, so point it at
a small fake on loopback and watch what the server asks of it.

- Run an isolated server (above) on a copy of the loop's database with its
  pools, providers and `reconcile_dirty` deleted, so it touches no Docker.
  Add `DISCOBOX_PROVIDER_ENDPOINTS=127.0.0.1:<port>` and
  `SSL_CERT_FILE=<system bundle + your cert>` to its env. The endpoint must
  be **https**: the server refuses `http://127.0.0.1:…` whatever the
  operator lists, though the driver's `--driver-base-url` help says http to
  loopback is allowed. Serve the fake with a throwaway self-signed cert for
  `IP:127.0.0.1` (Python `http.server` wrapped in `ssl`).
- The fake answers `GET /api/sandboxes` with `{"sandboxes":[]}` and
  `GET /api/disks` with `[]` (a bare array); a lookup by name lists both, and
  any other answer fails the pool's reconcile as "cannot be looked up". Log
  every request, with the first characters of `Authorization`: an archil
  pool's machine is made (`POST /api/sandboxes`, its key file a sentinel,
  ADR 26-11-11-080 §9), so a fake that answers it 503 keeps the pool
  "starting the VM" without Archil; a server from before #1562 sends none
  (the pool is blocked).
- `resolve-driver-key` (what the pool's proxy asks for its engine's
  sentinel) with no pool machine: stop the server, give a pool row a
  `public_key` of your own (the mint recipe under
  [a pool route as the dev pool](#verifying-a-pool-route-as-the-dev-pool-the-asset-api-any-pool-agentpoolid))
  and `runtime_state` `{"key":{"sentinel":"key-<32 of [a-z2-7]>"}}`, start it
  and POST `{"sentinel","host"}` as that pool at once (the next reconcile
  may rewrite the record). The host is the provider's `driver.baseUrl` host
  when it has one (127.0.0.1 here), else the region's control plane.
- Never make an archil provider with a dummy key on the dev loop itself: its
  pool's lookup and removal both list Archil's real API, which refuses the
  key, so the pool can never be deleted (removal retries forever), and
  `driver.baseUrl` cannot be changed while the provider has pools.
- Kill the servers and the fake by pid: `pkill -f <pattern>` kills your own
  tool shell when the pattern is in its command line.

# Verifying a machine pool (`MachineSandboxRuntime`, a disco-vm driver's provider type)

- A machine pool needs a remote driver: boxd and a key in the `vm`
  provider's `apiKey`; a box's is a sentinel swapped in boxd's token
  exchange, which serves the server's calls but not a pool machine's
  (below). A `controlPlaneUrl` is needed only for a pool that should dial
  out: without one the server opens a control-plane channel to the pool's
  agent (ADR 26-10-30-875), so a dev loop with no public URL can run it. The
  agent logs "waiting for the control plane to open its channel", then
  "control-plane channel open"; the server logs "pool control-plane channel
  open", and warns once a minute while one will not. Its pool's lifecycle — create, key issue, renewal and
  revocation, re-adoption, the blocked and opt-in paths — is driven on
  disco-vm's fake driver in `server/providers/discovm/poolmachine_test.go`,
  its sandboxes' in `pool-agent/sandboxruntime/machine_test.go`. What reaches a dev box is the
  sandbox agent's pool-only `POST .../cache/clear`, signed with a
  `cache-clear` token from the pool's identity key (above) and `curl`ed on
  `127.0.0.1:3003` from `d exec`. **On a dev box it empties the whole pool's
  caches.** A Docker box's cache paths are binds of its pool's shared cache:
  `/nix` is shared, and `~/.cache`, `~/go/pkg/mod`, `~/.npm`, `~/.rustup` and
  the agent version store are shared by every box with the same uid. So one
  call empties them under every running box of that pool, and stops none of
  them first. Every path it answers is now empty for the whole pool. Drive it
  only on a pool whose caches you can lose: a pool of your own (`d admin pool
  create`, recipe above) or the isolated server's. Otherwise the unit test
  `sandbox-agent/boot/clearcache_test.go` and the router test
  `sandbox-agent/server/cache_clear_test.go` cover it.
- A boxd credential through discobox-access works as the dev loop's
  provider's `driver.apiKey`, for the server's own calls to boxd, when its
  secret has the route `'POST app.boxd.sh/api/v1/auth/token body=/api_key'`. disco-vm
  POSTs a `bxd_` key to that exchange as `{"api_key":"<key>"}`; a sentinel
  inferred from a `bxd_` key keeps the prefix, and egress swaps it at the
  `body=` place (`proxy/internal/secrets/body.go`). A key without the prefix
  goes out as the gRPC bearer instead, which that route refuses. Body places
  need the egress the box sits behind at v0.19.4-rc.1 or later: an older one
  forwards the sentinel, boxd refuses it, and the run is reported
  unverified.
  - **The exchange puts a real credential in the box.** boxd returns a token
    with the key's full reach over the org (list, create, exec in and delete
    every machine), valid until it expires; the box holds it unswapped, and
    unbinding the secret does not end it. Anything the box runs can read it,
    or send the sentinel to the exchange itself. So the throwaway-org rule
    below holds for a sentinel exactly as for a real key.
  - **A boxd pool does not need it.** A boxd pool's machine holds no key: it
    authenticates in-machine, through the boxd metadata endpoint that
    `machine.Definition.InMachine` names, which the pool blocks from its
    sandboxes, proxy and builder. Its pool's lifecycle is the fake driver's
    to verify.

  Do not put the real key in the box instead: a real secret in a box
  bypasses the placeholder model — anything the box runs can read it,
  nothing records or revokes its use, and the isolated server's provider
  config holds it too. The fake driver stays the default. An ad hoc live boxd run needs the user's
  approval: it takes a key of a throwaway boxd org, which the user
  revokes, with that org's machines, when the run ends, and say so in the
  report.
- The live run's recipe is `scripts/live-run.sh`: `go tool task
  live-run:build`, then `go tool task live-run DRIVER=boxd -- --egress-narrowed no`
  in a manager-launched validation box with a pinned commit, dedicated test
  keys and a local server. The script takes the provider key from
  the raw binding's variable (`BOXD_API_KEY`) through jq's environment,
  never on a command line. Before its warm-pool check it runs the on-demand
  step: a discobox asked for on a second pool of the provider before that
  pool is up, each stage (pool up, provisioned, harness, egress through the
  pool's proxy) timed from the request and bounded by `--pool-timeout`
  (the harness by `--harness-timeout`);
  `--on-demand no` leaves it out. In a box, verify a change to it with
  `go tool task live-run DRIVER=boxd DRY_RUN=1`, which calls nothing and
  reads no key, and `go test ./test/liverun`, which runs it against
  stand-in `discobox`, `disco-vm` and `curl` commands. A stand-in's answer
  is copied from what the real component sends (the proxy answers a denied
  CONNECT and a denied plain-HTTP request alike with 403 and a JSON body,
  `{"message":"blocked by proxy: host denied: …"}`, and closes the CONNECT's connection after it), never
  written from what the script expects.
  The run's own server reaches the provider's API through this box's proxy,
  so one started under `env -i` (the isolated server, above) needs this
  box's `HTTP(S)_PROXY`, `ALL_PROXY`, `NO_PROXY` and `SSL_CERT_FILE` in its
  env file, as the upgrade recipe's does. Without them the script's
  preflight stops after the provider is made: `admin provider check` answers
  `unreachable`, `network is unreachable`. With no `--harness` the run uses
  `claude-code`, since a fresh server's project has no default harness.
  `go test ./test/liverun` needs `rev` on `PATH` (its stand-in reverses the
  prompt with it), which this box's shell may lack.
- On an isolated server (above) with `controlPlaneUrl` a host boxd cannot
  reach, a pool gets as far as its agent's first call to the control plane:
  the machine is made, keyed, placed, enrolled and provisioned (`provision
  apply` dials nothing; the server placed the pool bundle), which the console
  shows (`admin pool
  console <pool>` with `script -qec`, files under `/etc/discobox/pool-agent`).
  What boxd holds is read with a scratch `go run` (from `server/`) of
  `boxd.New(machine.Config{Pool: "prov-…", Keys: …}).Instances`, which
  shows each machine's `Isolated` and `Networks`, and that delete left none.
- A boxd pool's server-side path (lookup, the driver's `Check`, create) with
  no account: on an isolated server started with
  `DISCOBOX_PROVIDER_ENDPOINTS=127.0.0.1` and `SSL_CERT_FILE=<stand-in
  cert>` (both endpoints must be TLS: an `http` `tokenUrl` is refused, and
  an untrusted cert reads as unreachable: a failed gRPC handshake is
  `Unavailable`, a failed token exchange a `*url.Error`, which is a
  `net.Error`), point `--driver-addr 127.0.0.1:<port>` at a scratch gRPC
  server (its own module, outside the tree) whose
  `grpc.UnknownServiceHandler` logs each method and answers
  `emptypb.Empty` (an empty `ListVms`, `ListSnapshots`) or a status, with a
  key without the `bxd_` prefix (sent as the bearer, no exchange). The
  lookup runs `ListVms`/`ListSnapshots`, a pool with no machine then has its
  keys revoked by name (`ListApiKeys`), `Check` is `Whoami`, and create
  starts at `GetConfig`; the log of methods shows how far a pass got.
- Do not create a `boxd` provider in the dev loop without a working
  `driver.apiKey`: its pool fails naming the key, and so does deleting it, since the stateless engine asks boxd
  whether the pool's machine exists, and its keys are revoked by name. The
  pool stays `failed` in the loop's database. Use an isolated server (above)
  for it.

- A placement onto a new agent layer (a machine box's `admin box repair`
  after the agent bundle moved) runs live on an archil pool of an isolated
  server: make the box on one agent bundle, restart the server with
  `DISCOBOX_AGENT_BUNDLE` and a copy of the dev manifest
  (`DISCOBOX_DEV_DOCKER_IMAGE_MANIFEST`) naming a repacked layout, and
  repair. Move the layer's digest by bumping one entry's mtime in the
  layer tar (re-gzip, then fix the config's `diff_ids`, manifest and
  index digests). An added file is refused (`not the agent layer: it holds
  …`): the agent layer's file set is fixed. The guest's `journalctl -b`
  shows the old agent's units stopped before `/etc/discobox/sandbox.json`'s
  ctime only on the first repair onto a layer: once the pool has the
  bundle cached, the copy lands before boot starts the agent at all.
- A rebuild of a machine box is always in place, on the root it has: the
  pool never asks disco-vm for a new root. On an archil pool, drive one with
  `stop`, `admin box update --harness <other>`, `start`, after leaving a
  marker in `/opt` (the root) and one in `~`: both are there after it. The
  pool runtime's side is `TestMachineSpecChangeRebuildsInPlace` and
  `TestMachineRecordAskingANewRootIsRebuiltInPlace` (a `machine.json` an
  older pool left asking for a new root).

# Verifying a pool's handover (`poolunits`, `handover`, ADR 26-11-26-536)

The dev pool runs the same units as a disco-vm pool machine: socket units
`discobox-pool-*.socket`, and the agent and proxy in slots
`discobox-pool-agent@{a,b}` / `discobox-proxy@{a,b}`. The slot it runs is in
`/var/lib/discobox/pool-units.json`; `systemctl show -P StatusText <unit>`
says `standby`, `active` or `draining`.

- **Force one on the dev pool** (`docker exec` into `discobox-vm-<pool>`): a
  Docker pool never asks for a handover, and `units apply` moves nothing
  until what the slot started with moves. Append a comment line to
  `/etc/discobox/pool-agent/environment`, then run
  `docker exec -e DISCOBOX_POOL_HAND_OVER=1 <c> /usr/local/bin/discobox-pool-agent units apply`.
  Without the variable it restarts the running slot instead. Delete the
  comment lines afterwards.
- **What to drive across it**: a `discobox exec <box> -- sh -c 'for i in $(seq
  1 60); do echo tick $i; sleep 1; done'` (through the old agent), a
  throttled download inside the box (`curl --limit-rate 40k` of a ~3MB file,
  through the old proxy), and new `discobox exec … echo` calls every second
  or two. Each from a bash script: zsh does not word-split `$D` for a
  command held in a variable.
- **A rebind**: adding or removing a socket (`DISCOBOX_POOL_TUNNEL_URL="wss://…"`
  appended to the environment file adds the tunnels socket) makes `units
  apply` stop every slot socket, then the slots, and bind them again.
- **A channel pool** (what boxd and archil are): an `exec` provider with no
  `controlPlaneUrl` on this host's Docker (the driver script in "Verifying a
  pool reached over a control-plane channel" above, with `agentPort` other
  than the dev pool's). Its container does not inherit this box's egress
  proxy, so a box on it reaches nothing outside: drive execs, not egress.
  The agent's journal shows `took over`, `pool agent serving`, then
  `control-plane channel open` and one `pool marked ready` within a few
  seconds (the draining agent's channel closes once every request on it is answered).
- **On Archil**: an isolated server with the raw key (provider `--type
  archil`, `driver.region`), a pool and a box; change the provider's
  `sandboxIdleTimeout` (`admin provider update --config … --secret
  driver.apiKey=@<raw key file>`, which replaces the config) and the server
  places the pool again and hands over. Every exec there reaches Archil
  through the pool proxy, whose credential resolves over the control-plane
  channel: a channel gap shows as `could not be resolved` on new execs.
- **An archil box with a data disk** (made while the provider had
  `driver.dataDisk` on, under a pool agent pinned to a disco-vm from before
  vm#293): disco-vm keeps it working and the pool knows nothing of the disk.
  Make one on an isolated server built from a commit with the old pin, the
  provider created with `driver.dataDisk: true`; then rebuild the server and
  pool agent from the change and `admin box repair`/restart so the pool
  agent moves. Check on Archil (`disco-vm --driver archil --pool
  prov-<provider> inspect <box machine>` and `GET /api/disks`) that it
  starts, stops and runs `exec` with `~` still on `/.discobox/data`, that a
  spec change rebuilds it in place (a marker in `/opt` and one in `~` both
  kept), and that `discobox rm` plus a purge deletes its disk
  (`…--sbx-…--data`) with it. A provider whose stored config still has
  `driver.dataDisk` opens as one without it (disco-vm logs a warning); the
  field is no longer shown. Right after a handover (a server restart makes
  one) a pool move waits on the old slot's drain, `pool waits for its last
  handover to drain` (#1855): on a throwaway pool, stopping the slot whose
  `systemctl show -P StatusText discobox-pool-agent@{a,b}
  discobox-proxy@{a,b}` says `draining` (slots alternate with each
  handover: never assume `a`) on the pool machine (`disco-vm --driver archil
  --pool prov-<provider> exec pool-<pool> sh -c …`) lets it move at once.
- **Clean up**: `discobox rm` only archives, and an archived box still holds
  its pool: purge with `POST /api/projects/default/sandboxes/<id>/purge` on
  `http://127.0.0.1:8080`, then `admin pool rm` and
  `admin provider rm`.
- A non-TTY `exec` whose stream is cut while a newer agent already answers
  exits 1 with `the stream ended without an exit status`, saying whether the
  exec is still running (before #1831 it exited 0 with its output cut short).

# Verifying an upgrade from a release (server first, pool agents after)

For anything about the window where the server is already on the new build and
a pool's agent is still the previous release's (#523): run the release's server
in isolated dirs, make boxes, then start this tree's server on the same data.

- `gh release download vX.Y.Z --repo discobox-ai/discobox -p discobox-linux-amd64
  -p discobox-server-linux-amd64` into `$S/rel`. **Never run the release server
  bare, even with `--help`**: it ignores the flag and starts on the default
  `~/.local/share/discobox` and `~/.config/discobox`, with its own pool.
- An env file with `HOME`, `DISCOBOX_SERVER_LISTEN=http://127.0.0.1:8095`,
  `DISCOBOX_{DATA,CONFIG,CACHE,STATE}_DIR` and `DATABASE_DSN=sqlite3://…` all
  under `$S/up`, and `unset DISCOBOX_SERVER`. Run the release server under it
  (`run_in_background`), and drive it with the release CLI
  (`--server http://127.0.0.1:8095`, `run -H shell -d --no-source`, `stop`).
- A server run under `env -i` has no egress: add this box's `HTTP(S)_PROXY`,
  `ALL_PROXY`, `NO_PROXY` and `SSL_CERT_FILE` lines to the env file, or it
  cannot pull its release bundles (`network is unreachable`). Any `unix://`
  listener it is given goes under the workspace
  (`/workspace/discobox/.tmp/<name>/s.sock`), never `/tmp`: a release pool
  reaches the server through that socket's directory, mounted from the Docker
  daemon's filesystem, which does not see an agent shell's `/tmp`; the pool
  agent then crash-loops on `dial unix …: no such file` and the pool never
  becomes healthy.
- Stop it, then run this tree's server under the same env plus
  `DISCOBOX_ENV_FILE=/workspace/discobox/.env` (the loop's images and bundles).
  Build that binary yourself (`cd server && go build -o $S/… ./cmd/discobox-server`),
  since `build/discobox-server` moves under you. Its pool reconcile replaces the
  old agent about a minute later, and its `/healthz` answers 503
  `upgrading_pools` (with `poolsUpgrading`) until every pool it had is on the
  new agent, at most 5 minutes (ADR 26-11-14-624); the server log names each
  pool and what it waits on. Wait for settled health (`status` `ready`, no
  `poolsUpgrading`), and time it, before you drive a box — unless what you are
  verifying is that window itself, which a client reaches only by not waiting
  (a remote endpoint, a raw API call). Read box state from the
  sqlite DB (`state, generation, observed_generation, error_message`) as well as
  `admin box ls`.
- A server that fails to start on the old release's database is itself a
  finding: the migration must take every release's seeds (2ade8b9a). Don't
  edit the database to get past it.
- Pools share this box's Docker daemon and `/var/lib/discobox` with the dev loop.
  Clean up afterwards by name: `docker rm -f` every container matching the test
  pool's ID, `docker volume rm discobox-pool-<pool>-docker`, and `sudo rm -rf
  /var/lib/discobox/{identity,cache/projects,proxy/projects}/<project>`. Never
  remove the loop's project.

# Verifying what a new sandbox agent finds after replacing an old one

An agent replaced partway through a launch is a few milliseconds wide, so make
it with a stalled copy of the old agent. In a `git archive HEAD` copy, add
`time.Sleep(time.Hour)` where the old agent should stop, such as after
`s.execs.Create` in `terminal.Service.Create` for the primary. Build it, the
unchanged old agent, and yours with `CGO_ENABLED=0 go build
./cmd/discobox-sandbox-agent` from `sandbox-agent/`.

- Copy each into a dev box with `docker exec -i <box> sh -c 'cat >
  /var/lib/discobox/agent-<name> && chmod 755 /var/lib/discobox/agent-<name>'`.
- Swap agents with a drop-in under
  `/etc/systemd/system/discobox-sandbox-agent.service.d/` that sets an empty
  `ExecStart=` and then `ExecStart=/var/lib/discobox/agent-<name> --config
  /etc/discobox/sandbox.json`, then `daemon-reload` and restart the service.
- To launch a new primary, delete the current one with `admin terminal rm`,
  then restart into the stalled agent.
- Runtime records are `/run/discobox/agent-terminals/<exec-id>.json`.
  Exec units are `discobox-exec-*`.
- A box from a repository whose `.discobox/settings.json` is
  `{"features":{"rex":true}}` has rex. Check `runtime` in the primary's record.
  A primary launch waits one minute for rex, so a slow install leaves the
  first primary on the shim. Delete that one, and the next one runs on rex.
