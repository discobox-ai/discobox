# 26-12-04-993 — A denial carries the person's message to the box that asked

- **Status**: Accepted with #2083.
- **Date**: 2026-12-04
- **Issue**: [#2081](https://github.com/discobox-ai/discobox/issues/2081)
- **Relates to**:
  [26-10-27-880](26-10-27-880-access-to-a-secret-is-a-binding-held-to-static-routes-and-no-judge-decides-it.md)
  (secret requests);
  [0149](0149-a-host-certificate-is-trusted-for-one-sandbox-when-a-person-pins-it.md)
  (trust requests);
  [26-11-02-022](26-11-02-022-a-credential-request-names-its-policies-and-asks-to-use-and-to-delegate-at-once.md)
  §4 (a request's status as the protocol reports it);
  [26-11-03-970](26-11-03-970-a-discobox-adopts-another-as-its-child-when-a-person-approves.md)
  (adoption requests);
  [26-12-01-790](26-12-01-790-a-discobox-asks-for-discobox-api-access-and-a-person-turns-it-on-until-turned-off.md)
  (API access requests).

## Context

A box asks a person for four kinds of thing, each a request a person answers
yes or no: a credential (`SecretRequest`), trust for a host's certificate
(`HostTrustRequest`), adoption of another box (`AdoptionRequest`), and
discobox API access (`APIAccessRequest`). As built at `d67c8972`:

- **API.** The four deny routes, `deny-secret-request`, `deny-trust-request`,
  `deny-adoption-request` and `deny-api-access-request`
  (`api/openapi/server.yaml`), take no body and answer 204.
- **Stored.** `SecretRequest`, `AdoptionRequest` and `APIAccessRequest`
  record `DecidedBy` and `DecidedAt`. `HostTrustRequest` records neither: who
  denied a trust, and when, is lost (`server/internal/model/hosttrust.go`).
- **Box side.** `agentcreds.RequestStatus` and `TrustRequestStatus`
  (`pkg/agentcreds`) carry a status and nothing else about a denial, so
  `discobox-access request --wait` and `trust --wait` print `denied`. The
  in-box `discobox api-access request` and `discobox adopt` read the API's
  own request object and print "was denied".
- **CLI.** `discobox secret request deny`, `trust request deny` and
  `api-access deny` take only `REQUEST_ID`. Adoption has no CLI deny: the
  console is where it is answered.
- **Console.** Every approval dialog offers Accept and Deny; the `DataSource`
  deny methods take only the request's ID (`cli/internal/tui/data.go`).

An agent told only "denied" cannot tell why. It asks again the same way,
gives up, or guesses at a workaround, when the person who denied it often
knows exactly what would have been approved ("too wide: ask for read-only on
discobox-ai/vm only").

## Decision

### 1. A denial may carry one message, for the whole request

Every deny route takes an optional JSON body, `{"message": "…"}`. The body
itself is optional: a client that sends none denies with no message, as
before. The message is the answerer's words to the box: why, and what to do
instead.

There is one message per request, not one per part. A secret request's use
and delegate parts are denied together by the deny route, so one message
covers what was denied.

### 2. It is plain text, at most 4096 bytes

The server trims surrounding whitespace; what is left blank is no message.
It refuses, with 400, a message over 4096 bytes, one that is not valid UTF-8,
and one with a control character other than newline and tab. It refuses
rather than strips, so the person sees that what they typed was not sent as
typed. Every surface that prints it still prints it through its
terminal-safe escaping, as it does a justification.

### 3. It is stored with the request, beside who answered

Each of the four request rows gains a `message` column (text, not null,
default empty), and the API's request object a `message` field, omitted when
empty. `HostTrustRequest` also gains `decidedBy` and `decidedAt`, written on
approve and deny, so every kind of request records who answered and when.
The columns are additions with defaults, which the schema migration adds to
existing rows as empty; a row decided before this has no message and, for a
trust request, no `decidedBy`.

A request closed by the system (its box deleted, `DenySandboxOpenRequestsTx`)
carries no message.

### 4. The box that asked receives it with the denial

- **Protocol.** `agentcreds.RequestStatus` and `TrustRequestStatus` gain
  `message`, set when the request is denied and the answer had one. The
  control plane's sandbox status documents carry it, and the pool agent
  passes it through; nothing on the way reads it.
- **`discobox-access`.** `request` and `trust`, and `wait` on either, print
  it under the denied status in their text output, and carry it as
  `message` in `--json`. Its skill tells the agent to read the message and
  act on what it says, rather than ask again unchanged.
- **In-box `discobox` commands.** `api-access request` and `adopt` include
  the message in the error they exit with on a denial.

Only the message reaches the box, not who denied it: the box has nothing to
do with the person's identity, and the project's people see it in the
listings below.

### 5. The CLI and the console offer it on every deny

- **CLI.** `secret request deny`, `trust request deny` and `api-access deny`
  take `-m/--message MESSAGE` or `--message-file FILE` (`-` for stdin), not
  both. Each request kind's `get` shows the message and who decided, and its
  `--json` listing carries the fields. No adoption deny command is added:
  the console remains where adoption is answered.
- **Console.** Every approval dialog that has Deny gains a third action,
  "Deny with message…", which asks for the message and then denies with it.
  Deny itself is unchanged: denying with no message stays one choice.
  A credential request whose every part is set to deny in its form denies
  with no message, as Deny does.

## Alternatives rejected

- **A message on approve too** ("approved for 4h; ask again for longer"), as
  the issue raises. The field is named `message`, not `denyMessage`, so an
  approval can carry one later with no rename. But approval is several forms
  per kind (the credential form's parts, scope and lifetime; the trust pin),
  and the issue's need is the denial: an approved agent already has what it
  asked for. Deferred: revisit when an approval needs to tell the agent
  something its grant does not already say.
- **One message per part of a secret request.** A part is denied on its own
  only by an approval that grants the other part, which is the deferred
  approve message above. The deny route denies both parts at once, so a
  message per part would say the same thing twice.
- **A suggested narrower request the agent can send as is.** It would need a
  request shape the person edits and the agent replays, per kind, and a way
  for the agent to tell a suggestion from an instruction. Plain text says the
  same to an agent that reads it. Deferred to a follow-up, if agents are seen
  to misread plain suggestions.
- **Stripping control characters instead of refusing them.** The person would
  not know the box received something other than what they typed.
- **A required body on the deny routes.** It would break every client that
  denies today with no body. An optional body changes nothing for them.

## Consequences

- One migration's worth of columns on four tables, added by the schema
  migration with defaults; no backfill.
- The deny routes' body is new API surface, and the protocol's two status
  objects gain a field: an older `discobox-access` ignores it, so a denial
  reads as it did.
- An older server ignores the body and still denies, answering 204, so the
  message is lost with nothing said. A CLI or console that sent one reads the
  request back after the denial and, when the message is not on it, tells the
  person the box was told only that it was denied. The denial stands.
- An agent can be steered by what a person writes. That is the point, and it
  is the person's word: only a person, or a box answering for its own child,
  can deny a request.
