# Sandbox configuration

The pool renders a [layered document](document.go) for a specific agent.
A sandbox can keep that agent and its bootstrap across pool upgrades.
Check compatibility in both directions when changing either wire format.

## Static and dynamic

The bootstrap, `sandbox.json`, fixes identity, trust anchors, pool endpoints
and launch configuration for the lifetime of that runtime. Select its API
version from the agent's [declared readers](apiversion.go). An unlabeled
bundle reads only the legacy version. Keep old documents byte-stable when
rendering them again. A changed digest can restart a machine sandbox even
when the launch behavior is identical.

[RuntimeConfig](runtimeconfig.go) replaces the pool's previous view in full.
Omission removes dynamic state. Older revisions are ignored and a different
document at the current revision is rejected. Older agents reject unknown
fields, so the pool checks advertised capabilities before sending extensions
such as secret metadata or raw delivery modes. `SecretEnv` carries sentinels.
`RawSecrets` specifies delivery modes only. The agent retrieves raw values
separately.

## Repository settings

The client and agent can read the same `.discobox/settings.json` at different
versions. Use [RepositorySettings.Settings](settings.go) for both. The client
can warn on unknown keys, excluding `$schema`. A client-only `sources` entry
must leave the project layer nil. An empty layer has a different digest
and can trigger a needless rebuild.

[Effective](effective.go) merges the layers once at the pool. Runtime
environment entries and files take precedence over image defaults.
A project may add files at unclaimed paths and replace launch commands.
The image owns the harness credential declaration. Use `CredentialDeclaration`
for its fallback when reading older bootstraps.

## Readiness

A materialized checkout can still change the launch configuration. The pool
must read the delivered project layer and decide whether to rebuild before
granting readiness through runtime config. A sandbox configured for pool
delivery waits for its first document even when no source needs delivery.
See the [readiness tests](../../sandbox-agent/sourcesready/sourcesready_test.go).
