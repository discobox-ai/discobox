# OIDC trust

[ADR 26-12-02-549](../../../../docs/adr/26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
makes issuers and rules operator-managed resources. The generated server API
serves them under `/oidc-issuers` and `/oidc-rules`. Issuers have unique URLs.
Rules reference one issuer and one project by ID. Both relationships cascade
on deletion. The store reads trust from the authoritative database, including
on authentication, so removing trust takes effect on the next request.

The resource checks an issuer's algorithms and primes its key cache before
installing it. Rules require a top-level claim beyond the listed standard JWT
claims. The [auth package](../../auth/DESIGN.md) owns verification, matching,
and authorization. Its in-memory cache holds keys by immutable issuer record
ID and never caches project mappings.
