# Server API model

This package gives callers a stable import path for named server schema
types. [Generated aliases](aliases_gen.go) preserve type identity with
[ogen's output](../gen). Clients, handlers and validation stay in the
generated package.

Change [server.yaml](../openapi/server.yaml) and run `go tool task generate`
from the repository root. [Generation](../../generate.go) derives aliases
from the schemas ogen actually emits. A schema with no named Go type has
no alias.

[Problem types](errors.go) are hand-written wire contracts. A caller may
need to distinguish a superseded start from another HTTP 409 without
parsing a message. The [pool API](../../pool-agent/api/model/DESIGN.md)
has its own contract. The sandbox's [bootstrap and runtime documents](../../pkg/sandboxconfig/DESIGN.md)
are independent of the REST model.
