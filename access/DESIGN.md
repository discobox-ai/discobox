# Agent credential CLI

`discobox-access` is the portable client of the
[agent credentials protocol](../docs/agent-credentials-protocol.md).
Keep it independently distributable. It learns the service URL and token
through [agentcreds](../pkg/agentcreds) and needs no sandbox configuration,
runtime imports or route parser. The service interprets routes and policy
documents so approval and enforcement share the same meaning.

## Request and delivery

A request can ask to use a credential, delegate it to child sandboxes,
or both. Check each part separately. Ordinary use needs a variable and
a destination. SSH use rejects a variable because the pool authenticates
on the sandbox's behalf. Delegation has its own routes or policies and
no variable of its own.

The CLI reports grants without transporting credential values. An existing
shell can use `env` for current sentinels and authorized file paths. Raw
environment values reach newly launched processes through the sandbox
agent. Trust requests concern an endpoint's certificate and do not grant
permission to send a credential there.

## Automation

For `request --json` and `trust --json`, stdin supplies the request fields,
including whether to wait. Wait durations are separate. A positive
`timeoutSeconds` overrides `--timeout`. For credential requests the same
precedence applies to `deliveryTimeoutSeconds` and `--delivery-timeout`.
Omitting either field leaves its flag or default in effect.

A local wait ending leaves the service request intact. Preserve the ID
and kind so the caller can resume without submitting a duplicate. Pending
approval and pending delivery require different follow-up. A denial of
one part still matters even if another part succeeded. Keep the result
on stdout and progress and diagnostics on stderr. See
[exit statuses and help](cli.go) and the [bundled skill](skills/discobox-access/SKILL.md).
