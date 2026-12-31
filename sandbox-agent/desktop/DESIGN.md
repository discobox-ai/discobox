# Desktop viewer

The desktop service exposes the viewer, noVNC WebSocket and annotation API
through one forwarded port. It runs as the sandbox user. The image declares
the service and protocol under the reserved desktop ID, allowing discovery
without waking the stack.

## Activation and access

X can pull in the viewer as a companion. The reverse dependency would start
X for a simple probe. Reading session metadata must work with no display.
A viewer asking for a framebuffer or an application opening the display
can activate it. The legacy unit name `xvfb.service` refers to Xorg with
a dummy driver.

The agent creates a token under the boot-local runtime directory and keeps
it on in-place restarts. The image service listing supplies it to the console.
The viewer exchanges the link token for a derived cookie. Multiple forwarded
ports share a browser host, so cookie authentication still requires Host
validation and write-origin checks.

## One session bus

Xfce and the viewer must share xfconf. Terminals use the same socket-activated
D-Bus address so a client cannot autolaunch a private bus and inadvertently
start X. Secret Service activation is masked because an unattended keyring
prompt would stall callers. The socket unit owns the path across daemon
restarts.

## Scale and feedback

Boot seeds the remembered scale before login shells start. Toolkit variables,
X settings and the session must agree. Persist the requested value before
applying display settings and retry incomplete changes. Existing shells
retain inherited values even after the desktop session restarts.

The Markdown in `~/.discobox/desktop-feedback/` is the record shared with
the agent. Append new notes, locate edits by byte range, and preserve
unrecognized prose and agent replies. A capture can include a crop for
detail and an outlined full screen for context. The viewer user decides
when to close the note.
