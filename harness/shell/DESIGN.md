# Shell harness

The login shell, and the end of the harness resolution chain. Its declaration
is [`harness.json`](harness.json); what every built-in shares is
[`../DESIGN.md`](../DESIGN.md#built-in-harness-shape).

| Identity | |
| --- | --- |
| Directory, harness ID and built-in config slug | `shell` (`harness.ShellSlug`, reserved) |
| Bundle | `discobox-harness-shell` |

It declares every part absent, with a reason: the platform already ships the
shell, so there is no install; its reserved slug withholds the harness-run
convention, since a command typed into this terminal would be a second shell
inside the first, so there is no launcher (it is otherwise an ordinary
harness in every mechanism that touches it, ADR 0043, ADR 0086 §3); and there
is no agent to trust a folder, remember anything, sign in, publish hooks or
save anything back: it collects no credentials and declares no destination
policy. Its env and volumes are the platform's layer, and its label names no
identity beyond its reserved slug, the platform API version it runs on and
the description shown to a person choosing a harness.

Its bundle is its label alone, built by `harness/Dockerfile`'s `label` stage:
no feature, and so no layer and no `agent.conf`, which is what the shell's
bundle has always been; the agent version store leaves it alone.
Its adapter is the empty one the shape requires, and its bundle does not
carry it.
