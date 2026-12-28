# GitHub Copilot Harness Design

The `copilot` bundle: GitHub Copilot CLI (`@github/copilot`). Its slug,
folder, image and hook provider are all `copilot`. What every harness shares
is in [`harness/DESIGN.md`](../DESIGN.md); this is what is particular to
Copilot.

## Image

- **`egressHosts`** is empty until Copilot's hosts are established from its own
  documentation (ADR 26-10-01-032 §3), so a restricted project lists them
  itself.
- **The updater is off**: `COPILOT_AUTO_UPDATE=false` in the env layer, since
  the agent version store is the version source.
- Copilot unpacks itself under `~/.cache/copilot/pkg` on first run (about
  185 MB per version), which the base layer's `%HOME%/.cache` volume already
  makes per-user pool cache.
- Copilot's memory has no setting or variable that names where it keeps
  memories, so it is not pointed at the source-data mount.

## Hooks

The managed layer is `/etc/github-copilot/policy.d/discobox.json`. Copilot
loads every file in that directory as **policy** hooks, beside the user's own
(`~/.copilot/hooks`, the `hooks` setting) rather than instead of them, and
keeps them when the user's settings say `disableAllHooks`. Its
`/etc/github-copilot/managed-settings.json` is read too, but not for hooks.
The file uses Copilot's own hook schema (`version: 1`, `bash` commands) and
publishes all fifteen of its events.

## Credentials and settings

A box signs in inside Copilot, by `/login` or with a token
([ADR 26-10-02-840](../../docs/adr/26-10-02-840-the-copilot-harness-takes-its-github-token-from-the-environment.md)).
`/login`'s browser sign-in calls back to a port it picks fresh each run
(`listen(0)`; GitHub accepts any loopback port); device code is the way when
that port is taken on the user's machine. Its token is an OAuth App `gho_`
token with `repo` scope among others; a fine-grained PAT with only "Copilot
Requests" is the least-privilege alternative.

`harness.providers` declares `github` with the `signIn` a client outside a
box runs (ADR 26-12-15-359 §1): GitHub's `device-code` flow with Copilot's
OAuth App client and scopes. GitHub's device grant issues no refresh token,
so the entry is `token`-typed and declares no renewal.

- **Storage is `~/.copilot/config.json`**, Copilot's own state file (JSON
  under `//` comment lines): `authTokens["<host>:<login>"].token`, for the
  account `lastLoggedInUser` names. A sandbox has no keychain, and Copilot
  stores the token in plaintext only under `storeTokenPlaintext`. The harness
  declares `config.json` a credential file with no secret leaves. A login
  made with `/login` in a box therefore stays in that box, real token
  included, and the agent's restore loop never writes over it. The sandbox agent writes a delivered
  `config.json`, such as one from a file override, only when the home has no
  `config.json` yet (ADR 26-12-18-506 §8). The agent cannot tell
  the delivered file from one that Copilot rewrote, because nothing in the
  file marks which is which. A change to that file override reaches a new
  box, but not a box that already has the file.
- **One `token` secret, `COPILOT_GITHUB_TOKEN`, delivered in the
  environment.** Copilot documents that variable for headless use and it
  outranks a stored login; `gh` and git never read it, and Copilot strips it
  from the environment of the commands its agent runs. Neither sign-in yields
  anything to refresh.
- **Only github.com.** The `github` provider signs in to github.com. An
  Enterprise Cloud account also needs `COPILOT_GH_HOST` set in every
  sandbox, and the harness does not set it.
- **The token is held to Copilot's own traffic.** `COPILOT_GITHUB_TOKEN`
  declares routes (ADR 26-10-02-924), which a sign-in writes onto the secret:
  Copilot's own endpoints under `githubcopilot.com` (its model, embedding,
  telemetry, read-only MCP and agent-memory paths) and `api.github.com` (its
  token exchange and the CLI's releases) are allowed. A separate binding
  supplies credentials for other GitHub operations.
- Older logins whose saved lists contained a block are unavailable after
  migration. Enroll the login again under the current bundle policy. A new
  credential takes the image's current routes.
- **The policy baseline is two switches.** `COPILOT_ALLOW_ALL=true` in the
  image's env trusts the directory Copilot starts in — without it an
  interactive launch stops on a folder-trust dialog that `--allow-all` does
  not skip — and the launcher passes `--allow-all`, since the variable alone
  leaves an interactive session on manual approval. A launch prompt goes to
  `--interactive=`, whose `=` keeps a prompt starting with a dash a prompt,
  and one over an argument's limit goes there as `discobox-harness-prompt`'s
  pointer to its file (ADR 26-12-01-209 §3).
- **A resume continues only a session there is.** `--continue` with none
  opens an empty one and the prompt is lost. It resumes the newest
  `session-state/<id>/` holding an `events.jsonl`, which Copilot writes with
  the first message, from any directory, so the launcher continues only when
  one exists and otherwise starts fresh with the prompt (Copilot 1.0.122).

## A sign-in from a client

Copilot reads its token from the environment, so a sign-in needs no writer:
the launcher's sentinel at `harness.providers`' variable is the login (see
[A sign-in in the launcher](../DESIGN.md#a-sign-in-in-the-launcher)).
