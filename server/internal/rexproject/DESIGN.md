# Project Rex endpoint

The [endpoint](endpoint.go) presents visible sandboxes as sessions of one
Rex server under `/api/rex/{projectId}`. It answers project-wide questions and
forwards allowed session methods over a separate control connection to each
sandbox the client reaches. [Shared relay rules](../../../pkg/rexrelay)
govern both ends. The sandbox's own route starts at `/rex`.

A sandbox controls its own Rex process. [Rewriting](rewrite.go) namespaces
identifiers by sandbox, preserves terminal content and rejects messages
claiming another sandbox's session. The endpoint assigns the merged event
sequence. It sees events from connected sandboxes, not a project-wide watch.

A resumable client outlives an HTTP request. Retain the authenticated principal
for operations, bind resume and single-use data tickets to the same caller
and scopes, and recheck project access before listing or dialing. Existing
connections also need periodic checks. Expiry ends the connection so the
client can reconnect with fresh credentials. Revocation ends the client and
its upstream connections.

A user request can start a stopped sandbox. Background recovery and data
connections must leave it stopped. Clients, tickets and ID mappings are local
to the server process.
