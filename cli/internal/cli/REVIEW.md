# CLI command review notes

- Approval history renders empty route lists by their source: an empty binding
  or parent list adds no restriction, while an empty secret list allows nothing.
  A common route formatter calls either "nowhere", which misrepresented an
  explicitly approved anywhere grant. Keep the original ask separate from the
  recorded consent lists, even after the binding is gone.

- Keep `sandboxEventData` in `events.go` aligned with the event schema in
  `server.yaml`: `discobox events -o json` decodes and re-encodes through it,
  so an omitted field is silently dropped, as the first `errorMessage` change was.

- **Check refused requests using the `request failed: <code>` prefix.**
  Random base32 sandbox IDs can contain a bare status number such as `409`.
  The suffix depends on the response body. A problem body can add the status
  title and detail, while an `{"error": …}` body can put its message directly
  after the code.

- A plain `404 page not found` from a route forwarded to a box can be the
  server's, the pool agent's or the box's agent's, whichever predates the
  route. Name every one that may, as `errNoFilesAPI` does, and the remedy that
  fits each; `admin box reprovision` first blamed only the box's agent and sent
  people to an upgrade that cannot help a server or pool that is behind.

- `indentedSize` must stay an upper bound on exactly what `json.Indent`
  writes, because `indentAuditJSON` uses it to bound its layout of a box's
  JSON. The size may leave out whitespace that indenting drops, before and
  between tokens. It may not leave out whitespace that indenting keeps,
  after the last token.
  `TestIndentedSizeIsAnUpperBound` holds it; add a case for any change to the
  scan. Its first fix counted a pretty-printed document twice, and the next
  under-counted a trailing run of spaces.

- **Sanitize harness names before using them as inline picker labels.** A name
  can come from a bundle or a project configuration and contain terminal
  control sequences. Apply `terminalSafe` before handing it to the picker.

- **Ask the server that sent an answer whether it is newer than this CLI.**
  `explainUndecodable` asks its App's server for `/healthz`, so call it on the
  App that made the request (`s.app`, `source.app`), never on the root for a
  request another server answered. The first catch-all in `Execute` asked the
  primary about every command's failure and blamed it for a registered
  server's answer; it now runs only while `aimedElsewhere` is unset. That
  mark is set when another server's App builds its client, not when the App
  is made: the server set makes one per registered server, and marking there
  skipped the catch-all for nearly every command once any was registered.
- **An elevated step writes nothing to a path its unelevated parent chose.**
  `lsp-exempt-elevated` runs as administrator from arguments a medium-integrity
  parent passed; a file the parent names (an error file in `%TEMP%`, say) can
  be swapped for a link by any program running as that user, which turns the
  write into an elevated overwrite of a file of its choosing. Report through the
  exit status, and have the parent read the result back from Windows. The first
  fix for the hidden window's lost error did exactly this.

- **In the console's follow copy, an event never takes a mark away.**
  `sandboxFollow` reads a marked box after the event that marked it, and a
  read already in flight lands after any event that arrives meanwhile. The
  first draft cleared a deleted box's mark, and a whole listing or the box's
  own read answered before the delete put the row back for up to a minute;
  a delete now drops the row and marks it, so it is read again to its 404.

- **A test's console data source takes `t.Context()`.** `newAPIDataSource`
  starts the event follower on the first listing, and it lives as long as the
  context it was given: one given `context.Background()` keeps redialing its
  closed fake server for the rest of the run, and fails whichever later test's
  fake server is handed the same port with an unexpected `GET .../events`
  (#2374). `TestMain` fails the package when a follower outlives the tests.

- **A data-source call that changes a box marks it (`changedBox`).** The
  window reads the listing right after an action and takes that read as the
  server's word on it (`settleArchives`, the poll's follow-up). With the
  stream up, a listing reads only marked boxes and the focus, so an action
  that does not mark its box draws the old row until its event lands. A new
  verb, or any other call that writes a box, defers `d.changedBox(id)`.

- **A new output mode keeps the escaping of the mode it copies.** `run
  --machine`'s events carry what `--from-json` prints and what the status line
  says, so they go through `writeTerminalSafeJSON` like `--from-json`; its
  first writer used plain `json.Marshal`, which passes C1 controls and
  bidirectional overrides raw. It was the third time one form of output was
  escaped while another of the same text was not.

- **A read of the agent's git status that fails to decode is silent.**
  CLIs before the summary listing decoded it with the strict generated type
  and drew `-` on a failure, without the newer-server explanation, so a field
  or enum value the agent adds blanks those CLIs' git columns; see
  sandbox-agent/REVIEW.md ("Add a field or enum value to the git status only
  with its cost named"). This client reads it through
  `pkg/agentsummary` (`sandboxGitStatus`), whose local struct tolerates a new
  field; keep it that way, and never swap the generated type back in.

- **A test that takes a write still pending after a timeout as blocked checks
  it stayed blocked.** `fillAttachInput` calls a write blocked once it has run
  200ms, but under `-race` on a loaded runner it can be merely slow, or the
  kernel can take more bytes for a peer that never reads, and finish while
  the test asserts on a backed-up end. An attach keepalive then judged an
  idle end and called the never-reading server dead (#2387). Check the
  returned write is still pending once the window ends, and try again on a
  fresh connection when it is not, failing on a write that ended in an error.
  A longer timeout is no fix: it still cannot tell a slow write from a blocked
  one, so it only makes the slip rarer and every run slower. A window that
  needs the write held for seconds cannot be had on Windows, which keeps
  taking loopback bytes; such a test skips there rather than pass without
  testing anything.

- **A response read that ends when a server goes quiet uses `idleReader`.** The
  event stream, the provisioning log and `silenceTransport` share it, so a fix
  to how the timer is reset reaches all three. `discobox cp` keeps its own
  `copyLifetime`, because the bytes it uploads must also reset the timer that
  covers the response. Do not copy `copyLifetime` for a request that only reads.

- **A test that a slow but progressing server is waited for needs a limit of
  several seconds.** The test's margin is the limit minus the gap between two
  writes. With a limit of 1 second, a busy runner that pauses for a second
  fails it. Assert that the transfer took longer than the limit too.
  Otherwise the test also passes with a limit on the whole request.

- **A 409 does not say that a discobox is not running.** The server also answers
  409 when it cannot reach the pool and when the discobox needs a repair, and
  the discobox may be running in both. Use `sandboxcreate.NotRunning`, which
  matches the server's words. A check of the status alone said that a running
  discobox had stopped, and that its forwarded ports no longer listened.
