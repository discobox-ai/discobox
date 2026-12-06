# Desktop Review Notes

- Every route sits behind `requireToken`, mounted on the whole mux. Never
  serve a path beside it, even a static one: the port is a shell to whoever
  reaches it.
- Never log the access token or put it in a response other than the
  services listing. The cookie's name and value are digests of it, never the
  token.
- A cookie on `localhost` is sent to every port forwarded there, another
  box's included. Keep the Host check (`accessPolicy.allowedHost`) ahead of the token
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
- **The viewer's origin belongs to the box; never leave the browser holding a
  permission for it.** The sandbox user has passwordless sudo and can serve
  any page on 6900 — stop the socket, replace the viewer — and a forward binds
  the same local port for whichever box asks next, so `localhost:6900` is
  whatever is behind it at the moment. A permission a browser keeps per origin
  (clipboard read, camera, notifications) granted to the desktop would be held
  by every page served there afterwards. So the page never calls
  `navigator.clipboard.readText()`: paste goes through the paste event, which
  needs no permission. A change that asks the browser for a lasting permission
  on this origin is the thing to catch.
- **Nothing the viewer serves under the sandbox user's control may be a page.**
  `/shots/` serves `.png` only, as `image/png` with `nosniff` and a sandboxing
  CSP, so a file dropped into `~/.discobox/desktop-feedback` is never script
  on the viewer's origin. A new route serving such files holds to the same.
