# A Project's Rex Endpoint

`/rex/{projectId}/api/control` and `/api/data` are one Rex server to a Rex
client, the official rex CLI or Rex Desktop, whose sessions are the
project's boxes
([ADR 26-12-08-817](../../../docs/adr/26-12-08-817-rex-server-runs-every-terminal-and-exec-in-a-box-and-the-sandbox-agent-keeps-its-api-over-it.md) §9).
`ProjectAuthorizer` holds the route to the project's members, as it does
`/projects/{projectId}/…` (`default` included); no role route names it.

```mermaid
flowchart LR
  C[Rex client] -->|/rex/p/api/control| E[rexproject.Endpoint]
  E -->|answers itself| P[session.list, bootstrap,<br/>target.resolve, server.*]
  E -->|one upstream per box reached| R1[box 1's Rex route]
  E --> R2[box 2's Rex route]
  R1 --> X1[rex-server]
  R2 --> X2[rex-server]
```

- **It routes.** What is about the project (the session list and bootstrap,
  `target.resolve` for a session, `server.*`, the client's own state) it
  answers. What is about a session, its blocks or their creators it forwards
  to the box owning the session, over the box's Rex route, on one control
  connection per box the client reaches. It forwards only the methods
  `pkg/rexrelay.Forwarded` lists, as the box's route does, and refuses the
  rest with `not_supported`. A request is read by exact keys, from the
  canonical form it is forwarded in (`rexrelay.ReadRequest`).
- **As the caller.** The endpoint lists and dials a project's boxes as the
  principal of the client's newest connection (`client.actAs`), so the
  sandbox service grants the lease as it would the caller's own attach. A
  client outlives its connection, so its context is the server's, never a
  request's, and carries the principal on its own. A client resumes, and a
  ticket or stream token works, only for the caller it was made for, scopes
  included (`caller`): a credential holding less starts a client of its own
  and never inherits the box connections one with more opened.
- **Only while a member.** The sandbox service checks a user's scopes, not
  their membership, and a client outlives the request the project
  authorization admitted. So the endpoint asks that authorization again
  (`Access`: `auth.ProjectAuthorizer.Member`, on the current-read store):
  - Before every box list and dial it makes for the client (`actAs`), so a
    user who left reaches no box after, the ones made since included.
  - Before a request goes on to a box the client already reached, once the
    client's last answer is older than 30 seconds (`staleAfter`).
  - For every caller holding clients, every 15 seconds (`enforce`, the recipe
    of `sshd.Grants`). A check that cannot answer ends nothing there, as an
    SSH grant's does; the client's lists, dials and stale requests fail
    closed until one answers.
  - A refusal ends the client and its box connections, and closes its
    connection with a policy violation, which a client does not resume from.
    So a removed user's open client reaches the boxes it already reached for
    at most 15 seconds.
- **Until its credential expires.** A discobot assertion's expiry
  (`Principal.Expires`) is the only way discobot's word on membership
  reaches a connection already open, since membership is discobot's to
  know. So the control connection, and each data connection, ends at its
  credential's expiry, without a close frame, as one that lost its network
  does. The client reconnects through discobot, which vouches for it again,
  and resumes, its box connections and streams with it. Lists and dials are
  refused for an expired credential in the meantime. The alternative, keeping
  the connection and refusing only new lists and dials after expiry, would
  leave a person discobot no longer vouches for typing into the boxes they
  already reached for as long as the connection lasts.
- **IDs.** A box's session ID is its own to that box. The project's is
  derived from the box's ID, keyed by a secret of the endpoint's
  (`namedID`), and so is the client's own ID each box knows it by. Both are
  rewritten each way, everywhere in a message but what is typed or shown
  (`data`, `text`). A session is labeled with the box's name. The IDs change
  when the server starts again, as a rex's do when it does.
- **A box speaks for itself.** A box's rex, which the box's user can
  replace, hands the endpoint what the client reads. A box's message naming
  any session but its own is dropped (`errForeign`), and the key keeps a box
  from computing a sibling's ID: no box can speak for another.
- **Events.** The events of every box the client has reached (attached to,
  or sent a session's request) reach it as one stream, with the endpoint's
  sequence. A response's `seq` is the endpoint's at the request. A box the
  client is attached to that goes away is its `session_destroyed`, followed
  by `session_created` only if the box is back within `recoverFor` (30
  seconds). A box back later is heard from again only once the client sends
  it a request. One recovery runs per box connection at a time. A connection
  `connect` fails to finish making (a box whose rex answers its hello and then
  has no session, as while it restarts) is discarded, not lost, and its caller
  retries it: recovery's retry runs every 2 seconds, and a client's request
  is answered with the failure. A box the client has not reached sends it nothing, and the
  project's boxes are not watched, so a client following every session hears
  of no box it has not reached (#2493).
- **Starting boxes.** A client's request starts a stopped box, as an attach
  does. The endpoint's own reconnect to a box whose connection dropped, and
  a data connection, start none: a box that stopped under a client that left
  it open stays stopped (`Boxes.Dial`'s `start`).
- **Data.** A data ticket or stream token a box hands out is replaced by one
  of the endpoint's, bound to the caller and the box, single-use, and
  expiring as rex's do. The data connection presents it, the endpoint
  presents the box's to the box's Rex route, and passes the stream through.
- **Reconnection.** A client dropped without a close frame is kept for 60
  seconds, with its upstreams, and resumes by its reconnect token, as rex
  keeps one. A reconnect that comes before the old connection is found gone,
  as one after a network drop does, takes the client over from it. A client whose request the server ended (its shutdown, a peer
  revoked) is not kept, and every client ends with the server.
- **Bounded.**
  - A client's requests to one box queue eight deep, then hold the client's
    reads. So does a fifth bootstrap or target lookup while four are
    answered (`maxWork`).
  - A message waits at most 30 seconds (`writeWait`) for a client or a box
    to take it, which then loses its connection: a slow or stuck client
    holds back only its own boxes' streams, each of which rex bounds on its
    side.
  - The tickets, stream tokens and dropped clients held for reconnects are
    capped per project (`maxPending`), so one project's boxes and clients
    use up no other project's.
  - The client's end runs `pkg/wskeepalive`'s keepalive, through
    `rexrelay.Client`.
- **One server's.** Clients, tickets, stream tokens and the ID key are in
  the server's memory. With several servers on one database, a client's data
  connections and its reconnection must reach the server its control
  connection did; one that reaches another is refused as an unknown ticket
  or client (#2487).
