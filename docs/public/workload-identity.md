# Workload identity with OpenID Connect

This page covers CI jobs and other services. For people, see
[Sharing a server](people.md).

An external workload can use a signed OIDC token to call the Discobox API in
one project. An operator enrolls the issuer and adds a rule that matches
claims in its tokens. The workload can create discoboxes and operate the ones
it created. It can also read its project's discobox list and event stream,
the pool and harness catalogs, and skills sources. Project settings, secrets,
delegation, and server administration are reserved for other callers.

Set a separate audience for each Discobox server. Anyone holding a valid token
can use it until it expires. Use HTTPS for a remote HTTP listener and keep the
token out of logs. Starting with this change, an invalid or unrecognized bearer
receives HTTP 401, including on servers that allow tokenless local access.
Remove any obsolete `DISCOBOX_TOKEN` that previously had no effect.

## GitHub Actions

From an operator client, use the project's ID and the repository's immutable
numeric ID. Restrict the rule to the workflow and ref that should have
access. GitHub's [OIDC claim reference][github-claims] describes the claim
formats.

```sh
discobox admin oidc issuer add https://token.actions.githubusercontent.com \
  --audience https://discobox.example.com \
  --label github-actions

discobox admin oidc rule add ISSUER_ID PROJECT_ID \
  --claim repository_id=123456789 \
  --claim workflow_ref=acme/app/.github/workflows/discobox.yml@refs/heads/main \
  --claim event_name=push \
  --label app-main-ci
```

Use the issuer ID printed by the first command. The issuer is shared by
GitHub repositories, so a chosen audience alone does not identify your
repository.

In the trusted job, request a token for that audience and write it to a
private file. This example assumes the Discobox CLI is installed and the
server is reachable from the runner.

```yaml
permissions:
  id-token: write

steps:
  - name: List discoboxes
    shell: bash
    run: |
      umask 077
      token_file="$(mktemp)"
      trap 'rm -f "$token_file"' EXIT
      curl -fsS --get \
        -H "Authorization: Bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
        --data-urlencode audience=https://discobox.example.com \
        "$ACTIONS_ID_TOKEN_REQUEST_URL" | jq -er .value > "$token_file"
      discobox --server https://discobox.example.com --token-file "$token_file" ls
```

## Kubernetes service accounts

Mount a projected service-account token with a dedicated audience.

```yaml
volumes:
  - name: discobox-token
    projected:
      sources:
        - serviceAccountToken:
            path: token
            audience: https://discobox.example.com
            expirationSeconds: 3600
```

Enroll the cluster's exact HTTPS issuer URL. If the server cannot reach the
issuer, pass its public JWKS to `issuer add` with `--jwks-file`. Use an exact
service-account subject in the rule.

```sh
discobox admin oidc issuer add https://issuer.k8s.example.com \
  --audience https://discobox.example.com --jwks-file ./jwks.json
discobox admin oidc rule add ISSUER_ID PROJECT_ID \
  --claim sub=system:serviceaccount:ci:discobox-runner
```

Mount the volume at a path such as `/var/run/discobox` and set
`DISCOBOX_TOKEN_FILE=/var/run/discobox/token`. The CLI reads it for every API
request, so kubelet rotation takes effect without restarting the CLI.

## Managing trust

Use `discobox admin oidc issuer ls` and `discobox admin oidc rule ls` to inspect
the records. Each `--claim name=value` must match a top-level string or a
member of a string array. A token matching rules for different projects is
refused. The project alias `default` resolves to the matched rule's project.

Use `rule rm RULE_ID` or `issuer rm ISSUER_ID` under `discobox admin oidc` to
revoke access on the next request. Removing an issuer also removes its rules.
Existing streams continue until closed, and discoboxes retain their recorded
creator. Keep an enrolled operator peer for management when turning on
`authRequired`.

Discobox verifies the signature, exact issuer, audience and timestamps with
one minute of clock leeway. Signing algorithms default to RS256 and ES256.
Discovery keys are fetched when the issuer is added and refreshed on a new
key ID or after five minutes of use, at most once every 30 seconds per issuer.
A running server can recognize tokens signed by keys it cached before an
outage. A server without cached discovery keys needs the issuer to be
reachable. To rotate static keys while keeping all existing rules, run
`discobox admin oidc issuer update ID --audience AUDIENCE --jwks-file PATH`.
Provide the desired algorithms and label again when using custom values.
Omit `--jwks-file` to switch the issuer to discovery.

[github-claims]: https://docs.github.com/en/actions/reference/security/oidc
