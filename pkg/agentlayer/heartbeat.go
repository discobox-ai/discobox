package agentlayer

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"time"
)

// ApplyHeartbeat is the line `discobox-provision apply` writes to its
// standard output once as it starts, and then every ApplyHeartbeatEvery
// with what it is on and for how long, among whatever else apply writes
// there. Whoever runs apply can then tell a guest that stopped answering,
// which writes nothing, from an apply that is slow and still going, as the
// wiring in place is while it moves a machine's data onto its volume. An
// agent from before the heartbeat never writes it (#2319): whether an agent
// does is Heartbeats.
const ApplyHeartbeat = "discobox-provision: heartbeat"

// ApplyHeartbeatEvery is how often apply writes its heartbeat.
const ApplyHeartbeatEvery = 30 * time.Second

// Heartbeats reports whether agent, an agent binary, writes ApplyHeartbeat as
// its apply runs: whether it holds the text, which only an agent that writes
// it does. A pool that places an agent knows from this, before it runs apply,
// whether a silent apply is a guest that stopped answering or an agent from
// before the heartbeat.
func Heartbeats(agent io.Reader) (bool, error) {
	marker := []byte(ApplyHeartbeat)
	r := bufio.NewReaderSize(agent, 64<<10)
	buf := make([]byte, 0, 64<<10+len(marker))
	chunk := make([]byte, 64<<10)
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if bytes.Contains(buf, marker) {
			return true, nil
		}
		// Keep the end a marker split across two reads begins in.
		buf = append(buf[:0], buf[max(0, len(buf)-len(marker)+1):]...)
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}
