# Terminal pane

This standalone Bubble Tea component renders a caller-supplied
[Stream](termpane.go). The host owns sessions, connections, focus,
placement and navigation. The pane owns the virtual terminal, scrollback,
selection and translation of input. This keeps a remote attach with replay
and reconnect usable through the same interface as a local PTY.

## Two directions of flow

The [reader](reader.go) takes blocking reads off the update loop, preserving
output order through bursts. Pass messages back to the pane even while
another control holds focus. `WithListen` lets a host distinguish a command
waiting for output from one it can run to completion in a test.

The emulator produces input both for keystrokes and for replies to terminal
queries. Its input side needs draining even when a remote write fails,
otherwise rendering itself can stall on a reply. A separate writer absorbs
backpressure through a bounded queue. Detach coordinates stopping the old
forwarder before the emulator can serve another stream. Closing a stream
must release a blocked read.

## Input and drawing

[Key handling](keys.go) distinguishes printable text, modified special keys
and keys whose encoding depends on application mode. Preserve the actual
typed text, including shift. A reserved host prefix also needs a way to
send the reserved key to the application. A paste can contain bracketed
paste markers of its own. Strip those before applying the requested mode.

The view is a grid of terminal cells. Keep its rows intact and position
the cursor, mouse and selection at the same origin. Resize updates both
ends. Repaint lets a shared terminal reproduce its current screen even when
the application has gone quiet.

Exercise [stream replacement, query replies and stalled input](termpane_test.go),
[resize](resize_test.go) and [selection](select_test.go) together when
changing how pane lifetime or geometry works.
