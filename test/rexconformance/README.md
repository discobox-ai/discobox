# Rex control API conformance baseline

The reference is **Rex Server 1.0.2-preview.1 for Linux**, API revision **37**,
using the WebSocket subprotocol `rex.control.v1`. The inspected Linux amd64
build reports commit `e4ea8225448e191c2a6bbff3a17cef3fc124c5f0`. Its tarball
SHA-256 is `3c42817a5b471990c3de09fb8e065de5068feb38f156bd10e24b1fd5ee335d50`.
The public documentation can describe newer builds. Use the pinned binary's
discovery results and observed wire frames when updating this baseline.
[API reference](https://www.superlogical.com/rex/docs/reference/api) ·
[API discovery](https://www.superlogical.com/rex/docs/automate/server-api)

Run the offline fixture checks with `go test ./test/rexconformance`. The
package also runs in the normal Go suite. It has no adapter import, binary
download, or service dependency. Each file contains either a control request
and its matching response or a standalone event. Session-scoped requests
assume an already attached synthetic session. Sequence numbers illustrate
individual frames and do not specify ordering between files.

The examples are synthetic. They use invented identifiers, labels, and
process data. Discovery payloads and schemas show only selected entries
and fields. The `reference` cases were modeled on calls, a terminal title
event, and control frames observed against the pinned Linux binary. The
`discobox_expectation` case uses the same response envelope and gives a
proposed explicit refusal for a valid split. The pinned Rex server accepts
that request. The proposed `not_supported` code and status 501 apply only
to this Discobox expectation and are subject to verification when the
adapter is available.

The `prototype` field records the [prototype inventory](https://github.com/discobox-ai/discobox/issues/2114).
The prototype was unavailable for this run, so all reported implementation
statuses are inventory evidence and no fixture is marked as exercised
against it.

| Fixture | Prototype evidence |
| --- | --- |
| `help-all`, `block-creator-list`, `session-list` | Reported partial |
| `terminal-write` | Reported implemented with a wire round trip |
| `invalid-terminal-write`, `unknown-method`, `terminal-title-changed` | Unverified |
| `local-only-method` | Reported missing. On the reference TCP listener the known method returns status 403 with code `internal`. |
| `unsupported-split` | Reported missing. The fixture specifies a candidate response for the future adapter. |

## Optional CLI smoke check

Use an already installed official Linux `rex` CLI and an explicitly selected
endpoint. Supply a reachable reference server or a project adapter endpoint
with a pre-existing test session. Use the expected session's ID and a
credential-free URL or socket. The procedure prints the endpoint for the run
record, so keep tokens and other secret values out of it. The procedure
uses Bash and `jq`, and issues read-only calls. Save its standard output
with the run evidence to record the CLI version, endpoint, and server version.

```bash
(
  set -euo pipefail
  : "${REX_ENDPOINT:?Set REX_ENDPOINT to the explicit server URL or socket}"
  : "${REX_SESSION_ID:?Set REX_SESSION_ID to the expected test session ID}"

  cli_version=$(rex version)
  printf '%s\nendpoint: %s\n' "$cli_version" "$REX_ENDPOINT"
  [[ ${cli_version%%$'\n'*} == 'rex 1.0.2-preview.1' ]]
  rex_api() {
    rex --server "$REX_ENDPOINT" --autostart=false --timeout 10s api call "$@"
  }

  rex_api server.version
  rex_api help.all |
    jq -e 'any(.methods[]; .name == "session.list") and
           any(.block_types[]; .creator == "com.superlogical.terminal")'
  rex_api block_creator.list |
    jq -e 'any(.creators[]; .name == "com.superlogical.terminal" and
           any(.flavors[]; .flavor == "com.superlogical.terminal.shell"))'
  rex_api session.list |
    jq -e --arg id "$REX_SESSION_ID" 'any(.sessions[]; .session_id == $id)'
)
```

A passing check shows that the official CLI can connect, read both discovery
surfaces, discover the shell flavor, and see the expected session through
`session.list`. Event delivery, writes, error envelopes, and split behavior
are outside this smoke check.
