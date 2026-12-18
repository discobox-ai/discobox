# OIDC trust

[ADR 26-12-02-549](../../../../docs/adr/26-12-02-549-an-external-workload-presents-an-oidc-id-token-and-acts-in-one-project-with-a-fixed-role.md)
makes issuers and rules operator-managed resources. The generated server API
serves them under `/api/oidc-issuers` and `/api/oidc-rules`. Issuers have unique URLs.
Rules reference one issuer and one project by ID. Both relationships cascade
on deletion. The store reads trust from the authoritative database, including
on authentication, so removing trust takes effect on the next request. The
committed-read handle keeps those reads off SQLite’s single writer.

An issuer is for workloads or for people, chosen when it is added and fixed
afterwards. A people issuer takes no rules
([ADR 26-12-14-049](../../../../docs/adr/26-12-14-049-a-person-signs-in-through-an-identity-provider-and-a-projects-admins-grant-their-role.md)
§1). Adding one is refused unless `authRequired` is on, `listen` has an iroh
endpoint, and every live server sharing the database is at
`model.ServerLevelPeople` or above (`cluster.Member.MembersBelow`). While a
people issuer exists, the service checks the live servers again every minute,
logs an error for an older one, and marks the issuer impaired in its listing.
Deleting one ends what its people hold open.

The resource checks an issuer's algorithms and primes its key cache before
installing or replacing its settings. Updates keep the issuer URL, ID and
all existing rules. Rules require a top-level claim beyond the listed standard JWT
claims. The [auth package](../../auth/DESIGN.md) owns verification, matching,
and authorization. Its in-memory cache holds keys by immutable issuer record
ID, checks static JWKS against the current record on each verification, and
never caches project mappings. Discovery refreshes on an unknown key ID or
on the first use after five minutes, with the last successfully fetched keys
retained in memory during outages. Requests with a cached key can proceed
while discovery runs. A request missing its key waits for the shared refresh.
