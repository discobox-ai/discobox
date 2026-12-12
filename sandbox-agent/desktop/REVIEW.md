# Desktop Review Notes

- Every route sits behind `requireToken`, mounted on the whole mux. Never
  serve a path beside it, even a static one: the port is a shell to whoever
  reaches it.
- Never log the access token or put it in a response other than the
  services listing. The cookie's name and value are digests of it, never the
  token.
- A cookie on `localhost` is sent to every port forwarded there, another
  box's included. Keep the Host check (`viewerHost`) ahead of the token
  check: without it, a page from another box can rebind a name onto this
  port and use the cookie as same-origin.
- Anything the desktop needs under `/run` is made by the agent at its start,
  not by `boot`: a machine's later boots wire only its mounts, and `/run` is
  empty on every boot.
- A new listener in the desktop stack goes into `InternalTCPPorts`, or the
  port watcher reports it and the console forwards a way round the token.

- Read browser clipboard text through a paste event. The box owns the
  viewer's origin and another box can reuse the same local port.
- Write desktop text to the browser clipboard on an explicit action and keep
  the viewer out of frames. A page embedding the viewer could disguise the
  copy control.
- Serve screenshot bytes as PNG with MIME sniffing disabled and a sandbox
  CSP. Screenshot files are writable from inside the box.

- A launch flag the browser tests add to get past the box's environment
  names, in its comment, the issue that tracks the box's own fix. The flag
  hides the box's bug from the tests, and the tests do not reliably guard
  the browser feature's launcher anyway: CI runs a browser the launcher
  never wraps.
