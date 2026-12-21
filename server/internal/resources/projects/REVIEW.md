# Projects Review

- A new field a person can set that makes the server dial an address, read its own environment, or use its Docker daemon or registry logins is refused to people or checked by `sandbox.EndpointPolicy`, and the model records that a person set it (`model.PersonWrite`). Why: anyone who signs in can be a project's admin (ADR 26-12-14-049 §5).
- A new refusal in a resource's create path (`CreateSandboxProviderInstance`, `CreatePool`) is checked against project copy, which re-creates every provider and pool through those creates: a refusal of something a source project can hold fails the whole copy part-way. Why: it happened twice — retired `vm` rows (#1006, see `store/REVIEW.md`) and the 409 on a disabled provider's pools (#1556), which copy now leaves behind.
- A new `model.Secret` column is copied in `copySecret`, which names every field it carries: one left out is lost in the copied project with nothing to restore it. Why: the secret's `account` and `plan` were missed when added (#1475).
- A credential stored for an address is not kept when a person changes the
  address. Why: keeping it sends one admin's credential wherever another points
  the pool's outbound proxy.
- A stored name copied through a create that checks it (a provider's or a
  pool's) passes through `services.CopiedName` first. Why: a row from before
  the check can hold a name its create refuses, which fails the whole copy,
  and an escaped name can pass the API's length limit, which fails a client's
  whole listing.
