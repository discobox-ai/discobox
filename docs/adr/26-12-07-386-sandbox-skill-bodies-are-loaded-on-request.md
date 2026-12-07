# 26-12-07-386 — Sandbox skill bodies are loaded on request

- **Status**: Accepted with the implementation of #1994
- **Date**: 2026-12-07
- **Issue**: [#1994](https://github.com/discobox-ai/discobox/issues/1994)
- **Supersedes**: [26-12-02-624](26-12-02-624-a-sandboxs-skills-live-in-their-own-table-and-sqlite-reclaims-freed-pages.md) §1's automatic
  skill-body reads for single-sandbox lookups

## Context

The sandbox row keeps skill names, and a separate row keeps the create-time
bodies. An ordinary single-sandbox lookup still fetched and decoded that
second row whenever names were present. The profiled server averaged about
180 KB of skills per sandbox. Terminal access, harness configuration polls
and pool reports paid that cost while using only the sandbox's other fields.

## Decision

Ordinary lookups return the stored skill names. The project-scoped lookup
offers an explicit option to load the bodies for reconciliation and export.
When a sandbox has no skill names, an opted-in lookup also skips the second
query. Reconciliation includes the bodies in the spec fingerprint and
container provisioning. Export includes them in the archive manifest.

The separate table, create and delete transactions, migration and SQLite
reclamation from the prior decision still apply. The public sandbox GET and
list responses continue to expose skill names. Export remains the API
operation that returns the complete manifest.

## Alternatives considered

Keeping implicit reads and introducing lighter variants for selected hot
callers would leave future ordinary callers paying for a manifest they may
never use. Requiring opt-in where the manifest is consumed makes the cost
visible at those call sites.

## Consequences

A caller that fingerprints, delivers or exports a sandbox manifest must
request the bodies. Ordinary reads avoid the secondary query and decode.
