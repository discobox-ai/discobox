# Sandbox agent review

## Routes told by their path

- Exercise the authenticator with the generated router. Scope selection must
  normalize escaped letters the same way as dispatch while retaining encoded
  slashes. Check [cache clear](server/cache_clear_test.go), file access and
  inventory routes, including both read and write scopes.
- Propagate the caller from the verified token to every exec event. Reserve
  agent attribution for autonomous actions. Preserve historical caller
  data when relaunching. See [caller tests](server/caller_test.go).

## Provisioning and identity

- Resolve the process and the port watcher's identity through the same
  [resolver](runuser/DESIGN.md). Set supplementary groups explicitly on
  Linux. Test unequal IDs, a missing account and the single-account path.
- Run repository reads behind source delivery. Keep checkout discovery
  separate from the exec's requested working directory. Re-run convergence
  on a modified checkout in [source tests](sourceconverge/converge_test.go).
- When discovering provisioned image services, account for declarations
  installed asynchronously or on retry. Test with the declaration initially
  absent. A service starting early may have missed its executable too.
- Preserve user ownership on existing home and cache trees. Cache clearing
  must skip nested data volumes. Verify a failed hostname or boot wiring
  step cannot strand the guest in a repeated shutdown.
- Follow the [provisioning review](provision/REVIEW.md) for tool installs.
  A change to the agent binary also affects lightweight Docker and runtime
  subcommands. Avoid expensive initialization before dispatch.

## Supervision and terminal I/O

- Hand the supervisor's lifetime lock to the shim with its open descriptor.
  Test agent restart with the old run still alive. A status read failure
  cannot establish that a unit disappeared.
- Place workload processes under the cap before allowing guest code to fork.
  Preserve argv, descriptors, environment, credentials and exec errors.
  Read back the kernel limit. Systemd accepting a setting does not prove
  the controller is active.
- For input-relative waits use the explicit send timestamp. Terminal focus
  reports also move the general activity clock. Require a status report
  after the wait point. Exercise the [actual wait route](server/terminal_io_test.go)
  with a harness that already ended.
- In [resume tests](execs/shim_resume_test.go), keep draining frames while
  waiting for acknowledgements. Use a test process rather than shell traps
  to observe signal bursts. Bound waits on pipes inherited by descendants.
- Compare stored state before writing or waking watchers. Test unchanged
  execs with maps, and long histories with few live runs. Polling must
  avoid triggering its own next update.

## Credentials and configuration

- Keep credential documents inside the home while allowing links that
  resolve within it. Serialize writers with the launcher lock, releasing
  it before invoking a restore command that acquires it. Preserve unrelated
  logins and keep credential contents out of logs and arguments.
- Check current sentinels, displaced bindings, overrides and revocation on
  both create and relaunch. Inspect persisted records in
  [raw environment tests](execs/rawenv_test.go).
- Reload in-memory secret readers before publishing readiness. Test a move
  to another pool with older revision numbers and a restart awaiting
  redelivery. Restore managed skills from the journal before applying more
  changes. Include symlink shadowing in [skill tests](terminal/skills_test.go).

## Networking and power

- Use the shared bridge file and dial configuration for every pool client.
  Check provider DNS changes after resolver takeover yields. For a new
  network interface, confirm the stub's firewall excludes pool peers while
  retaining nested container access.
- Keep internal listeners out of port discovery even for a root run user.
  Count authenticated connections in fixtures because port probes can
  connect first. The desktop's activation socket must survive display exit.
- Drain both fsnotify channels. Reconcile on watcher errors and keep
  subscription changes outside the drain loop to avoid Windows deadlocks.
- Exercise autostop with live tunnels, long writes, passive reads and
  reconnects. Use temporary marker, lease and wake paths. Test wake times
  across whole-second serialization in [sleep tests](autostop/sleepwake_test.go).
- Treat a container's kernel log as shared host data. Keep unrelated
  sandbox messages out of its diagnostics.
