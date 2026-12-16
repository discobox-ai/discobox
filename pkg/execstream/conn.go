// Package execstream defines the contract shared by the two ends of an exec
// attach stream: the client that lends a process its stdio, and the host that
// owns the process and serves attachers.
//
// The wire format itself is in execstream/frame. Everything between the two
// ends — the control plane's proxy, the sandbox-agent's websocket bridge — is a
// byte pipe that never decodes a frame, which is why only these two packages
// speak the protocol. One exception: on an attach whose websocket agreed the
// in-band keepalive (execstream/keepalive), the keepalive's frames belong to
// the connection between a client and the sandbox agent, so the agent's
// bridge reads frame headers to strip them and to send its output in bounded
// frames; it passes every other frame on as it is.
package execstream

import (
	"context"
	"errors"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
)

// Conn is one duplex framed connection. It is the seam that makes the transport
// interchangeable: a websocket, a hijacked HTTP connection, a Unix socket, and
// net.Pipe are all the same to the code above it, which is what lets the
// protocol be exercised without a network.
//
// Implementations must be safe for one reader and one writer concurrently;
// WriteFrame may be called from several goroutines and must serialize writes
// itself. Close ends a ReadFrame or WriteFrame blocked in another goroutine:
// that is how the code above ends its own goroutines when a session is over.
// One exception: the sandbox agent's end of an attach that agreed the in-band
// keepalive, once it has written the exit frame, leaves the close to the
// client (keepalive.Conn.Close). From its Close on it returns no frame, but a
// ReadFrame waiting then returns only once the client has closed the
// connection or been found gone.
type Conn interface {
	ReadFrame() (frame.Frame, error)
	WriteFrame(typ byte, payload []byte) error
	Close() error
}

// Prober is an optional physical-transport capability that measures one
// round-trip without writing application data. A websocket attach implements
// it with a websocket ping/pong, or with the in-band keepalive's ping and pong
// frames when it agreed that (execstream/keepalive), which queue behind data
// already on the connection; transports without a native probe do not
// implement it.
//
// Resumable streams use this only for timing observations. Positioned action
// acknowledgements remain the authoritative measurement that input reached the
// hosted process.
//
// A probe the transport cannot make now without harming the connection (a
// WebSocket whose one writer is held by a data write blocked on a peer that
// is not reading), or whose probe could not leave this end before its
// deadline (an in-band ping queued behind such a write), returns
// ErrProbeSkipped: nothing was measured, which is not a failed round trip.
type Prober interface {
	Probe(context.Context) error
}

// ErrProbeSkipped is a Prober's result when it made no probe.
var ErrProbeSkipped = errors.New("probe skipped: the transport is backed up")

// Delivery is an optional client-transport capability reporting how much of
// what the client has written the host has confirmed applying. Only a
// positioned, resumable stream can answer: the positions are its actions and
// their acknowledgements.
//
// It is the only honest evidence a client has that its input reached the
// process. An ordinary write returning says the bytes left this machine, not
// that anything on the far side applied them — which is exactly the difference
// between a remote that ignored a Ctrl-C and a stream that swallowed it.
type Delivery interface {
	// Positions reports the last client action position accepted locally and
	// the last one the host acknowledged applying. Both are monotonic, so
	// acknowledged >= accepted means nothing is outstanding. Actions abandoned
	// because the process they addressed was replaced count as acknowledged.
	Positions() (accepted, acknowledged uint64)
}
