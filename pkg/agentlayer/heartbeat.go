package agentlayer

import "time"

// ApplyHeartbeat starts every line `discobox-provision apply` writes to its
// standard output while it runs: once as it starts, then every
// ApplyHeartbeatEvery, with what it is on and for how long. Whoever runs
// apply can then tell a guest that stopped answering, which writes nothing,
// from an apply that is slow and still going, as the wiring in place is while
// it moves a machine's data onto its volume. An agent from before the
// heartbeat never writes it, so a reader that has not seen it cannot judge
// silence (#2319).
const ApplyHeartbeat = "discobox-provision: heartbeat"

// ApplyHeartbeatEvery is how often apply writes its heartbeat.
const ApplyHeartbeatEvery = 30 * time.Second
