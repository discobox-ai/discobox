# SSH ingress

[GET /api/ssh/connect](connect_route.go) carries SSH over a WebSocket on the
API listener. HTTP first establishes operator access. SSH then authenticates
the user's key for a particular destination. Public `GET /api/ssh` supplies
the host key to pin. Persisting that key in `server_state` preserves trust
across restarts and database moves.

[Username resolution](route.go) identifies a project and sandbox before
grant selection. A bare sandbox ID or prefix searches across projects.
The qualified form splits at the last dot and resolves the sandbox within
the chosen project. Ambiguity and absence both fail authentication.

[The server](server.go) checks the data directory's `authorized_keys` first.
A matching file grant acts as the default user. A project grant acts as its
enrolling user with limited exec and forwarding scopes. Record the resolved
destination and grant in SSH permissions through handshake completion.
[Grants](grants.go) rechecks open connections against the source that
admitted them. Cancellation of the outer HTTP request must also close SSH.

Session channels run through sandbox exec. Direct TCP and Unix socket
channels use the agent's attach protocol. Separate input and output close
frames preserve half-close across WebSockets. Reject unsupported channels
and global forwarding requests.
