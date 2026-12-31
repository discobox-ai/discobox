# Desktop review

- Keep every route, including static files and the socket proxy, behind
  `requireToken`. Validate Host before credentials and origin for writes.
  Keep the raw token out of logs and cookies. Add internal listeners to
  `InternalTCPPorts` so automatic forwarding cannot bypass the viewer.
- Verify cold starts in [activation tests](activation_test.go). Recreate
  boot-local files at agent start, including on subsequent machine boots.
- Exercise failed scale changes and same-value retries. Avoid applying
  separate widget and font scales after a partial restart.
- Accept clipboard input on paste and write the browser clipboard only on a
  user action. Keep the viewer out of frames. Serve sandbox-writable screenshots
  as PNG with sniffing disabled and a sandbox CSP.
- Check [feedback edits](feedback_test.go) against hand-edited Markdown and
  verify saved pixels with [browser capture tests](capture_e2e_test.go).
  Isolate browser background requests from the action under test.
