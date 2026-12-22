# Rex Endpoint Review Notes

- A test that resumes a data stream counts every byte the box sent, so the
  terminal must have stopped writing before the count is taken: end the
  command with something that writes nothing of its own (`exec cat`), and read
  up to the last output. Why: rex refuses a RESUME that counts fewer bytes than
  it sent (reject reason 3), and a count taken at the marker, before the
  shell's next prompt, made `TestABootstrappedClientReachesBothBoxesData`
  flaky under load.
- A test that reads a command's output from a new data stream, one a ticket
  opened, types the command only after the stream's first `resize` message,
  which follows the snapshot. A resumed stream goes on from the byte it names
  and has no snapshot to wait for. Why: output written before rex takes the
  snapshot is inside the snapshot, not in the raw bytes after it, so on a
  loaded box a read for the output never matches and times out.
- A box's Rex route is `/rex/...` on the box. Only the server's endpoint is
  under `/api/rex/{projectId}`. The live tests' fake box strips `/rex` from the
  path it is dialed with. Why: a path rewrite changed that to `/api/rex`, and
  the live tests skip without `DISCOBOX_TEST_REX`, so only CI's `rex` job saw
  it.
