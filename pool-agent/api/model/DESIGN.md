# Pool API model

Both the pool agent and the control plane's [pool client](../../../server/providers/poolruntime)
use these aliases. Change [pool.yaml](../openapi/pool.yaml) and run
`go tool task generate` at the repository root. [Generation](../../generate.go)
runs ogen before deriving aliases from the schemas it actually emitted.
Transport and validation stay in [gen](../gen).

[errors.go](errors.go) also holds hand-written wire contracts. Several different
outcomes share HTTP 409, including a completed create and an archived sandbox.
Match the problem type, never the detail text. For proxied responses that
cannot carry a problem document, preserve the headers that identify who
answered and whether the sandbox was running.
