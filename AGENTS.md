# Repository Guidelines

## Project Structure

- Root module `github.com/discobox-ai/discobox`: stable contracts/API module.
  `go.work` joins it and the nested modules below.
- `vm-image`: the pool VM guest image every VM-backed provider boots, plus the
  libkrunfw-patched kernel libkrun alone needs. Both are released on their own
  lines and pulled from a registry at run time.
- `api`: the Server REST API contract: canonical OpenAPI documents
  (`api/openapi`), ogen-generated scaffolds (`api/gen`, `api/sandboxgen`),
  model aliases (`api/model`), and their generators (`api/internal`).
- `cli`: nested Go module for the `discobox` CLI.
- `cli/cmd/discobox`: CLI entrypoint.
- `cli/internal/cli`: CLI command implementation.
- `server`: nested Go module for the control plane implementation.
- `server/cmd/discobox-server`: HTTP server entrypoint.
- `server/internal/server`: server startup and HTTP router wiring.
- `server/internal/handlers`: HTTP API handlers.
- `server/internal/service`: aggregates the resource services and owns process-level service startup, shutdown, and default data.
- `server/internal/resources`: per-resource API services, lifecycle intent, and the reconcilers that converge it.
- `server/internal/reconcile`: level-triggered reconciliation engine (dirty set, lease-based claiming).
- `server/internal/sandbox`: sandbox provider Go contract, provider manager, and shared provider types.
- `server/internal/store`: database access, split by resource.
- `server/internal/database`: database setup and resolution.
- `server/internal/auth`: API authentication and authorization; `auth/poolagent` signs control-plane requests to pool agents.
- `server/providers`: Docker, VM, cloud, and pool-backed provider implementations.
  `server/providers/dockerworker/sandbox-image` is the Docker driver's Ubuntu
  sandbox base image every sandbox container runs, with its platform and
  harness bundles applied, and every Docker pool's container, with the pool
  bundle applied; an earlier release's copy is every archil machine's
  default base.
- `pool-agent`: nested Go module for the pool agent implementation.
- `pool-agent/cmd/discobox-pool-agent`: pool agent entrypoint.
- `sandbox-agent`: nested Go module for the sandbox agent runtime environment, and the platform bundle's build context.
- `access`: nested Go module for `discobox-access`, the in-sandbox client of the agent credentials protocol.
- `termpane`: nested Go module; a reusable Bubble Tea component that draws a live terminal from any stream. No dependency on the rest of the repository.
- `pkg`: the root module's shared cross-module library packages (`pkg/execstream`,
  `pkg/agentcreds`, `pkg/sandboxconfig`, `pkg/sandboxuser`, `pkg/runcca`,
  `pkg/endpoint`, and more); see the package map in `DESIGN.md`. New shared
  packages go here, not at the repository root.
- `harness`, `proxy`: root-module components kept at the root because each is
  a component in its own right (one bundle build context per harness; the pool
  proxy) rather than a library package.
- `internal/cmd`: development and build tools, under `internal` because they are
  this repository's own and nothing outside it should build them:
  `discobox-docker-image-watch` (local sandbox base image, and agent, pool,
  platform and harness bundle, rebuild watcher), `discobox-dev-lock` (one `task dev` loop per checkout),
  `discobox-dev-server` (the `task dev` run step that keeps the server's output in its log),
  `discobox-dev-ha` (`task dev:ha`'s HA manager: PostgreSQL, two or three servers
  behind the local socket, and their rolling restart on a rebuild),
  `discobox-gzip` (portable file compression for the build),
  `discobox-server-manifest` (the server manifest a release CLI is linked with),
  `discobox-installers` (stamps the install scripts a release uploads with that
  release and its binaries' digests), `discobox-installer-logo` (draws the console's
  mark into those scripts, from the console's own cell data), `discobox-winres` (the
  Windows version resource a release executable links, and the check that it did),
  `discobox-main-build` (a main build's version, and the pruning of main builds
  older than fourteen days),
  `discobox-vm-pins` (the release's refusal of a pool VM guest or kernel pin older
  than `vm-image/`),
  `discobox-adr-index` (the ADR index, printed from `docs/adr`'s files, and the
  check that each ADR has the heading and Status line it reads, a heading ID
  matching its file name and unique, and no dead relative links).
- `scripts`: shell and Node helpers the Taskfile and hooks run, and
  `scripts/ubuntu-apt`, the apt setup every Ubuntu image stage runs.
- `.agents/skills` (`.claude/skills` links to it): this repository's own skills
  (`add-harness`, `release`, `verify-recipes`). The shared SDLC skills
  (`commit`, `develop`, `deliver-issue`, `triage-issue`, `orchestrate-issues`,
  `verify`, `test-fix`, `open-pr`, `push-main`) are not here: they live in
  `discobox-ai/skills` and are changed there. A repository cannot add a skills
  source itself (ADR 26-10-14-294): the project adds it once with `discobox admin
  skills add https://github.com/discobox-ai/skills`, or one box gets it with
  `discobox run --skills https://github.com/discobox-ai/skills`. A discobox made
  without it has none of these skills.
- `docs`: user/developer documentation and ADRs (`docs/adr`).
- `assets/brand`: the brand art and the design language every surface follows:
  the console, the desktop app, the website and documents. `LANGUAGE.md` says
  what each colour, typeface and component is for; `tokens.json` holds the
  values (rendered to `tokens.css` by `go tool task brand:tokens`). Read it
  before changing how anything looks, and change a value there, never in a
  consumer.
- `test`: Bats integration tests, the end-to-end CLI and server upgrade tests (`test/e2e`), the test-only harness stub image, and terminal performance tests.
- `DESIGN.md` / `REVIEW.md`: package-local design and review notes. Read the closest files in the current package and its parents before making design-sensitive changes.

## Shared Libraries

<!-- repostd:shared-libraries -->
Look in [`github.com/discobox-ai/x`](https://github.com/discobox-ai/x)
before writing a generic helper: file locks, durable writes, front matter,
git, server configuration, server-sent events, IDs and more are there
already. Its README lists every package in a line; `go doc
github.com/discobox-ai/x/<pkg>` shows one. Take it with `go get
github.com/discobox-ai/x@main`.

Code moves into `x` only once it is shared in fact: a second repository
needs it now, not someday. Until then it stays in this repository's
`internal/`. When it moves, it moves whole, with its tests, and every
repository that had a copy switches to it.
<!-- /repostd:shared-libraries -->

In this repository:

- Put a new package that more than one module here needs in the root module's
  `pkg/`, not in `internal/`.
- `internal/filelock`, `pkg/fsdurable`, `pkg/sse`, `pkg/declared`, and
  `sandbox-agent/sharedfile` have copies in `x`. Use the local package until
  #2978 switches this repository to the `x` copies. Never import both.

## Git Workflow

Work directly on whatever branch is already checked out. If the session starts
on `main`, commit to `main`; if it starts on a feature branch, keep committing
to that branch.

Do not create new branches or worktrees unless explicitly told to.

## Commands

The toolchain comes from the Nix flake. Enter it with `nix develop`, or let
direnv do it via `.envrc`; every command below assumes that shell.

Use Taskfile targets through the Go tool-managed `task` binary:

```bash
go tool task --list
```

Common targets:

```bash
go tool task test       # root module tests
go tool task test:all   # root and nested module tests
go tool task check      # static checks
go tool task check-hooks # wait for background hook work and report what failed
go tool task rerun-hooks # re-run failed or never-run hooks
go tool task generate   # regenerate generated files
go tool task build      # build all binaries and local Docker images
```

What CI runs, and what to run before pushing something build-related:

```bash
go tool task ci:check   # check, dead code, shellcheck, the windows/amd64 and darwin/arm64 cross type-checks, and Dockerfile COPY paths
go tool task ci:test    # every module's tests, the way CI runs them
go tool task verify     # fmt, go.mod, generated files, and Mermaid are current
```

At the end of a code-changing task, run `go tool task check-hooks` before
handing work back. The hooks in `.discobox/hooks` run in the background as
files change — formatting, tidy, codegen, Dockerfile builds, lint, shellcheck,
tests, Mermaid validation, and whether a `task dev` loop's build is broken — and
this is what reports whether any of them failed. If its output looks stale, meaning a
reported failure names code you have already fixed, run
`go tool task rerun-hooks` and check again. The hooks are this repository's;
what runs them is the `discobox-hooks` tool from `discobox-ai/hooks`,
declared in the root `go.mod`.

`go tool task dev:ha` runs two or three servers on one PostgreSQL (in Docker)
behind the local socket, and restarts them one at a time on a rebuild, so the
API stays up through it; see `server/DESIGN.md` "Several Servers on One
Database".

`go tool task dev:pprof` profiles the running dev server (`DISCOBOX_PPROF_LISTEN=off
go tool task dev` turns its listener off), and `go tool task dev:pprof SERVER=N`
profiles server-N of `dev:ha`; see `server/DESIGN.md` "Runtime Observability".

Prefer adding or updating `Taskfile.yml` targets instead of documenting ad hoc
commands here.

## Implementation Quality

Prefer proper structural changes over compatibility shims or narrow patches.

- Do not introduce optional interfaces for behavior that the system now
  requires. Add required methods to the core interface and update all
  implementations.
- Avoid optional interfaces by default. Use them only when the optionality
  provides an actual functional runtime benefit inherent to the system, such as
  a capability that genuinely may or may not exist at runtime. Do not use
  optional interfaces to avoid updating implementations, preserve old call
  shapes, or make a diff smaller.
- Do not add wrapper types, adapter layers, or small abstraction seams just to
  avoid touching callers. If the design belongs in an existing core type, put
  it there.
- Do not add helper wrappers around existing functions just to preserve old call
  shapes or reduce call-site edits. Change the call sites directly instead;
  unnecessary wrappers become maintenance cruft.
- Treat existing databases and persisted state as durable. Do not delete or
  recreate a database to apply a schema change. Design schema changes with a
  safe upgrade path, including migrations and backfills when required.
- Avoid tiny tactical patches when the correct fix crosses package boundaries.
  Follow the ownership path through the codebase and update the model,
  interfaces, implementations, tests, and call sites together.
- Keep abstractions justified by durable ownership or meaningful complexity
  reduction. If an abstraction only exists to make the diff smaller, remove it.

## Package Design Docs

Design guidance lives next to the code it describes:

- `DESIGN.md` explains the design of that package and its subdirectories.
- `REVIEW.md` lists review rules and pitfalls for that package and its subdirectories.

When working in a package, read `DESIGN.md` and `REVIEW.md` from the repository
root down to the package directory. Parent files provide broader context; closer
files override or specialize that guidance.

Lay out `DESIGN.md` files as a drill-down hierarchy:

- Root docs describe the system-level architecture and how major components
  relate.
- Child package docs describe that component's architecture at one deeper level.
- Do not duplicate lower-level details in parent docs; link to the child package
  or design doc instead.
- Prefer proper Mermaid diagrams for high-level structure and flows.
- Keep design and review docs optimized for LLM/agent context: short,
  directive, and easy to scan.
- Reference well-known patterns and project-specific decisions instead of
  explaining general concepts or restating code-level details.

## Architecture Decision Records

`docs/adr` records decisions and the alternatives rejected. Write an ADR only
when a plausible alternative was rejected for a non-obvious reason, or something
was deferred with a condition for revisiting it. Otherwise skip it and update
the relevant `DESIGN.md`; most changes need no ADR.

ADRs are immutable once accepted — supersede, never edit the decision. A wrong
identifier (a heading's ID, a dead link, a cross-reference citing the wrong ADR
or section) is a mechanical correction made in place; `docs/adr/README.md`
says which. ADRs live outside the `DESIGN.md`/`REVIEW.md` drill-down hierarchy
and are not read root-down: they are history, while `DESIGN.md` is current
state.

An ADR's ID is `YY-MM-DD-RRR`: the date it is written plus three random decimal
digits, generated rather than taken from a sequence, so concurrent branches
cannot collide. Never renumber an ADR, and never pick "the next number" — ADRs
`0001`–`0149` predate the scheme and keep their four-digit numbers, except four
renumbered to resolve a duplicated number. See `docs/adr/README.md`.

The ADR index is not a file: `go tool task adr:index` prints every ADR's ID,
title and status from the ADR files (`-- -status proposed` to filter). An ADR's
PR adds only its own file; never add an index row or list to
`docs/adr/README.md`, which would make every other open ADR PR conflict.

The process is Nygard-style ADRs plus current-state design docs:

1. Draft the ADR as `Proposed` and land it on its own before implementation.
   Flipping it to `Accepted` is the decision gate; implementation builds
   against an accepted ADR.
2. During implementation, the accepted ADR is the spec. `DESIGN.md` never
   describes in-progress or planned work.
3. Every change that alters the architecture updates the affected `DESIGN.md`
   files in the same change as the code, so design docs and code are never out
   of sync.
4. Sequencing and implementation plans belong in the task/branch that does the
   work, never in an ADR or `DESIGN.md`.
5. If implementation proves a decision wrong: amend while nothing has shipped
   against it, supersede after.

See `docs/adr/README.md`.
