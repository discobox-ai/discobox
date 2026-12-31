# Control-plane request tokens

[Manager](auth.go) signs short-lived tokens for requests to pool and sandbox
agents. The server keeps the issuer's private key in `server_state` under
`worker_agent_request_issuer` and seals it when encryption is configured.
Bootstrap distributes the public key. Concurrent creators must read the
winning key through an authoritative connection.

A client lease carries a token provider so the caller can mint fresh
credentials for the operation. Bind the token to the receiving audience,
project, pool and scopes. Sandbox-agent tokens also name the sandbox.
For an exec, carry the [caller](../../../../pkg/execcaller) as IDs in the
signed claim. A pool-agent token rejects a known caller. A sandbox status
probe issued to the hosting pool needs no exec attribution.

Keep the issuer's startup re-sealing and [offline migration check](../../server/migrate_database.go)
in step with the server's other durable keys.
