package execs

import (
	"context"
	"io"
)

// RexKeeperStore is what a keeper opens of the agent's database: the run's
// transcript sink, and where how the run ended is kept. It runs as root, as
// the shim does, and opens its own connection as the shim does (ADR 0028).
type RexKeeperStore interface {
	LogSink
	io.Closer
	// RecordRexEnd records that the run of unit ended as status.
	RecordRexEnd(ctx context.Context, execID, unit, status string) error
}
